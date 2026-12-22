package websocket

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	connectionTypeBot    = "BOT"
	connectionTypeClient = "CLIENT"
)

var (
	numericTaskIDPattern  = regexp.MustCompile(`^[0-9]+$`)
	emailEventPartPattern = regexp.MustCompile(`^[a-z0-9_+\-]+$`)
	eventContextPattern   = regexp.MustCompile(`^[A-Za-z0-9_\-]+$`)
)

var botIncomingEvents = map[string]struct{}{
	"task-accept":               {},
	"task-reject":               {},
	"task-done":                 {},
	"subscribe-event":           {},
	"unsubscribe-event":         {},
	"subscribe-email-context":   {},
	"unsubscribe-email-context": {},
	"bot:status-change":         {},
	"bot:log":                   {},
	"bot:config-response":       {},
	"bot:config-update-result":  {},
	"bot:config-sync":           {},
	"bot:restart-ack":           {},
	"command:log":               {},
	"command:input-request":     {},
	"bot:attention-create":      {},
	"bot:attention-update":      {},
	"bot:attention-reconcile":   {},
	"live-assist:state":         {},
	"live-assist:frame":         {},
}

var clientIncomingEvents = map[string]struct{}{
	"subscribe-event":        {},
	"unsubscribe-event":      {},
	"bot:config-request":     {},
	"bot:config-update":      {},
	"bot:standby":            {},
	"bot:resume":             {},
	"bot:restart":              {},
	"command:input-response":   {},
	"live-assist:join":         {},
	"live-assist:leave":        {},
	"live-assist:input":        {},
	"live-assist:finish":       {},
	"live-assist:cancel":       {},
}

func isNumericTaskID(taskID string) bool {
	_, ok := numericTaskIDValue(taskID)
	return ok
}

func numericTaskIDValue(taskID string) (int64, bool) {
	if !numericTaskIDPattern.MatchString(taskID) {
		return 0, false
	}
	value, err := strconv.ParseInt(taskID, 10, 64)
	return value, err == nil
}

func validTaskID(taskID string) bool {
	return taskID != "" && len(taskID) <= 255 && !strings.ContainsAny(taskID, ": \t\r\n")
}

func tenantTaskKey(tenantID, taskID string) string {
	return tenantID + "\x00" + taskID
}

func taskCompletionKey(tenantID, taskID, completionID string) string {
	return tenantTaskKey(tenantID, taskID) + "\x00" + completionID
}

func legacyEmailEventName(payload any) string {
	bytes, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	var data struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(bytes, &data); err != nil {
		return ""
	}
	email := strings.ToLower(strings.TrimSpace(data.Email))
	if len(email) > 320 || strings.Count(email, "@") != 1 || strings.ContainsAny(email, ": \t\r\n") {
		return ""
	}
	parts := strings.Split(email, "@")
	if parts[0] == "" || parts[1] == "" {
		return ""
	}
	sanitized := strings.NewReplacer(".", "_", "@", "_").Replace(email)
	if !emailEventPartPattern.MatchString(sanitized) {
		return ""
	}
	return sanitized
}

func incomingEventAllowed(connectionType, event string) bool {
	var allowed map[string]struct{}
	switch connectionType {
	case connectionTypeBot:
		allowed = botIncomingEvents
	case connectionTypeClient:
		allowed = clientIncomingEvents
	default:
		return false
	}
	_, ok := allowed[event]
	return ok
}

func (h *Hub) sendFrame(client *Client, event string, data any) {
	bytes, err := json.Marshal(map[string]any{"event": event, "data": data})
	if err != nil {
		return
	}
	select {
	case client.Send <- bytes:
	default:
	}
}

func (h *Hub) sendProtocolError(client *Client, rejectedEvent, message string) {
	h.sendFrame(client, "protocol-error", map[string]any{
		"event":   rejectedEvent,
		"message": message,
	})
}

type taskReply struct {
	TaskID       string `json:"taskId"`
	ExecutionID  string `json:"executionId"`
	CompletionID string `json:"completionId"`
	Status       string `json:"status"`
	Message      string `json:"message"`
}

func (h *Hub) handleTaskAcceptedEvent(client *Client, raw json.RawMessage) {
	var data taskReply
	if err := json.Unmarshal(raw, &data); err != nil || !validTaskID(data.TaskID) {
		h.sendProtocolError(client, "task-accept", "valid taskId is required")
		return
	}
	route, err := h.authorizeTaskSender(client, data.TaskID, data.ExecutionID)
	if err != nil {
		h.sendProtocolError(client, "task-accept", err.Error())
		return
	}
	if h.ledger != nil {
		ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
		defer cancel()
		if err := h.ledger.accept(ctx, data.TaskID, route); err != nil {
			h.sendProtocolError(client, "task-accept", "failed to persist task acceptance")
			return
		}
	}

	h.BroadcastEvent("task:status:"+data.TaskID, map[string]any{
		"taskId":      data.TaskID,
		"executionId": route.ExecutionID,
		"status":      "DISPATCHED",
	})
	h.sendFrame(client, "task-accept-ack", map[string]any{
		"taskId":      data.TaskID,
		"executionId": route.ExecutionID,
		"status":      "success",
	})
}

func (h *Hub) handleTaskRejectedEvent(client *Client, raw json.RawMessage) {
	var data taskReply
	if err := json.Unmarshal(raw, &data); err != nil || !validTaskID(data.TaskID) {
		h.sendProtocolError(client, "task-reject", "valid taskId is required")
		return
	}
	if data.Message == "" {
		data.Message = "task rejected by bot"
	}
	_, err := h.finalizeTask(client, &data, "FAILED")
	if err != nil {
		h.sendProtocolError(client, "task-reject", err.Error())
	}
}

func (h *Hub) handleTaskDoneEvent(client *Client, raw json.RawMessage) {
	var data taskReply
	if err := json.Unmarshal(raw, &data); err != nil || !validTaskID(data.TaskID) {
		h.sendTaskDoneACK(client, data, "error", false, false, "valid taskId is required")
		return
	}
	if data.Status != "COMPLETED" && data.Status != "FAILED" {
		h.sendTaskDoneACK(client, data, "error", false, false, "status must be COMPLETED or FAILED")
		return
	}
	duplicate, err := h.finalizeTask(client, &data, data.Status)
	if err != nil {
		retryable := strings.HasPrefix(err.Error(), "failed to persist task completion")
		h.sendTaskDoneACK(client, data, "error", false, retryable, err.Error())
		return
	}
	h.sendTaskDoneACK(client, data, "success", duplicate, false, "")
}

func (h *Hub) finalizeTask(client *Client, data *taskReply, status string) (bool, error) {
	if completed, ok, err := h.completedTask(client, *data); ok || err != nil {
		if ok {
			data.ExecutionID = completed.ExecutionID
			data.CompletionID = completed.CompletionID
		}
		return ok, err
	}

	route, err := h.authorizeTaskSender(client, data.TaskID, data.ExecutionID)
	if err != nil {
		return false, err
	}
	data.ExecutionID = route.ExecutionID
	if data.CompletionID == "" {
		data.CompletionID = route.ExecutionID
	}

	completionKey := taskCompletionKey(client.TenantID, data.TaskID, data.CompletionID)
	h.mutex.RLock()
	completed, alreadyCompleted := h.taskCompletions[completionKey]
	h.mutex.RUnlock()
	if alreadyCompleted {
		if completed.TenantID != client.TenantID || completed.BotName != client.Name || completed.ExecutionID != route.ExecutionID {
			return false, fmt.Errorf("completionId does not belong to authenticated bot assignment")
		}
		return true, nil
	}

	dbDuplicate := false
	if h.ledger != nil {
		ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
		defer cancel()
		dbDuplicate, err = h.ledger.finalize(ctx, data.TaskID, route, data.CompletionID, status, data.Message)
		if err != nil {
			return false, fmt.Errorf("failed to persist task completion: %w", err)
		}
		if dbDuplicate {
			return true, nil
		}
	}

	h.mutex.Lock()
	if completed, ok := h.taskCompletions[completionKey]; ok {
		h.mutex.Unlock()
		if completed.TenantID != client.TenantID || completed.BotName != client.Name || completed.ExecutionID != route.ExecutionID {
			return false, fmt.Errorf("completionId does not belong to authenticated bot assignment")
		}
		return true, nil
	}
	taskKey := tenantTaskKey(client.TenantID, data.TaskID)
	current, ok := h.taskRoutes[taskKey]
	if h.ledger == nil && (!ok || current.ExecutionID != route.ExecutionID) {
		h.mutex.Unlock()
		return false, fmt.Errorf("task is not assigned to authenticated bot")
	}
	if ok && current.ExecutionID == route.ExecutionID {
		delete(h.taskRoutes, taskKey)
	}
	if client.Inflight > 0 {
		client.Inflight--
	}
	h.taskCompletions[completionKey] = taskCompletion{
		TenantID:     client.TenantID,
		BotName:      client.Name,
		ExecutionID:  route.ExecutionID,
		CompletionID: data.CompletionID,
	}
	h.taskCache[taskKey] = TaskCachedStatus{
		Status:       status,
		ErrorMessage: data.Message,
		TenantID:     client.TenantID,
		ExecutionID:  route.ExecutionID,
		CompletionID: data.CompletionID,
		Timestamp:    time.Now(),
	}
	h.mutex.Unlock()

	payload := map[string]any{
		"taskId":        data.TaskID,
		"executionId":   route.ExecutionID,
		"completionId":  data.CompletionID,
		"status":        status,
		"error_message": data.Message,
	}
	h.BroadcastEvent("task:status:"+data.TaskID, payload)
	commandPayload := map[string]any{
		"event":         "task-done",
		"taskId":        data.TaskID,
		"executionId":   route.ExecutionID,
		"completionId":  data.CompletionID,
		"status":        status,
		"error_message": data.Message,
	}
	h.BroadcastEvent("command:status:"+data.TaskID, commandPayload)
	return false, nil
}

func (h *Hub) completedTask(client *Client, data taskReply) (taskCompletion, bool, error) {
	h.mutex.RLock()
	defer h.mutex.RUnlock()

	completionID := data.CompletionID
	if completionID == "" {
		if cached, ok := h.taskCache[tenantTaskKey(client.TenantID, data.TaskID)]; ok {
			completionID = cached.CompletionID
		}
	}
	if completionID == "" {
		return taskCompletion{}, false, nil
	}
	completed, ok := h.taskCompletions[taskCompletionKey(client.TenantID, data.TaskID, completionID)]
	if !ok {
		return taskCompletion{}, false, nil
	}
	if completed.TenantID != client.TenantID || completed.BotName != client.Name || (data.ExecutionID != "" && data.ExecutionID != completed.ExecutionID) {
		return taskCompletion{}, false, fmt.Errorf("completionId does not belong to authenticated bot assignment")
	}
	return completed, true, nil
}

func (h *Hub) sendTaskDoneACK(client *Client, data taskReply, status string, duplicate bool, retryable bool, message string) {
	ack := map[string]any{
		"taskId":       data.TaskID,
		"executionId":  data.ExecutionID,
		"completionId": data.CompletionID,
		"status":       status,
		"duplicate":    duplicate,
		"retryable":    retryable,
	}
	if message != "" {
		ack["message"] = message
	}
	h.sendFrame(client, "task-done-ack", ack)
}

func (h *Hub) authorizeTaskSender(client *Client, taskID, executionID string) (taskRoute, error) {
	return h.resolveTaskRoute(client, taskID, executionID, true)
}

func (h *Hub) resolveTaskRoute(client *Client, taskID, executionID string, requireBot bool) (taskRoute, error) {
	h.mutex.Lock()
	taskKey := tenantTaskKey(client.TenantID, taskID)
	route, ok := h.taskRoutes[taskKey]
	if ok {
		if route.TenantID != client.TenantID || (executionID != "" && route.ExecutionID != executionID) {
			h.mutex.Unlock()
			return taskRoute{}, fmt.Errorf("task does not belong to authenticated assignment")
		}
		if requireBot {
			assigned := h.clients[route.ClientID]
			if route.BotName != client.Name || (assigned != nil && route.ClientID != client.ID) {
				h.mutex.Unlock()
				return taskRoute{}, fmt.Errorf("task is not assigned to authenticated bot")
			}
			if assigned == nil {
				route.ClientID = client.ID
				h.taskRoutes[taskKey] = route
			}
		}
		h.mutex.Unlock()
		return route, nil
	}
	h.mutex.Unlock()

	if requireBot && h.ledger != nil {
		ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
		defer cancel()
		route, err := h.ledger.resolveAssignment(ctx, taskID, executionID, client.TenantID, client.Name)
		if err != nil {
			return taskRoute{}, err
		}
		route.ClientID = client.ID
		h.mutex.Lock()
		h.taskRoutes[taskKey] = route
		h.mutex.Unlock()
		return route, nil
	}
	return taskRoute{}, fmt.Errorf("task is not assigned within authenticated tenant")
}

type subscriptionRequest struct {
	EventName      string `json:"eventName"`
	RequestID      string `json:"requestId"`
	SubscriptionID string `json:"subscriptionId"`
}

func (h *Hub) handleSubscribeEvent(client *Client, raw json.RawMessage) {
	var data subscriptionRequest
	if err := json.Unmarshal(raw, &data); err != nil || data.EventName == "" {
		h.sendSubscriptionACK(client, "subscribe-event-ack", data, "error", "eventName in body required")
		return
	}
	if err := h.authorizeSubscription(client, data.EventName); err != nil {
		h.sendSubscriptionACK(client, "subscribe-event-ack", data, "error", err.Error())
		return
	}
	data.SubscriptionID = h.subscribe(client, data.EventName)
	h.sendSubscriptionACK(client, "subscribe-event-ack", data, "success", "")
}

type emailContextSubscriptionRequest struct {
	TaskID         string `json:"taskId"`
	Email          string `json:"email"`
	EmailAddress   string `json:"emailAddress"`
	Context        string `json:"context"`
	RequestID      string `json:"requestId"`
	SubscriptionID string `json:"subscriptionId"`
}

func (h *Hub) handleSubscribeEmailContext(client *Client, raw json.RawMessage) {
	var data emailContextSubscriptionRequest
	if err := json.Unmarshal(raw, &data); err != nil {
		h.sendFrame(client, "subscribe-email-context-ack", map[string]any{"status": "error", "message": "invalid subscription payload"})
		return
	}
	if !validTaskID(data.TaskID) {
		h.sendFrame(client, "subscribe-email-context-ack", map[string]any{
			"requestId": data.RequestID,
			"status":    "error",
			"message":   "valid taskId is required",
		})
		return
	}
	route, err := h.authorizeTaskSender(client, data.TaskID, "")
	if err != nil {
		h.sendFrame(client, "subscribe-email-context-ack", map[string]any{
			"requestId": data.RequestID,
			"status":    "error",
			"message":   err.Error(),
		})
		return
	}
	email := data.EmailAddress
	if email == "" {
		email = data.Email
	}
	eventName, err := canonicalEmailEventName(client.TenantID, email, data.Context)
	if err != nil {
		h.sendFrame(client, "subscribe-email-context-ack", map[string]any{
			"requestId": data.RequestID,
			"status":    "error",
			"message":   err.Error(),
		})
		return
	}
	parts := strings.Split(eventName, ":")
	if route.LegacyEventName == "" || len(parts) != 3 || route.LegacyEventName != parts[1] {
		h.sendFrame(client, "subscribe-email-context-ack", map[string]any{
			"requestId": data.RequestID,
			"status":    "error",
			"message":   "mailbox does not belong to the assigned task",
		})
		return
	}
	subscriptionID := h.subscribe(client, eventName)
	h.sendFrame(client, "subscribe-email-context-ack", map[string]any{
		"requestId":      data.RequestID,
		"subscriptionId": subscriptionID,
		"eventName":      eventName,
		"status":         "success",
	})
}

func canonicalEmailEventName(tenantID, email, eventContext string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	eventContext = strings.TrimSpace(eventContext)
	if tenantID == "" || len(email) > 320 || strings.Count(email, "@") != 1 || strings.ContainsAny(email, ": \t\r\n") {
		return "", fmt.Errorf("valid email is required")
	}
	addressParts := strings.Split(email, "@")
	if addressParts[0] == "" || addressParts[1] == "" {
		return "", fmt.Errorf("valid email is required")
	}
	if !eventContextPattern.MatchString(eventContext) {
		return "", fmt.Errorf("valid context is required")
	}
	sanitized := strings.NewReplacer(".", "_", "@", "_").Replace(email)
	if !emailEventPartPattern.MatchString(sanitized) {
		return "", fmt.Errorf("email contains unsupported characters")
	}
	return tenantID + ":" + sanitized + ":" + eventContext, nil
}

func (h *Hub) authorizeSubscription(client *Client, eventName string) error {
	if eventName == "" || eventName != strings.TrimSpace(eventName) {
		return fmt.Errorf("unknown event channel")
	}

	for _, prefix := range []string{"bot:list-update:", "bot:logs:", "bot:config:", "bot:attention:"} {
		if strings.HasPrefix(eventName, prefix) {
			remainder := strings.TrimPrefix(eventName, prefix)
			if prefix == "bot:list-update:" || prefix == "bot:attention:" {
				if remainder == client.TenantID {
					return nil
				}
				return fmt.Errorf("event does not belong to authenticated tenant")
			}
			tenantID, botName, ok := strings.Cut(remainder, ":")
			if !ok || botName == "" || strings.Contains(botName, ":") {
				return fmt.Errorf("unknown event channel")
			}
			if tenantID != client.TenantID {
				return fmt.Errorf("event does not belong to authenticated tenant")
			}
			return nil
		}
	}

	for _, prefix := range []string{"task:status:", "command:status:"} {
		if strings.HasPrefix(eventName, prefix) {
			taskID := strings.TrimPrefix(eventName, prefix)
			if taskID == "" || strings.Contains(taskID, ":") {
				return fmt.Errorf("unknown event channel")
			}
			owned, err := h.taskBelongsToTenant(taskID, client.TenantID)
			if err != nil {
				return fmt.Errorf("failed to resolve task ownership")
			}
			if !owned {
				return fmt.Errorf("task does not belong to authenticated tenant")
			}
			return nil
		}
	}

	parts := strings.Split(eventName, ":")
	if len(parts) == 3 && parts[0] == client.TenantID && emailEventPartPattern.MatchString(parts[1]) && eventContextPattern.MatchString(parts[2]) {
		return nil
	}
	if len(parts) == 3 && parts[0] != client.TenantID {
		return fmt.Errorf("event does not belong to authenticated tenant")
	}
	if client.ConnectionType == connectionTypeBot && emailEventPartPattern.MatchString(eventName) {
		allowed, err := h.legacyEventAllowed(client, eventName)
		if err != nil {
			return fmt.Errorf("failed to resolve legacy event ownership")
		}
		if allowed {
			return nil
		}
		return fmt.Errorf("legacy event is not associated with an assigned task")
	}
	return fmt.Errorf("unknown event channel")
}

func (h *Hub) legacyEventAllowed(client *Client, eventName string) (bool, error) {
	h.mutex.RLock()
	for _, route := range h.taskRoutes {
		if route.TenantID == client.TenantID && route.BotName == client.Name && route.LegacyEventName == eventName {
			assigned := h.clients[route.ClientID]
			if assigned == nil || assigned.ID == client.ID {
				h.mutex.RUnlock()
				return true, nil
			}
		}
	}
	h.mutex.RUnlock()
	if h.ledger == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()
	return h.ledger.legacyEventBelongsToBot(ctx, eventName, client.TenantID, client.Name)
}

func (h *Hub) taskBelongsToTenant(taskID, tenantID string) (bool, error) {
	h.mutex.RLock()
	key := tenantTaskKey(tenantID, taskID)
	if route, ok := h.taskRoutes[key]; ok {
		h.mutex.RUnlock()
		return route.TenantID == tenantID, nil
	}
	if cached, ok := h.taskCache[key]; ok {
		h.mutex.RUnlock()
		return cached.TenantID == tenantID, nil
	}
	h.mutex.RUnlock()

	if h.ledger == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()
	if isNumericTaskID(taskID) {
		owned, err := h.ledger.taskBelongsToTenant(ctx, taskID, tenantID)
		if err != nil || owned {
			return owned, err
		}
	}
	return h.ledger.ledgerTaskBelongsToTenant(ctx, taskID, tenantID)
}

func (h *Hub) subscribe(client *Client, eventName string) string {
	subscriptionID := newUUID()
	h.mutex.Lock()
	subs := h.events[eventName]
	if subs == nil {
		subs = make(map[string]*Client)
		h.events[eventName] = subs
	}
	subs[client.ID] = client
	if h.subscriptions[client.ID] == nil {
		h.subscriptions[client.ID] = make(map[string]string)
	}
	h.subscriptions[client.ID][subscriptionID] = eventName
	if h.subscriptionRefs[client.ID] == nil {
		h.subscriptionRefs[client.ID] = make(map[string]int)
	}
	h.subscriptionRefs[client.ID][eventName]++
	cached, replay := h.cachedCommandStatusLocked(client, eventName)
	h.mutex.Unlock()

	if replay {
		h.sendFrame(client, "event", map[string]any{"eventName": eventName, "payload": cached})
	}
	return subscriptionID
}

func (h *Hub) cachedCommandStatusLocked(client *Client, eventName string) (map[string]any, bool) {
	if !strings.HasPrefix(eventName, "command:status:") {
		return nil, false
	}
	taskID := strings.TrimPrefix(eventName, "command:status:")
	cached, ok := h.taskCache[tenantTaskKey(client.TenantID, taskID)]
	if !ok || cached.TenantID != client.TenantID {
		return nil, false
	}
	return map[string]any{
		"event":         "task-done",
		"taskId":        taskID,
		"executionId":   cached.ExecutionID,
		"completionId":  cached.CompletionID,
		"status":        cached.Status,
		"error_message": cached.ErrorMessage,
	}, true
}

func (h *Hub) handleUnsubscribeEvent(client *Client, raw json.RawMessage, ackEvent string) {
	var data subscriptionRequest
	if err := json.Unmarshal(raw, &data); err != nil || (data.EventName == "" && data.SubscriptionID == "") {
		h.sendSubscriptionACK(client, ackEvent, data, "error", "eventName or subscriptionId required")
		return
	}
	eventName, subscriptionID, ok := h.unsubscribe(client, data.EventName, data.SubscriptionID)
	data.EventName = eventName
	data.SubscriptionID = subscriptionID
	if !ok {
		h.sendSubscriptionACK(client, ackEvent, data, "error", "subscription not found")
		return
	}
	h.sendSubscriptionACK(client, ackEvent, data, "success", "")
}

func (h *Hub) unsubscribe(client *Client, eventName, subscriptionID string) (string, string, bool) {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	clientSubscriptions := h.subscriptions[client.ID]
	if subscriptionID != "" {
		storedEvent, ok := clientSubscriptions[subscriptionID]
		if !ok || (eventName != "" && eventName != storedEvent) {
			return eventName, subscriptionID, false
		}
		eventName = storedEvent
	} else {
		for id, storedEvent := range clientSubscriptions {
			if storedEvent == eventName {
				subscriptionID = id
				break
			}
		}
		if subscriptionID == "" {
			return eventName, "", false
		}
	}

	delete(clientSubscriptions, subscriptionID)
	refs := h.subscriptionRefs[client.ID]
	refs[eventName]--
	if refs[eventName] <= 0 {
		delete(refs, eventName)
		if subs := h.events[eventName]; subs != nil {
			delete(subs, client.ID)
			if len(subs) == 0 {
				delete(h.events, eventName)
			}
		}
	}
	if len(clientSubscriptions) == 0 {
		delete(h.subscriptions, client.ID)
	}
	if len(refs) == 0 {
		delete(h.subscriptionRefs, client.ID)
	}
	return eventName, subscriptionID, true
}

func (h *Hub) sendSubscriptionACK(client *Client, event string, data subscriptionRequest, status, message string) {
	payload := map[string]any{
		"eventName":      data.EventName,
		"requestId":      data.RequestID,
		"subscriptionId": data.SubscriptionID,
		"status":         status,
	}
	if message != "" {
		payload["message"] = message
	}
	h.sendFrame(client, event, payload)
}

func (h *Hub) addPendingBotRequest(botID string, request pendingBotRequest) {
	h.mutex.Lock()
	cutoff := time.Now().Add(-30 * time.Second)
	pending := h.pendingBot[botID]
	kept := pending[:0]
	for _, existing := range pending {
		if existing.CreatedAt.IsZero() || existing.CreatedAt.After(cutoff) {
			kept = append(kept, existing)
		}
	}
	h.pendingBot[botID] = append(kept, request)
	h.mutex.Unlock()
}

func (h *Hub) removePendingBotRequest(botID string, request pendingBotRequest) {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	pending := h.pendingBot[botID]
	for i := len(pending) - 1; i >= 0; i-- {
		if pending[i] == request {
			pending = append(pending[:i], pending[i+1:]...)
			break
		}
	}
	if len(pending) == 0 {
		delete(h.pendingBot, botID)
	} else {
		h.pendingBot[botID] = pending
	}
}

func (h *Hub) routeBotResponse(bot *Client, raw json.RawMessage) {
	var response struct {
		RequestID string `json:"requestId"`
	}
	_ = json.Unmarshal(raw, &response)

	h.mutex.Lock()
	pending := h.pendingBot[bot.ID]
	index := -1
	if response.RequestID != "" {
		for i, request := range pending {
			if request.RequestID == response.RequestID {
				index = i
				break
			}
		}
	} else if len(pending) > 0 {
		index = 0
	}
	if index < 0 {
		h.mutex.Unlock()
		return
	}
	request := pending[index]
	pending = append(pending[:index], pending[index+1:]...)
	if len(pending) == 0 {
		delete(h.pendingBot, bot.ID)
	} else {
		h.pendingBot[bot.ID] = pending
	}
	requester := h.clients[request.RequesterID]
	h.mutex.Unlock()

	if requester != nil {
		h.sendBotRequestResult(requester, request.Event, request.BotName, request.RequestID, "success", "", raw)
	}
}

func (h *Hub) sendBotRequestResult(client *Client, event, botName, requestID, status, message string, payload json.RawMessage) {
	data := map[string]any{
		"botName":   botName,
		"requestId": requestID,
		"status":    status,
	}
	if message != "" {
		data["message"] = message
	}
	if len(payload) > 0 {
		data["response"] = payload
	}
	h.sendFrame(client, event+"-result", data)
}

package websocket

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"

	"atlas-api/internal/config"
	"atlas-api/internal/middleware"
	"atlas-api/internal/response"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true // Allow all origins for simplicity
	},
}

type TaskCachedStatus struct {
	Status       string
	ErrorMessage string
	TenantID     string
	ExecutionID  string
	CompletionID string
	Timestamp    time.Time
}

type taskRoute struct {
	ClientID        string
	TenantID        string
	BotName         string
	ExecutionID     string
	LegacyEventName string
}

type taskCompletion struct {
	TenantID     string
	BotName      string
	ExecutionID  string
	CompletionID string
}

type pendingBotRequest struct {
	RequesterID string
	RequestID   string
	Event       string
	BotName     string
	CreatedAt   time.Time
}

// Hub maintains the set of active clients and broadcasts messages to clients.
type Hub struct {
	dbPool           *pgxpool.Pool
	clients          map[string]*Client
	register         chan *Client
	unregister       chan *Client
	events           map[string]map[string]*Client // eventName -> clientId -> Client
	mutex            sync.RWMutex
	dbTimeout        time.Duration
	taskRoutes       map[string]taskRoute // taskId -> authenticated assignment
	taskCache        map[string]TaskCachedStatus
	taskCompletions  map[string]taskCompletion
	subscriptions    map[string]map[string]string // clientId -> subscriptionId -> eventName
	subscriptionRefs map[string]map[string]int    // clientId -> eventName -> count
	pendingBot       map[string][]pendingBotRequest
	ledger           *taskLedgerStore
	liveAssist       map[string]*liveAssistSession
}

// NewHub constructs a new Connection Hub
func NewHub(dbPool *pgxpool.Pool) *Hub {
	return &Hub{
		dbPool:           dbPool,
		clients:          make(map[string]*Client),
		register:         make(chan *Client),
		unregister:       make(chan *Client),
		events:           make(map[string]map[string]*Client),
		dbTimeout:        config.GetEnvAsDurationMs("DB_TIMEOUT", 5000*time.Millisecond),
		taskRoutes:       make(map[string]taskRoute),
		taskCache:        make(map[string]TaskCachedStatus),
		taskCompletions:  make(map[string]taskCompletion),
		subscriptions:    make(map[string]map[string]string),
		subscriptionRefs: make(map[string]map[string]int),
		pendingBot:       make(map[string][]pendingBotRequest),
		ledger:           newTaskLedgerStore(dbPool),
		liveAssist:       make(map[string]*liveAssistSession),
	}
}

// Run executes the hub registration loop
func (h *Hub) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			h.expireLiveAssistSessions()
		case client := <-h.register:
			h.mutex.Lock()
			h.clients[client.ID] = client
			h.mutex.Unlock()
			slog.Info("websocket client registered successfully", "client_id", client.ID, "name", client.Name, "tenant_id", client.TenantID)

			if client.ConnectionType == "BOT" {
				h.resumeLiveAssistSessionsForBot(client)
				h.BroadcastEvent("bot:list-update:"+client.TenantID, h.GetActiveBotsList(client.TenantID))
			}

		case client := <-h.unregister:
			h.mutex.Lock()
			if _, ok := h.clients[client.ID]; ok {
				delete(h.clients, client.ID)
				close(client.Send)
				// Clean subscriptions
				for eventName, subs := range h.events {
					delete(subs, client.ID)
					if len(subs) == 0 {
						delete(h.events, eventName)
					}
				}
				delete(h.subscriptions, client.ID)
				delete(h.subscriptionRefs, client.ID)
				delete(h.pendingBot, client.ID)
				for botID, pending := range h.pendingBot {
					kept := pending[:0]
					for _, request := range pending {
						if request.RequesterID != client.ID {
							kept = append(kept, request)
						}
					}
					if len(kept) == 0 {
						delete(h.pendingBot, botID)
					} else {
						h.pendingBot[botID] = kept
					}
				}
				h.mutex.Unlock()
				h.releaseLiveAssistViewerByClient(client)

				if client.ConnectionType == "BOT" {
					h.BroadcastEvent("bot:list-update:"+client.TenantID, h.GetActiveBotsList(client.TenantID))
				}
			} else {
				h.mutex.Unlock()
			}

		case <-ctx.Done():
			return
		}
	}
}

// newUUID generates a crypto-random hex UUID-like string
func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// AuthenticateAndUpgrade upgrades HTTP request to WS and performs JWT authentication
func (h *Hub) AuthenticateAndUpgrade(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	name := r.URL.Query().Get("connection_name")
	connType := r.URL.Query().Get("connection_type")

	if token == "" || name == "" || connType == "" {
		http.Error(w, "missing required connection params (token, connection_name, connection_type)", http.StatusBadRequest)
		return
	}
	if strings.Contains(name, ":") {
		http.Error(w, "connection_name cannot contain ':'", http.StatusBadRequest)
		return
	}
	if connType != connectionTypeBot && connType != connectionTypeClient {
		http.Error(w, "invalid connection_type", http.StatusBadRequest)
		return
	}

	// 1. Authenticate connection based on type
	var tenantID string

	if connType == connectionTypeBot {
		// API Key authentication for bots
		err := h.dbPool.QueryRow(r.Context(), "SELECT id FROM master.tenant WHERE api_key = $1", token).Scan(&tenantID)
		if err != nil {
			slog.Warn("bot ws handshake failed: invalid api key", "err", err)
			http.Error(w, "invalid API key", http.StatusUnauthorized)
			return
		}
	} else {
		// JWT token authentication for clients (dashboard users)
		claims := jwt.MapClaims{}
		parser := jwt.NewParser()
		_, _, err := parser.ParseUnverified(token, &claims)
		if err != nil {
			http.Error(w, "malformed token", http.StatusUnauthorized)
			return
		}

		tenantID, _ = claims["tenant_id"].(string)
		if tenantID == "" {
			http.Error(w, "invalid token payload: missing tenant_id", http.StatusUnauthorized)
			return
		}

		// Query tenant secret from master.tenant
		var secret string
		err = h.dbPool.QueryRow(r.Context(), "SELECT secret FROM master.tenant WHERE id = $1", tenantID).Scan(&secret)
		if err != nil {
			slog.Error("failed to retrieve tenant credentials on ws handshake", "tenant_id", tenantID, "err", err)
			http.Error(w, "unauthorized tenant", http.StatusUnauthorized)
			return
		}

		// Verify token signature with secret
		parsedToken, err := jwt.Parse(token, func(t *jwt.Token) (interface{}, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			return []byte(secret), nil
		})

		if err != nil || !parsedToken.Valid {
			http.Error(w, "invalid token signature", http.StatusUnauthorized)
			return
		}
	}

	// 4. Upgrade connection
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("websocket upgrade failed", "err", err)
		return
	}

	clientID := newUUID()
	client := &Client{
		ID:             clientID,
		Hub:            h,
		Conn:           conn,
		Name:           name,
		TenantID:       tenantID,
		ConnectionType: connType,
		Inflight:       0,
		ConnectedAt:    time.Now().UnixMilli(),
		Status:         "ACTIVE",
		Send:           make(chan []byte, 256),
	}

	h.register <- client

	// Start pump routines
	go client.writePump()
	go client.readPump()

	// Send initial connected payload
	connectedPayload := map[string]interface{}{
		"event": "connected",
		"data": map[string]string{
			"id": clientID,
		},
	}
	bytes, _ := json.Marshal(connectedPayload)
	client.Send <- bytes
}

// BroadcastEvent sends an event broadcast frame to all clients subscribed to eventName
func (h *Hub) BroadcastEvent(eventName string, payload interface{}) {
	h.mutex.RLock()
	defer h.mutex.RUnlock()

	subs := h.events[eventName]
	if len(subs) == 0 {
		return
	}

	msg := map[string]interface{}{
		"event": "event",
		"data": map[string]interface{}{
			"eventName": eventName,
			"payload":   payload,
		},
	}

	bytes, err := json.Marshal(msg)
	if err != nil {
		slog.Error("failed to serialize broadcast event payload", "event", eventName, "err", err)
		return
	}

	for _, client := range subs {
		select {
		case client.Send <- bytes:
		default:
			// Buffer full, unregistering or skipping
			slog.Warn("client send buffer full, dropping message", "client_id", client.ID)
		}
	}
}

// DispatchTask selects an available BOT for the tenant and sends the task dispatch frame.
// Returns the dispatched bot client ID, or empty string if failed/no bot available.
func (h *Hub) DispatchTask(ctx context.Context, taskId string, tenantId string, module string, taskType string, payload interface{}) (string, error) {
	if !validTaskID(taskId) || tenantId == "" {
		return "", fmt.Errorf("task ID and tenant ID are required")
	}
	if numericTaskIDPattern.MatchString(taskId) && !isNumericTaskID(taskId) {
		return "", fmt.Errorf("numeric task ID is out of range")
	}
	if isNumericTaskID(taskId) && h.ledger != nil {
		owned, err := h.ledger.taskBelongsToTenant(ctx, taskId, tenantId)
		if err != nil {
			return "", fmt.Errorf("verify task ownership: %w", err)
		}
		if !owned {
			return "", fmt.Errorf("task does not belong to authenticated tenant")
		}
	}

	h.mutex.Lock()
	if _, assigned := h.taskRoutes[tenantTaskKey(tenantId, taskId)]; assigned {
		h.mutex.Unlock()
		return "", fmt.Errorf("task is already assigned")
	}
	bot := h.getAvailableBot(tenantId)
	if bot == nil {
		h.mutex.Unlock()
		status := "FAILED"
		if isNumericTaskID(taskId) && h.dbPool != nil {
			status = "QUEUED"
			taskIDValue, _ := numericTaskIDValue(taskId)
			_, err := h.dbPool.Exec(ctx,
				"UPDATE master.task_queue SET error_message = 'no bot available to handle the task', updated_at = NOW() WHERE id = $1 AND tenant_id = $2",
				taskIDValue, tenantId,
			)
			if err != nil {
				slog.Error("failed to update task queue on no bot available", "task_id", taskId, "err", err)
			}
		}

		h.BroadcastEvent("task:status:"+taskId, map[string]interface{}{
			"taskId":        taskId,
			"status":        status,
			"error_message": "no bot available to handle the task",
		})
		h.mutex.Lock()
		h.taskCache[tenantTaskKey(tenantId, taskId)] = TaskCachedStatus{
			Status:       status,
			ErrorMessage: "no bot available to handle the task",
			TenantID:     tenantId,
			Timestamp:    time.Now(),
		}
		h.mutex.Unlock()
		return "", fmt.Errorf("no bot available to handle the task")
	}

	executionID := newUUID()
	route := taskRoute{
		ClientID:        bot.ID,
		TenantID:        tenantId,
		BotName:         bot.Name,
		ExecutionID:     executionID,
		LegacyEventName: legacyEmailEventName(payload),
	}
	bot.Inflight++
	h.taskRoutes[tenantTaskKey(tenantId, taskId)] = route
	h.mutex.Unlock()

	dispatchMsg := map[string]interface{}{
		"event": "task-dispatch",
		"data": map[string]interface{}{
			"taskId":      taskId,
			"executionId": executionID,
			"module":      module,
			"type":        taskType,
			"maxRetries":  0,
			"payload":     payload,
		},
	}

	bytes, err := json.Marshal(dispatchMsg)
	if err != nil {
		h.rollbackDispatch(taskId, route)
		return "", err
	}
	if h.ledger != nil {
		if err := h.ledger.assign(ctx, taskId, route); err != nil {
			h.rollbackDispatch(taskId, route)
			return "", fmt.Errorf("persist task assignment: %w", err)
		}
	}

	select {
	case bot.Send <- bytes:
		return bot.ID, nil
	default:
		h.rollbackDispatch(taskId, route)
		if h.ledger != nil {
			if err := h.ledger.deleteAssignment(ctx, taskId, executionID); err != nil {
				slog.Error("failed to roll back persisted task assignment", "task_id", taskId, "execution_id", executionID, "err", err)
			}
		}
		return "", fmt.Errorf("failed to write to bot send channel")
	}
}

func (h *Hub) rollbackDispatch(taskID string, route taskRoute) {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	key := tenantTaskKey(route.TenantID, taskID)
	current, ok := h.taskRoutes[key]
	if !ok || current.ExecutionID != route.ExecutionID {
		return
	}
	delete(h.taskRoutes, key)
	if bot := h.clients[route.ClientID]; bot != nil && bot.Inflight > 0 {
		bot.Inflight--
	}
}

func (h *Hub) getAvailableBot(tenantId string) *Client {
	var candidates []*Client
	for _, c := range h.clients {
		if c.TenantID == tenantId && c.ConnectionType == "BOT" && c.Status == "ACTIVE" {
			candidates = append(candidates, c)
		}
	}

	if len(candidates) == 0 {
		return nil
	}

	if len(candidates) == 1 {
		return candidates[0]
	}

	// Sort candidates by inflight task count ascending, then by connectedAt timestamp ascending
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Inflight != candidates[j].Inflight {
			return candidates[i].Inflight < candidates[j].Inflight
		}
		return candidates[i].ConnectedAt < candidates[j].ConnectedAt
	})

	return candidates[0]
}

// handleIncomingEvent routes parsed WS frames from clients to appropriate handlers
func (h *Hub) handleIncomingEvent(client *Client, msg IncomingWSMessage) {
	if !incomingEventAllowed(client.ConnectionType, msg.Event) {
		h.sendProtocolError(client, msg.Event, "event is not allowed for authenticated connection type")
		return
	}

	switch msg.Event {
	case "task-accept":
		h.handleTaskAcceptedEvent(client, msg.Data)

	case "task-reject":
		h.handleTaskRejectedEvent(client, msg.Data)

	case "task-done":
		h.handleTaskDoneEvent(client, msg.Data)

	case "subscribe-event":
		h.handleSubscribeEvent(client, msg.Data)

	case "unsubscribe-event":
		h.handleUnsubscribeEvent(client, msg.Data, "unsubscribe-event-ack")

	case "subscribe-email-context":
		h.handleSubscribeEmailContext(client, msg.Data)

	case "unsubscribe-email-context":
		h.handleUnsubscribeEvent(client, msg.Data, "unsubscribe-email-context-ack")

	case "bot:status-change":
		var data struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(msg.Data, &data); err != nil {
			return
		}
		if data.Status != "ACTIVE" && data.Status != "STANDBY" {
			h.sendProtocolError(client, msg.Event, "status must be ACTIVE or STANDBY")
			return
		}
		h.mutex.Lock()
		client.Status = data.Status
		tenantID := client.TenantID
		h.mutex.Unlock()

		h.BroadcastEvent("bot:list-update:"+tenantID, h.GetActiveBotsList(tenantID))

	case "bot:log":
		channel := fmt.Sprintf("bot:logs:%s:%s", client.TenantID, client.Name)
		h.BroadcastEvent(channel, msg.Data)

	case "bot:config-response", "bot:config-sync":
		channel := fmt.Sprintf("bot:config:%s:%s", client.TenantID, client.Name)
		h.BroadcastEvent(channel, msg.Data)
		if msg.Event == "bot:config-response" {
			h.routeBotResponse(client, msg.Data)
		}

	case "bot:config-update-result":
		h.routeBotResponse(client, msg.Data)

	case "command:log", "command:input-request":
		var data struct {
			CommandID string `json:"commandId"`
		}
		if err := json.Unmarshal(msg.Data, &data); err != nil {
			return
		}
		if _, err := h.authorizeTaskSender(client, data.CommandID, ""); err != nil {
			h.sendProtocolError(client, msg.Event, err.Error())
			return
		}
		h.BroadcastEvent("command:status:"+data.CommandID, msg.Data)

	case "command:input-response":
		var data struct {
			CommandID string `json:"commandId"`
		}
		if err := json.Unmarshal(msg.Data, &data); err != nil {
			return
		}
		route, err := h.resolveTaskRoute(client, data.CommandID, "", false)
		if err != nil {
			h.sendProtocolError(client, msg.Event, err.Error())
			return
		}
		h.mutex.RLock()
		bot := h.clients[route.ClientID]
		h.mutex.RUnlock()

		if bot != nil {
			rawMsg, err := json.Marshal(msg)
			if err == nil {
				select {
				case bot.Send <- rawMsg:
				default:
				}
			}
		}

	case "bot:config-request", "bot:config-update", "bot:standby", "bot:resume", "bot:restart":
		var data struct {
			BotName   string `json:"botName"`
			RequestID string `json:"requestId"`
		}
		if err := json.Unmarshal(msg.Data, &data); err != nil {
			slog.Error("failed to unmarshal bot control payload", "err", err, "raw", string(msg.Data))
			return
		}
		slog.Info("received bot control event", "event", msg.Event, "botName", data.BotName, "clientTenant", client.TenantID)

		h.mutex.RLock()
		var bot *Client
		var connectedBotNames []string
		for _, c := range h.clients {
			if c.ConnectionType == "BOT" {
				connectedBotNames = append(connectedBotNames, fmt.Sprintf("%s (tenant: %s)", c.Name, c.TenantID))
			}
			if c.TenantID == client.TenantID && c.ConnectionType == "BOT" && c.Name == data.BotName {
				bot = c
			}
		}
		h.mutex.RUnlock()

		if bot != nil {
			slog.Info("forwarding control event to bot", "event", msg.Event, "botName", data.BotName)
			rawMsg, err := json.Marshal(msg)
			if err == nil {
				tracksResponse := msg.Event == "bot:config-request" || msg.Event == "bot:config-update"
				request := pendingBotRequest{
					RequesterID: client.ID,
					RequestID:   data.RequestID,
					Event:       msg.Event,
					BotName:     data.BotName,
					CreatedAt:   time.Now(),
				}
				if tracksResponse {
					h.addPendingBotRequest(bot.ID, request)
				}
				select {
				case bot.Send <- rawMsg:
					slog.Info("sent control event bytes to bot", "event", msg.Event, "botName", data.BotName)
				default:
					if tracksResponse {
						h.removePendingBotRequest(bot.ID, request)
					}
					slog.Error("bot send buffer full", "botName", data.BotName)
					h.sendBotRequestResult(client, msg.Event, data.BotName, data.RequestID, "error", "bot send buffer full", nil)
				}
			}
		} else {
			slog.Warn("bot not found for control event", "event", msg.Event, "botName", data.BotName, "availableBots", connectedBotNames)
			h.sendBotRequestResult(client, msg.Event, data.BotName, data.RequestID, "error", "bot is not connected", nil)
		}

	case "bot:attention-create":
		h.handleBotAttentionCreate(client, msg.Data)

	case "bot:attention-update":
		h.handleBotAttentionUpdate(client, msg.Data)

	case "bot:attention-reconcile":
		h.handleBotAttentionReconcile(client, msg.Data)

	case "live-assist:join":
		h.handleClientLiveAssistJoin(client, msg.Data)

	case "live-assist:leave":
		h.handleClientLiveAssistLeave(client, msg.Data)

	case "live-assist:input", "live-assist:finish", "live-assist:cancel":
		h.handleClientLiveAssistControl(client, msg.Event, msg.Data)

	case "live-assist:state":
		h.handleBotLiveAssistState(client, msg.Data)

	case "live-assist:frame":
		h.handleBotLiveAssistFrame(client, msg.Data)

	case "bot:restart-ack":
		// The acknowledgement is accepted for compatibility; restart is already fire-and-forget.
	}
}

type BotInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	TenantID    string `json:"tenantId"`
	Status      string `json:"status"`
	ConnectedAt int64  `json:"connectedAt"`
	Inflight    int    `json:"inflightTasks"`
}

func (h *Hub) GetActiveBotsList(tenantID string) []BotInfo {
	h.mutex.RLock()
	defer h.mutex.RUnlock()

	var bots []BotInfo
	for _, c := range h.clients {
		if c.TenantID == tenantID && c.ConnectionType == "BOT" {
			status := c.Status
			if status == "" {
				status = "ACTIVE"
			}
			bots = append(bots, BotInfo{
				ID:          c.ID,
				Name:        c.Name,
				TenantID:    c.TenantID,
				Status:      status,
				ConnectedAt: c.ConnectedAt,
				Inflight:    c.Inflight,
			})
		}
	}
	return bots
}

func (h *Hub) ForwardToBot(tenantID string, botName string, message []byte) error {
	h.mutex.RLock()
	defer h.mutex.RUnlock()

	for _, c := range h.clients {
		if c.TenantID == tenantID && c.ConnectionType == "BOT" && c.Name == botName {
			select {
			case c.Send <- message:
				return nil
			default:
				return fmt.Errorf("bot connection send buffer full")
			}
		}
	}
	return fmt.Errorf("bot '%s' is not connected", botName)
}

func (h *Hub) DispatchTaskHandler(w http.ResponseWriter, r *http.Request) {
	uCtx, ok := middleware.GetUserContext(r.Context())
	if !ok {
		response.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		TaskID string `json:"taskId"`
		Data   struct {
			Module     string `json:"module"`
			Type       string `json:"type"`
			ExecuteAt  string `json:"executeAt"`
			MaxRetries int    `json:"maxRetries"`
			Payload    string `json:"payload"`
		} `json:"data"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, http.StatusBadRequest, "invalid request body", err)
		return
	}

	if req.TaskID == "" || req.Data.Module == "" || req.Data.Type == "" {
		response.Error(w, http.StatusBadRequest, "taskId, data.module, and data.type are required")
		return
	}

	var parsedPayload interface{}
	if err := json.Unmarshal([]byte(req.Data.Payload), &parsedPayload); err != nil {
		// Fallback to raw string if it is not a valid JSON string
		parsedPayload = req.Data.Payload
	}

	botID, err := h.DispatchTask(
		r.Context(),
		req.TaskID,
		uCtx.TenantID,
		req.Data.Module,
		req.Data.Type,
		parsedPayload,
	)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, err.Error(), err)
		return
	}

	response.JSON(w, http.StatusOK, map[string]string{
		"taskId": req.TaskID,
		"botId":  botID,
	})
}

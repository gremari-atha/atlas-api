package websocket

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIncomingEventRoleMatrix(t *testing.T) {
	tests := []struct {
		connectionType string
		event          string
		want           bool
	}{
		{connectionTypeBot, "task-done", true},
		{connectionTypeBot, "bot:config-sync", true},
		{connectionTypeBot, "bot:config-update-result", true},
		{connectionTypeBot, "command:input-request", true},
		{connectionTypeBot, "bot:config-request", false},
		{connectionTypeBot, "bot:config-update", false},
		{connectionTypeBot, "bot:standby", false},
		{connectionTypeBot, "bot:resume", false},
		{connectionTypeBot, "bot:restart", false},
		{connectionTypeBot, "command:input-response", false},
		{connectionTypeClient, "subscribe-event", true},
		{connectionTypeClient, "subscribe-email-context", false},
		{connectionTypeClient, "bot:config-update", true},
		{connectionTypeClient, "command:input-response", true},
		{connectionTypeClient, "task-accept", false},
		{connectionTypeClient, "task-reject", false},
		{connectionTypeClient, "task-done", false},
		{connectionTypeClient, "bot:status-change", false},
		{connectionTypeClient, "bot:log", false},
		{connectionTypeClient, "bot:config-response", false},
		{connectionTypeClient, "bot:config-sync", false},
		{connectionTypeClient, "command:log", false},
		{connectionTypeClient, "command:input-request", false},
		{"OTHER", "subscribe-event", false},
		{connectionTypeClient, "unknown-event", false},
	}

	for _, tt := range tests {
		t.Run(tt.connectionType+"/"+tt.event, func(t *testing.T) {
			if got := incomingEventAllowed(tt.connectionType, tt.event); got != tt.want {
				t.Fatalf("incomingEventAllowed(%q, %q) = %v, want %v", tt.connectionType, tt.event, got, tt.want)
			}
		})
	}
}

func TestAuthenticateAndUpgradeRejectsUnknownConnectionType(t *testing.T) {
	hub := NewHub(nil)
	req := httptest.NewRequest(http.MethodGet, "/ws?token=x&connection_name=test&connection_type=OTHER", nil)
	res := httptest.NewRecorder()

	hub.AuthenticateAndUpgrade(res, req)

	if res.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", res.Code, http.StatusBadRequest)
	}
}

func TestSubscriptionAuthorizationIsTenantScoped(t *testing.T) {
	hub := NewHub(nil)
	hub.taskRoutes[tenantTaskKey("tenant-a", "command-1")] = taskRoute{TenantID: "tenant-a", ExecutionID: "execution-1"}
	hub.taskCache[tenantTaskKey("tenant-a", "completed-1")] = TaskCachedStatus{TenantID: "tenant-a"}

	tenantA := testClient(hub, "client-a", "tenant-a", connectionTypeClient)
	tenantB := testClient(hub, "client-b", "tenant-b", connectionTypeClient)

	allowed := []string{
		"bot:list-update:tenant-a",
		"bot:logs:tenant-a:bot-1",
		"bot:config:tenant-a:bot-1",
		"command:status:command-1",
		"task:status:completed-1",
		"tenant-a:user_example_com:connection-status-changed",
	}
	for _, eventName := range allowed {
		if err := hub.authorizeSubscription(tenantA, eventName); err != nil {
			t.Errorf("authorizeSubscription(%q) returned error: %v", eventName, err)
		}
	}

	rejected := []string{
		"bot:list-update:tenant-a",
		"bot:logs:tenant-a:bot-1",
		"bot:config:tenant-a:bot-1",
		"command:status:command-1",
		"task:status:completed-1",
		"tenant-a:user_example_com:connection-status-changed",
		"user_example_com",
		"arbitrary-channel",
	}
	for _, eventName := range rejected {
		if err := hub.authorizeSubscription(tenantB, eventName); err == nil {
			t.Errorf("authorizeSubscription(%q) unexpectedly succeeded for tenant-b", eventName)
		}
	}
}

func TestLegacyEmailSubscriptionRequiresAssignedBotTask(t *testing.T) {
	hub := NewHub(nil)
	assigned := testClient(hub, "bot-a", "tenant-a", connectionTypeBot)
	assigned.Name = "worker-a"
	unassigned := testClient(hub, "bot-b", "tenant-a", connectionTypeBot)
	unassigned.Name = "worker-b"
	client := testClient(hub, "client-a", "tenant-a", connectionTypeClient)
	hub.clients[assigned.ID] = assigned
	hub.clients[unassigned.ID] = unassigned
	hub.taskRoutes[tenantTaskKey("tenant-a", "command-1")] = taskRoute{
		ClientID:        assigned.ID,
		TenantID:        assigned.TenantID,
		BotName:         assigned.Name,
		ExecutionID:     "execution-1",
		LegacyEventName: "info_netflix_com",
	}

	if err := hub.authorizeSubscription(assigned, "info_netflix_com"); err != nil {
		t.Fatalf("assigned bot legacy subscription returned error: %v", err)
	}
	if err := hub.authorizeSubscription(unassigned, "info_netflix_com"); err == nil {
		t.Fatal("unassigned bot legacy subscription unexpectedly succeeded")
	}
	if err := hub.authorizeSubscription(client, "info_netflix_com"); err == nil {
		t.Fatal("client legacy subscription unexpectedly succeeded")
	}
	if got := legacyEmailEventName(map[string]any{"email": "Info@Netflix.COM"}); got != "info_netflix_com" {
		t.Fatalf("legacyEmailEventName() = %q, want info_netflix_com", got)
	}
}

func TestSubscribeEmailContextCanonicalizesTenantAndSupportsRefcounts(t *testing.T) {
	hub := NewHub(nil)
	client := testClient(hub, "bot-1", "tenant-a", connectionTypeBot)
	client.Name = "worker-a"
	hub.clients[client.ID] = client
	hub.taskRoutes[tenantTaskKey("tenant-a", "task-1")] = taskRoute{
		ClientID:        client.ID,
		TenantID:        client.TenantID,
		BotName:         client.Name,
		ExecutionID:     "execution-1",
		LegacyEventName: "info_netflix_com",
	}
	raw := json.RawMessage(`{"taskId":"task-1","emailAddress":"Info@Netflix.COM","context":"connection-success","requestId":"request-1"}`)

	hub.handleSubscribeEmailContext(client, raw)
	firstACK := readFrame(t, client.Send)
	if firstACK.Event != "subscribe-email-context-ack" {
		t.Fatalf("ACK event = %q, want subscribe-email-context-ack", firstACK.Event)
	}
	var firstData struct {
		EventName      string `json:"eventName"`
		SubscriptionID string `json:"subscriptionId"`
		Status         string `json:"status"`
	}
	if err := json.Unmarshal(firstACK.Data, &firstData); err != nil {
		t.Fatal(err)
	}
	if firstData.EventName != "tenant-a:info_netflix_com:connection-success" || firstData.SubscriptionID == "" || firstData.Status != "success" {
		t.Fatalf("unexpected first ACK: %+v", firstData)
	}

	hub.handleSubscribeEmailContext(client, raw)
	secondACK := readFrame(t, client.Send)
	var secondData struct {
		SubscriptionID string `json:"subscriptionId"`
	}
	if err := json.Unmarshal(secondACK.Data, &secondData); err != nil {
		t.Fatal(err)
	}
	if secondData.SubscriptionID == "" || secondData.SubscriptionID == firstData.SubscriptionID {
		t.Fatalf("second subscription ID = %q, want a distinct ID", secondData.SubscriptionID)
	}

	eventName, _, ok := hub.unsubscribe(client, "", firstData.SubscriptionID)
	if !ok || eventName != firstData.EventName {
		t.Fatalf("first unsubscribe = (%q, %v), want (%q, true)", eventName, ok, firstData.EventName)
	}
	if _, subscribed := hub.events[firstData.EventName][client.ID]; !subscribed {
		t.Fatal("client was removed before the second subscription was released")
	}
	if _, _, ok := hub.unsubscribe(client, "", secondData.SubscriptionID); !ok {
		t.Fatal("second unsubscribe failed")
	}
	if _, exists := hub.events[firstData.EventName]; exists {
		t.Fatal("event remained subscribed after final reference was released")
	}
}

func TestTaskDoneIsIdempotentByCompletionID(t *testing.T) {
	hub := NewHub(nil)
	bot := testClient(hub, "bot-1", "tenant-a", connectionTypeBot)
	bot.Name = "worker-a"
	bot.Inflight = 1
	subscriber := testClient(hub, "client-1", "tenant-a", connectionTypeClient)
	hub.clients[bot.ID] = bot
	hub.clients[subscriber.ID] = subscriber
	hub.taskRoutes[tenantTaskKey(bot.TenantID, "legacy-command")] = taskRoute{
		ClientID:    bot.ID,
		TenantID:    bot.TenantID,
		BotName:     bot.Name,
		ExecutionID: "execution-1",
	}
	hub.subscribe(subscriber, "command:status:legacy-command")

	raw := json.RawMessage(`{"taskId":"legacy-command","executionId":"execution-1","completionId":"completion-1","status":"COMPLETED"}`)
	hub.handleTaskDoneEvent(bot, raw)
	firstACK := readFrame(t, bot.Send)
	assertTaskDoneACK(t, firstACK, false)
	_ = readFrame(t, subscriber.Send)

	hub.handleTaskDoneEvent(bot, raw)
	secondACK := readFrame(t, bot.Send)
	assertTaskDoneACK(t, secondACK, true)

	if bot.Inflight != 0 {
		t.Fatalf("bot inflight = %d, want 0", bot.Inflight)
	}
	select {
	case frame := <-subscriber.Send:
		t.Fatalf("duplicate completion rebroadcast frame: %s", frame)
	default:
	}
}

func TestTaskDoneRejectsUnassignedBot(t *testing.T) {
	hub := NewHub(nil)
	assigned := testClient(hub, "bot-1", "tenant-a", connectionTypeBot)
	assigned.Name = "worker-a"
	attacker := testClient(hub, "bot-2", "tenant-a", connectionTypeBot)
	attacker.Name = "worker-b"
	hub.clients[assigned.ID] = assigned
	hub.clients[attacker.ID] = attacker
	hub.taskRoutes[tenantTaskKey(assigned.TenantID, "legacy-command")] = taskRoute{
		ClientID:    assigned.ID,
		TenantID:    assigned.TenantID,
		BotName:     assigned.Name,
		ExecutionID: "execution-1",
	}

	hub.handleTaskDoneEvent(attacker, json.RawMessage(`{"taskId":"legacy-command","status":"COMPLETED"}`))
	ack := readFrame(t, attacker.Send)
	if ack.Event != "task-done-ack" {
		t.Fatalf("event = %q, want task-done-ack", ack.Event)
	}
	var data struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(ack.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Status != "error" {
		t.Fatalf("status = %q, want error", data.Status)
	}
	if _, exists := hub.taskRoutes[tenantTaskKey(assigned.TenantID, "legacy-command")]; !exists {
		t.Fatal("unauthorized completion removed the task route")
	}
}

func TestDispatchSendFailureRollsBackRoutingAndInflight(t *testing.T) {
	hub := NewHub(nil)
	bot := testClient(hub, "bot-1", "tenant-a", connectionTypeBot)
	bot.Name = "worker-a"
	bot.Status = "ACTIVE"
	bot.Send = make(chan []byte)
	hub.clients[bot.ID] = bot

	if _, err := hub.DispatchTask(context.Background(), "legacy-command", bot.TenantID, "module", "type", nil); err == nil {
		t.Fatal("DispatchTask() succeeded with a blocked bot send channel")
	}
	if bot.Inflight != 0 {
		t.Fatalf("bot inflight = %d, want 0", bot.Inflight)
	}
	if _, exists := hub.taskRoutes[tenantTaskKey(bot.TenantID, "legacy-command")]; exists {
		t.Fatal("failed dispatch retained task routing")
	}
}

func TestConfigUpdateResultIsRequestCorrelated(t *testing.T) {
	hub := NewHub(nil)
	client := testClient(hub, "client-1", "tenant-a", connectionTypeClient)
	bot := testClient(hub, "bot-1", "tenant-a", connectionTypeBot)
	bot.Name = "worker-a"
	hub.clients[client.ID] = client
	hub.clients[bot.ID] = bot

	hub.handleIncomingEvent(client, IncomingWSMessage{
		Event: "bot:config-update",
		Data:  json.RawMessage(`{"botName":"worker-a","requestId":"request-1","config":{}}`),
	})
	_ = readFrame(t, bot.Send)
	hub.handleIncomingEvent(bot, IncomingWSMessage{
		Event: "bot:config-update-result",
		Data:  json.RawMessage(`{"requestId":"request-1","status":"success","config":{},"metadata":{}}`),
	})

	result := readFrame(t, client.Send)
	if result.Event != "bot:config-update-result" {
		t.Fatalf("event = %q, want bot:config-update-result", result.Event)
	}
	var data struct {
		RequestID string `json:"requestId"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(result.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.RequestID != "request-1" || data.Status != "success" {
		t.Fatalf("unexpected result: %+v", data)
	}
}

func TestConfigUpdateMissingBotReturnsCorrelatedError(t *testing.T) {
	hub := NewHub(nil)
	client := testClient(hub, "client-1", "tenant-a", connectionTypeClient)
	hub.clients[client.ID] = client

	hub.handleIncomingEvent(client, IncomingWSMessage{
		Event: "bot:config-update",
		Data:  json.RawMessage(`{"botName":"missing","requestId":"request-2","config":{}}`),
	})

	result := readFrame(t, client.Send)
	if result.Event != "bot:config-update-result" {
		t.Fatalf("event = %q, want bot:config-update-result", result.Event)
	}
	var data struct {
		RequestID string `json:"requestId"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(result.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.RequestID != "request-2" || data.Status != "error" {
		t.Fatalf("unexpected result: %+v", data)
	}
}

func testClient(hub *Hub, id, tenantID, connectionType string) *Client {
	return &Client{
		ID:             id,
		Hub:            hub,
		Name:           id,
		TenantID:       tenantID,
		ConnectionType: connectionType,
		Send:           make(chan []byte, 16),
	}
}

func readFrame(t *testing.T, frames <-chan []byte) IncomingWSMessage {
	t.Helper()
	var frame IncomingWSMessage
	if err := json.Unmarshal(<-frames, &frame); err != nil {
		t.Fatal(err)
	}
	return frame
}

func assertTaskDoneACK(t *testing.T, frame IncomingWSMessage, duplicate bool) {
	t.Helper()
	if frame.Event != "task-done-ack" {
		t.Fatalf("ACK event = %q, want task-done-ack", frame.Event)
	}
	var data struct {
		Status    string `json:"status"`
		Duplicate bool   `json:"duplicate"`
	}
	if err := json.Unmarshal(frame.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Status != "success" || data.Duplicate != duplicate {
		t.Fatalf("ACK = %+v, want status success and duplicate %v", data, duplicate)
	}
}

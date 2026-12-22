package websocket

import (
	"encoding/json"
	"testing"
)

func TestAttentionIncomingEventRoleMatrix(t *testing.T) {
	botEvents := []string{
		"bot:attention-create",
		"bot:attention-update",
		"bot:attention-reconcile",
		"live-assist:state",
		"live-assist:frame",
	}
	for _, event := range botEvents {
		if !incomingEventAllowed(connectionTypeBot, event) {
			t.Errorf("bot event %q should be allowed", event)
		}
		if incomingEventAllowed(connectionTypeClient, event) {
			t.Errorf("client should not be allowed to send %q", event)
		}
	}
	clientEvents := []string{
		"live-assist:join",
		"live-assist:leave",
		"live-assist:input",
		"live-assist:finish",
		"live-assist:cancel",
	}
	for _, event := range clientEvents {
		if !incomingEventAllowed(connectionTypeClient, event) {
			t.Errorf("client event %q should be allowed", event)
		}
		if incomingEventAllowed(connectionTypeBot, event) {
			t.Errorf("bot should not be allowed to send %q", event)
		}
	}
	if incomingEventAllowed(connectionTypeBot, "attention:respond") {
		t.Error("bot must receive attention:respond from server, not send it")
	}
}

func TestAttentionSubscriptionAuthorizationIsTenantScoped(t *testing.T) {
	hub := NewHub(nil)
	clientA := testClient(hub, "client-a", "tenant-a", connectionTypeClient)
	clientB := testClient(hub, "client-b", "tenant-b", connectionTypeClient)

	if err := hub.authorizeSubscription(clientA, "bot:attention:tenant-a"); err != nil {
		t.Fatalf("tenant-a attention subscription rejected: %v", err)
	}
	if err := hub.authorizeSubscription(clientB, "bot:attention:tenant-a"); err == nil {
		t.Fatal("cross-tenant attention subscription should be rejected")
	}
	if err := hub.authorizeSubscription(clientA, "bot:attention:"); err == nil {
		t.Fatal("empty tenant attention subscription should be rejected")
	}
}

func TestAttentionHelpersValidateIDsAndPayloads(t *testing.T) {
	if !validAttentionID("11111111-1111-1111-1111-111111111111") {
		t.Fatal("expected valid uuid")
	}
	if validAttentionID("not-a-uuid") {
		t.Fatal("expected invalid uuid rejection")
	}
	statuses := normalizeAttentionStatuses("pending, processing,bogus,resolved")
	if len(statuses) != 3 || statuses[0] != "pending" || statuses[2] != "resolved" {
		t.Fatalf("unexpected statuses: %#v", statuses)
	}
	if got := jsonStringField(json.RawMessage(`{"action":"login_again"}`), "action"); got != "login_again" {
		t.Fatalf("jsonStringField = %q", got)
	}
	if got := jsonStringField(json.RawMessage(`not json`), "action"); got != "" {
		t.Fatalf("invalid json should yield empty string, got %q", got)
	}
}

func TestAttentionCreateBroadcastsWithoutDatabase(t *testing.T) {
	hub := NewHub(nil)
	dashboard := testClient(hub, "client-a", "tenant-a", connectionTypeClient)
	dashboard.Send = make(chan []byte, 4)
	bot := testClient(hub, "bot-a", "tenant-a", connectionTypeBot)
	bot.Name = "worker-a"
	hub.clients[dashboard.ID] = dashboard
	hub.clients[bot.ID] = bot
	hub.events["bot:attention:tenant-a"] = map[string]*Client{dashboard.ID: dashboard}

	payload, _ := json.Marshal(map[string]any{
		"id":   "11111111-1111-1111-1111-111111111111",
		"kind": "otp",
	})
	hub.handleIncomingEvent(bot, IncomingWSMessage{
		Event: "bot:attention-create",
		Data:  payload,
	})
	select {
	case message := <-dashboard.Send:
		var frame struct {
			Event string `json:"event"`
			Data  struct {
				EventName string         `json:"eventName"`
				Payload   map[string]any `json:"payload"`
			} `json:"data"`
		}
		if err := json.Unmarshal(message, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Event != "event" || frame.Data.EventName != "bot:attention:tenant-a" {
			t.Fatalf("unexpected broadcast frame: %+v", frame)
		}
		if frame.Data.Payload["action"] != "create" {
			t.Fatalf("expected create action, got %#v", frame.Data.Payload)
		}
	default:
		t.Fatal("expected attention broadcast to dashboard")
	}
}

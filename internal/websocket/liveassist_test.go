package websocket

import (
	"encoding/json"
	"testing"
)

func setupLiveAssistFixture(t *testing.T) (*Hub, *Client, *Client, string) {
	t.Helper()
	hub := NewHub(nil)
	bot := testClient(hub, "bot-a", "tenant-a", connectionTypeBot)
	bot.Name = "worker-a"
	viewer := testClient(hub, "viewer-a", "tenant-a", connectionTypeClient)
	hub.clients[bot.ID] = bot
	hub.clients[viewer.ID] = viewer
	requestID := "11111111-1111-1111-1111-111111111111"
	hub.liveAssist[requestID] = &liveAssistSession{
		RequestID:      requestID,
		TenantID:       "tenant-a",
		BotName:        "worker-a",
		ViewerClientID: viewer.ID,
	}
	return hub, bot, viewer, requestID
}

func TestLiveAssistFrameRoutesOnlyToSessionViewer(t *testing.T) {
	hub, bot, viewer, requestID := setupLiveAssistFixture(t)
	otherViewer := testClient(hub, "viewer-b", "tenant-a", connectionTypeClient)
	hub.clients[otherViewer.ID] = otherViewer

	raw, _ := json.Marshal(map[string]any{
		"requestId": requestID,
		"seq":       1,
		"width":     1366,
		"height":    768,
		"bytes":     1200,
		"data":      "AAAA",
	})
	hub.handleIncomingEvent(bot, IncomingWSMessage{Event: "live-assist:frame", Data: raw})
	frame := readFrame(t, viewer.Send)
	if frame.Event != "live-assist:frame" {
		t.Fatalf("viewer event = %q", frame.Event)
	}
	var data map[string]any
	if err := json.Unmarshal(frame.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["requestId"] != requestID || data["data"] != "AAAA" {
		t.Fatalf("unexpected frame payload: %#v", data)
	}
	select {
	case unexpected := <-otherViewer.Send:
		t.Fatalf("other viewer received frame: %s", string(unexpected))
	default:
	}

	// A different bot in the same tenant cannot route frames to this session.
	otherBot := testClient(hub, "bot-b", "tenant-a", connectionTypeBot)
	otherBot.Name = "worker-b"
	hub.clients[otherBot.ID] = otherBot
	hub.handleIncomingEvent(otherBot, IncomingWSMessage{Event: "live-assist:frame", Data: raw})
	select {
	case unexpected := <-viewer.Send:
		t.Fatalf("viewer received frame from wrong bot: %s", string(unexpected))
	default:
	}
}

func TestLiveAssistFinalStateClosesSessionAndInputNeedsViewer(t *testing.T) {
	hub, bot, viewer, requestID := setupLiveAssistFixture(t)
	// Non-viewer input is rejected immediately and never forwarded.
	other := testClient(hub, "viewer-x", "tenant-a", connectionTypeClient)
	hub.clients[other.ID] = other
	input, _ := json.Marshal(map[string]any{"requestId": requestID, "type": "click", "x": 1, "y": 2})
	hub.handleIncomingEvent(other, IncomingWSMessage{Event: "live-assist:input", Data: input})
	errFrame := readFrame(t, other.Send)
	if errFrame.Event != "live-assist:error" {
		t.Fatalf("expected live-assist:error, got %q", errFrame.Event)
	}
	select {
	case unexpected := <-bot.Send:
		t.Fatalf("bot should not receive non-viewer input: %s", string(unexpected))
	default:
	}

	state, _ := json.Marshal(map[string]any{
		"requestId": requestID,
		"status":    "resolved",
		"note":      "done",
	})
	hub.handleIncomingEvent(bot, IncomingWSMessage{Event: "live-assist:state", Data: state})
	forwarded := readFrame(t, viewer.Send)
	if forwarded.Event != "live-assist:state" {
		t.Fatalf("expected viewer state update, got %q", forwarded.Event)
	}
	if _, ok := hub.liveAssist[requestID]; ok {
		t.Fatal("final state should close the live assist session")
	}
}

func TestLiveAssistViewerAndBotDisconnectLifecycle(t *testing.T) {
	hub, bot, viewer, requestID := setupLiveAssistFixture(t)
	// Bot disconnect keeps the session but marks disconnected and notifies viewer.
	hub.releaseLiveAssistForClient(bot)
	stateFrame := readFrame(t, viewer.Send)
	if stateFrame.Event != "live-assist:state" {
		t.Fatalf("expected state frame, got %q", stateFrame.Event)
	}
	var state map[string]any
	if err := json.Unmarshal(stateFrame.Data, &state); err != nil {
		t.Fatal(err)
	}
	if state["status"] != "bot_disconnected" {
		t.Fatalf("status = %#v", state["status"])
	}
	session := hub.liveAssist[requestID]
	if session == nil || !session.BotDisconnected {
		t.Fatal("session should remain with BotDisconnected=true")
	}

	// Viewer disconnect releases the viewer slot and notifies the bot to stop streaming.
	hub.releaseLiveAssistForClient(viewer)
	if _, ok := hub.liveAssist[requestID]; ok {
		t.Fatal("viewer disconnect should release session slot")
	}
	leave := readFrame(t, bot.Send)
	if leave.Event != "live-assist:leave" {
		t.Fatalf("expected live-assist:leave to bot, got %q", leave.Event)
	}
}

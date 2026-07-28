package redisrelay

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type broadcastCall struct {
	eventName string
	payload   interface{}
}

type recordingBroadcaster struct {
	calls []broadcastCall
}

func (b *recordingBroadcaster) BroadcastEvent(eventName string, payload interface{}) {
	b.calls = append(b.calls, broadcastCall{eventName: eventName, payload: payload})
}

func testV1Event() EmailContextEvent {
	return EmailContextEvent{
		Version:           emailContextEventVersion,
		EventID:           "email:v1:event-123",
		TenantID:          "tenant-a",
		MailboxEmail:      "Info@Netflix.COM",
		Context:           "netflixOtp",
		OccurredAt:        time.Date(2026, time.July, 28, 9, 10, 11, 0, time.UTC),
		Subject:           "Netflix OTP Code",
		ExtractMethod:     "OTP_EXTRACT",
		Data:              "123456",
		Provider:          "gmail",
		ProviderMessageID: "provider-message-123",
	}
}

func marshalEvent(t *testing.T, event interface{}) []byte {
	t.Helper()
	payload, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func newTestRelay(broadcaster eventBroadcaster) *EventRelay {
	return &EventRelay{
		wsHub: broadcaster,
		dedup: newEventDeduper(defaultDedupTTL, defaultDedupCapacity),
	}
}

func TestEmailEventNameIsAlwaysTenantScoped(t *testing.T) {
	if got := EmailEventName("tenant_123", "Info@Netflix.COM", "netflixOtp"); got != "tenant_123:info_netflix_com:netflixOtp" {
		t.Fatalf("EmailEventName() = %q", got)
	}
	if got := EmailEventName("tenant_123", "alerts@example.com", ""); got == "alerts_example_com" {
		t.Fatalf("contextless event used global legacy name %q", got)
	}
}

func TestRelayV1ScopesSameEventIDPerTenant(t *testing.T) {
	broadcaster := &recordingBroadcaster{}
	relay := newTestRelay(broadcaster)

	first := testV1Event()
	second := first
	second.TenantID = "tenant-b"

	if err := relay.relayMessage(emailEventsV1Channel, marshalEvent(t, first)); err != nil {
		t.Fatal(err)
	}
	if err := relay.relayMessage(emailEventsV1Channel, marshalEvent(t, second)); err != nil {
		t.Fatal(err)
	}

	if len(broadcaster.calls) != 2 {
		t.Fatalf("broadcast calls = %d, want 2", len(broadcaster.calls))
	}
	if broadcaster.calls[0].eventName != "tenant-a:info_netflix_com:netflixOtp" {
		t.Fatalf("first event name = %q", broadcaster.calls[0].eventName)
	}
	if broadcaster.calls[1].eventName != "tenant-b:info_netflix_com:netflixOtp" {
		t.Fatalf("second event name = %q", broadcaster.calls[1].eventName)
	}
}

func TestRelayV1PreservesPayload(t *testing.T) {
	broadcaster := &recordingBroadcaster{}
	relay := newTestRelay(broadcaster)
	payload := marshalEvent(t, testV1Event())

	if err := relay.relayMessage(emailEventsV1Channel, payload); err != nil {
		t.Fatal(err)
	}
	if len(broadcaster.calls) != 1 {
		t.Fatalf("broadcast calls = %d, want 1", len(broadcaster.calls))
	}
	raw, ok := broadcaster.calls[0].payload.(json.RawMessage)
	if !ok {
		t.Fatalf("payload type = %T, want json.RawMessage", broadcaster.calls[0].payload)
	}
	if string(raw) != string(payload) {
		t.Fatalf("broadcast payload changed:\n got %s\nwant %s", raw, payload)
	}
}

func TestRelayDoesNotLogExtractedData(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	event := testV1Event()
	event.Data = "sensitive-reset-token-123456"
	if err := newTestRelay(&recordingBroadcaster{}).relayMessage(emailEventsV1Channel, marshalEvent(t, event)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), event.Data) {
		t.Fatalf("relay logged extracted data: %s", output.String())
	}
}

func TestRelayLegacyRequiresTenantAndContext(t *testing.T) {
	tests := []struct {
		name  string
		event map[string]interface{}
	}{
		{
			name: "missing context",
			event: map[string]interface{}{
				"tenant_id": "tenant-a",
				"from":      "mailbox@example.com",
			},
		},
		{
			name: "missing tenant",
			event: map[string]interface{}{
				"from":    "mailbox@example.com",
				"context": "login",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			broadcaster := &recordingBroadcaster{}
			relay := newTestRelay(broadcaster)
			if err := relay.relayMessage(legacyEmailEventsChannel, marshalEvent(t, tt.event)); err == nil {
				t.Fatal("invalid legacy event was accepted")
			}
			if len(broadcaster.calls) != 0 {
				t.Fatalf("broadcast calls = %d, want 0", len(broadcaster.calls))
			}
		})
	}
}

func TestRelayLegacyContextIsTenantScoped(t *testing.T) {
	broadcaster := &recordingBroadcaster{}
	relay := newTestRelay(broadcaster)
	payload := map[string]interface{}{
		"tenant_id": "tenant-a",
		"from":      "mailbox@example.com",
		"context":   "connection-status-changed",
		"subject":   "status_changed",
		"data":      "CONNECTED",
	}

	if err := relay.relayMessage(legacyEmailEventsChannel, marshalEvent(t, payload)); err != nil {
		t.Fatal(err)
	}
	if len(broadcaster.calls) != 1 || broadcaster.calls[0].eventName != "tenant-a:mailbox_example_com:connection-status-changed" {
		t.Fatalf("broadcast calls = %#v", broadcaster.calls)
	}
}

func TestRelayV1Validation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*EmailContextEvent)
	}{
		{"version", func(e *EmailContextEvent) { e.Version = 2 }},
		{"event id", func(e *EmailContextEvent) { e.EventID = " " }},
		{"tenant", func(e *EmailContextEvent) { e.TenantID = "" }},
		{"tenant separator", func(e *EmailContextEvent) { e.TenantID = "tenant:a" }},
		{"mailbox", func(e *EmailContextEvent) { e.MailboxEmail = "not-an-email" }},
		{"context", func(e *EmailContextEvent) { e.Context = "" }},
		{"context characters", func(e *EmailContextEvent) { e.Context = "login:otp" }},
		{"occurred at", func(e *EmailContextEvent) { e.OccurredAt = time.Time{} }},
		{"subject", func(e *EmailContextEvent) { e.Subject = " " }},
		{"extract method", func(e *EmailContextEvent) { e.ExtractMethod = "" }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := testV1Event()
			tt.mutate(&event)
			broadcaster := &recordingBroadcaster{}
			relay := newTestRelay(broadcaster)
			if err := relay.relayMessage(emailEventsV1Channel, marshalEvent(t, event)); err == nil {
				t.Fatal("invalid v1 event was accepted")
			}
			if len(broadcaster.calls) != 0 {
				t.Fatalf("broadcast calls = %d, want 0", len(broadcaster.calls))
			}
		})
	}

	broadcaster := &recordingBroadcaster{}
	if err := newTestRelay(broadcaster).relayMessage(emailEventsV1Channel, marshalEvent(t, testV1Event())); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
}

func TestRelayV1RejectsMalformedOccurredAt(t *testing.T) {
	broadcaster := &recordingBroadcaster{}
	relay := newTestRelay(broadcaster)
	payload := marshalEvent(t, testV1Event())
	var event map[string]interface{}
	if err := json.Unmarshal(payload, &event); err != nil {
		t.Fatal(err)
	}
	event["occurred_at"] = "yesterday"

	if err := relay.relayMessage(emailEventsV1Channel, marshalEvent(t, event)); err == nil {
		t.Fatal("malformed occurred_at was accepted")
	}
	if len(broadcaster.calls) != 0 {
		t.Fatalf("broadcast calls = %d, want 0", len(broadcaster.calls))
	}
}

func TestRelayV1RequiresDataField(t *testing.T) {
	tests := []struct {
		name   string
		value  interface{}
		delete bool
	}{
		{name: "missing", delete: true},
		{name: "null", value: nil},
		{name: "non-string", value: 123456},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			broadcaster := &recordingBroadcaster{}
			relay := newTestRelay(broadcaster)
			var event map[string]interface{}
			if err := json.Unmarshal(marshalEvent(t, testV1Event()), &event); err != nil {
				t.Fatal(err)
			}
			if tt.delete {
				delete(event, "data")
			} else {
				event["data"] = tt.value
			}

			if err := relay.relayMessage(emailEventsV1Channel, marshalEvent(t, event)); err == nil {
				t.Fatal("invalid data field was accepted")
			}
			if len(broadcaster.calls) != 0 {
				t.Fatalf("broadcast calls = %d, want 0", len(broadcaster.calls))
			}
		})
	}
}

func TestRelayDeduplicatesRetriesAndDualPublication(t *testing.T) {
	broadcaster := &recordingBroadcaster{}
	relay := newTestRelay(broadcaster)
	event := testV1Event()
	payload := marshalEvent(t, event)

	if err := relay.relayMessage(emailEventsV1Channel, payload); err != nil {
		t.Fatal(err)
	}
	if err := relay.relayMessage(emailEventsV1Channel, payload); err != nil {
		t.Fatal(err)
	}
	legacy := map[string]interface{}{
		"event_id":  event.EventID,
		"tenant_id": event.TenantID,
		"from":      event.MailboxEmail,
		"context":   event.Context,
	}
	if err := relay.relayMessage(legacyEmailEventsChannel, marshalEvent(t, legacy)); err != nil {
		t.Fatal(err)
	}

	if len(broadcaster.calls) != 1 {
		t.Fatalf("broadcast calls = %d, want 1", len(broadcaster.calls))
	}
}

func TestEventDeduperTTLAndCapacity(t *testing.T) {
	now := time.Date(2026, time.July, 28, 12, 0, 0, 0, time.UTC)
	dedup := newEventDeduper(time.Minute, 2)
	dedup.now = func() time.Time { return now }

	if dedup.seen("tenant-a", "one") || !dedup.seen("tenant-a", "one") {
		t.Fatal("event was not deduplicated within TTL")
	}
	dedup.seen("tenant-a", "two")
	dedup.seen("tenant-a", "three")
	if len(dedup.entries) != 2 {
		t.Fatalf("dedup entries = %d, want bounded capacity 2", len(dedup.entries))
	}
	if dedup.seen("tenant-a", "one") {
		t.Fatal("oldest event was not evicted at capacity")
	}

	now = now.Add(2 * time.Minute)
	if dedup.seen("tenant-a", "one") {
		t.Fatal("expired event was still treated as duplicate")
	}
}

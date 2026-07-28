package redisrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	emailEventsV1Channel     = "email_events:v1"
	legacyEmailEventsChannel = "email_events:broadcast"
	emailContextEventVersion = 1
	defaultDedupTTL          = 15 * time.Minute
	defaultDedupCapacity     = 10_000
)

var (
	emailEventPartPattern = regexp.MustCompile(`^[a-z0-9_+\-]+$`)
	eventContextPattern   = regexp.MustCompile(`^[A-Za-z0-9_\-]+$`)
)

type EmailContextEvent struct {
	Version           int       `json:"version"`
	EventID           string    `json:"event_id"`
	TenantID          string    `json:"tenant_id"`
	MailboxEmail      string    `json:"mailbox_email"`
	Context           string    `json:"context"`
	OccurredAt        time.Time `json:"occurred_at"`
	Subject           string    `json:"subject"`
	ExtractMethod     string    `json:"extract_method"`
	Data              string    `json:"data"`
	Provider          string    `json:"provider,omitempty"`
	ProviderMessageID string    `json:"provider_message_id,omitempty"`
}

type legacyEmailEvent struct {
	EventID       string `json:"event_id"`
	TenantID      string `json:"tenant_id"`
	From          string `json:"from"`
	Context       string `json:"context"`
	MailboxEmail  string `json:"mailbox_email"`
	Version       int    `json:"version"`
	Subject       string `json:"subject"`
	ExtractMethod string `json:"extract_method"`
}

type eventBroadcaster interface {
	BroadcastEvent(eventName string, payload interface{})
}

// EmailEventName returns the canonical tenant-scoped WebSocket event name.
func EmailEventName(tenantID, emailAddress, eventContext string) string {
	replacer := strings.NewReplacer(".", "_", "@", "_")
	sanitizedEmail := replacer.Replace(strings.ToLower(strings.TrimSpace(emailAddress)))
	return strings.Join([]string{strings.TrimSpace(tenantID), sanitizedEmail, strings.TrimSpace(eventContext)}, ":")
}

type EventRelay struct {
	redisClient *redis.Client
	wsHub       eventBroadcaster
	dedup       *eventDeduper
}

func NewEventRelay(redisClient *redis.Client, wsHub eventBroadcaster) *EventRelay {
	return &EventRelay{
		redisClient: redisClient,
		wsHub:       wsHub,
		dedup:       newEventDeduper(defaultDedupTTL, defaultDedupCapacity),
	}
}

// Start spawns a background goroutine subscribing to Redis Pub/Sub events.
func (er *EventRelay) Start(ctx context.Context) {
	pubsub := er.redisClient.Subscribe(ctx, emailEventsV1Channel, legacyEmailEventsChannel)

	go func() {
		defer pubsub.Close()
		slog.Info("Redis WebSocket Event Relay started", "channels", []string{emailEventsV1Channel, legacyEmailEventsChannel})

		ch := pubsub.Channel()
		for {
			select {
			case <-ctx.Done():
				slog.Info("Redis WebSocket Event Relay shutting down...")
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}

				if err := er.relayMessage(msg.Channel, []byte(msg.Payload)); err != nil {
					slog.Warn("Rejected Redis email event", "channel", msg.Channel, "err", err)
				}
			}
		}
	}()
}

func (er *EventRelay) relayMessage(channel string, payload []byte) error {
	switch channel {
	case emailEventsV1Channel:
		return er.relayV1(payload)
	case legacyEmailEventsChannel:
		return er.relayLegacy(payload)
	default:
		return fmt.Errorf("unsupported email event channel %q", channel)
	}
}

func (er *EventRelay) relayV1(payload []byte) error {
	var event EmailContextEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return fmt.Errorf("decode v1 email event: %w", err)
	}
	if err := validateV1Envelope(payload); err != nil {
		return err
	}
	if err := validateV1Event(event); err != nil {
		return err
	}
	if er.dedup.seen(event.TenantID, event.EventID) {
		return nil
	}

	eventName := EmailEventName(event.TenantID, event.MailboxEmail, event.Context)
	er.wsHub.BroadcastEvent(eventName, json.RawMessage(payload))
	slog.Debug("Relayed email event to WebSockets", "eventName", eventName, "tenantID", event.TenantID, "eventID", event.EventID)
	return nil
}

func validateV1Envelope(payload []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return fmt.Errorf("decode v1 email event fields: %w", err)
	}
	for _, field := range []string{
		"version", "event_id", "tenant_id", "mailbox_email", "context",
		"occurred_at", "subject", "extract_method", "data",
	} {
		value, ok := fields[field]
		if !ok || strings.TrimSpace(string(value)) == "null" {
			return fmt.Errorf("email context event %s is required", field)
		}
	}
	var data string
	if err := json.Unmarshal(fields["data"], &data); err != nil {
		return errors.New("email context event data must be a string")
	}
	return nil
}

func (er *EventRelay) relayLegacy(payload []byte) error {
	var event legacyEmailEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return fmt.Errorf("decode legacy email event: %w", err)
	}

	// A v1 envelope temporarily dual-published to the old channel follows the
	// v1 validation and dedup path, while preserving the original JSON payload.
	if event.Version != 0 || event.MailboxEmail != "" {
		return er.relayV1(payload)
	}
	if err := validateLegacyEvent(event); err != nil {
		return err
	}
	if event.EventID != "" && er.dedup.seen(event.TenantID, event.EventID) {
		return nil
	}

	eventName := EmailEventName(event.TenantID, event.From, event.Context)
	er.wsHub.BroadcastEvent(eventName, json.RawMessage(payload))
	slog.Debug("Relayed legacy email event to WebSockets", "eventName", eventName, "tenantID", event.TenantID)
	return nil
}

func validateV1Event(event EmailContextEvent) error {
	if event.Version != emailContextEventVersion {
		return fmt.Errorf("email context event version must be %d", emailContextEventVersion)
	}
	if strings.TrimSpace(event.EventID) == "" {
		return errors.New("email context event event_id is required")
	}
	if err := validateTenantID(event.TenantID); err != nil {
		return err
	}
	if err := validateMailboxEmail(event.MailboxEmail); err != nil {
		return err
	}
	if !eventContextPattern.MatchString(strings.TrimSpace(event.Context)) {
		return errors.New("email context event context is invalid")
	}
	if event.OccurredAt.IsZero() {
		return errors.New("email context event occurred_at is required")
	}
	if strings.TrimSpace(event.Subject) == "" {
		return errors.New("email context event subject is required")
	}
	if strings.TrimSpace(event.ExtractMethod) == "" {
		return errors.New("email context event extract_method is required")
	}
	return nil
}

func validateLegacyEvent(event legacyEmailEvent) error {
	if err := validateTenantID(event.TenantID); err != nil {
		return fmt.Errorf("legacy event: %w", err)
	}
	if strings.TrimSpace(event.From) == "" {
		return errors.New("legacy event from is required")
	}
	if !eventContextPattern.MatchString(strings.TrimSpace(event.Context)) {
		return errors.New("legacy event context is required and must be valid")
	}
	sanitized := strings.NewReplacer(".", "_", "@", "_").Replace(strings.ToLower(strings.TrimSpace(event.From)))
	if !emailEventPartPattern.MatchString(sanitized) {
		return errors.New("legacy event from contains unsupported characters")
	}
	return nil
}

func validateTenantID(tenantID string) error {
	if tenantID == "" || tenantID != strings.TrimSpace(tenantID) || strings.ContainsAny(tenantID, ": \t\r\n") {
		return errors.New("email context event tenant_id is invalid")
	}
	return nil
}

func validateMailboxEmail(email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if len(email) > 320 || strings.Count(email, "@") != 1 || strings.ContainsAny(email, ": \t\r\n") {
		return errors.New("email context event mailbox_email is invalid")
	}
	parts := strings.Split(email, "@")
	if parts[0] == "" || parts[1] == "" {
		return errors.New("email context event mailbox_email is invalid")
	}
	sanitized := strings.NewReplacer(".", "_", "@", "_").Replace(email)
	if !emailEventPartPattern.MatchString(sanitized) {
		return errors.New("email context event mailbox_email contains unsupported characters")
	}
	return nil
}

type dedupEntry struct {
	key       string
	expiresAt time.Time
}

type eventDeduper struct {
	mu       sync.Mutex
	ttl      time.Duration
	capacity int
	now      func() time.Time
	entries  map[string]time.Time
	order    []dedupEntry
}

func newEventDeduper(ttl time.Duration, capacity int) *eventDeduper {
	return &eventDeduper{
		ttl:      ttl,
		capacity: capacity,
		now:      time.Now,
		entries:  make(map[string]time.Time, capacity),
	}
}

func (d *eventDeduper) seen(tenantID, eventID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now()
	d.pruneExpired(now)
	key := tenantID + "\x00" + eventID
	if expiresAt, ok := d.entries[key]; ok && now.Before(expiresAt) {
		return true
	}

	expiresAt := now.Add(d.ttl)
	d.entries[key] = expiresAt
	d.order = append(d.order, dedupEntry{key: key, expiresAt: expiresAt})
	for len(d.entries) > d.capacity {
		d.removeOldest()
	}
	return false
}

func (d *eventDeduper) pruneExpired(now time.Time) {
	for len(d.order) > 0 && !now.Before(d.order[0].expiresAt) {
		d.removeOldest()
	}
}

func (d *eventDeduper) removeOldest() {
	oldest := d.order[0]
	d.order = d.order[1:]
	if expiresAt, ok := d.entries[oldest.key]; ok && expiresAt.Equal(oldest.expiresAt) {
		delete(d.entries, oldest.key)
	}
}

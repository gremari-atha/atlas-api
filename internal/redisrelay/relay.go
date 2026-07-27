package redisrelay

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"atlas-api/internal/websocket"
	"github.com/redis/go-redis/v9"
)

type EmailEvent struct {
	TenantID      string `json:"tenant_id"`
	From          string `json:"from"`
	Date          string `json:"date"`
	Subject       string `json:"subject"`
	Context       string `json:"context"`
	ExtractMethod string `json:"extract_method"`
	Data          string `json:"data"`
}

// EmailEventName returns the tenant-scoped WebSocket event name for an email event.
func EmailEventName(tenantID, emailAddress, eventContext string) string {
	replacer := strings.NewReplacer(".", "_", "@", "_")
	sanitizedEmail := replacer.Replace(strings.ToLower(strings.TrimSpace(emailAddress)))

	eventContext = strings.TrimSpace(eventContext)
	if eventContext == "" {
		return sanitizedEmail
	}

	return strings.Join([]string{strings.TrimSpace(tenantID), sanitizedEmail, eventContext}, ":")
}

type EventRelay struct {
	redisClient *redis.Client
	wsHub       *websocket.Hub
}

func NewEventRelay(redisClient *redis.Client, wsHub *websocket.Hub) *EventRelay {
	return &EventRelay{
		redisClient: redisClient,
		wsHub:       wsHub,
	}
}

// Start spawns a background goroutine subscribing to Redis Pub/Sub events
func (er *EventRelay) Start(ctx context.Context) {
	pubsub := er.redisClient.Subscribe(ctx, "email_events:broadcast")

	go func() {
		defer pubsub.Close()
		slog.Info("Redis WebSocket Event Relay started, listening to channel: email_events:broadcast")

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

				var event EmailEvent
				if err := json.Unmarshal([]byte(msg.Payload), &event); err != nil {
					slog.Error("Failed to unmarshal Redis broadcast event", "err", err)
					continue
				}

				eventName := EmailEventName(event.TenantID, event.From, event.Context)

				slog.Debug("Relaying email event to WebSockets", "eventName", eventName, "tenantID", event.TenantID)

				// Broadcast via Monolith WebSocket Hub
				er.wsHub.BroadcastEvent(eventName, map[string]interface{}{
					"from":           event.From,
					"date":           event.Date,
					"subject":        event.Subject,
					"context":        event.Context,
					"extract_method": event.ExtractMethod,
					"data":           event.Data,
				})
			}
		}
	}()
}

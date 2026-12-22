package websocket

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var validAttentionKinds = map[string]struct{}{
	"otp":         {},
	"submit":      {},
	"notice":      {},
	"live_assist": {},
}

func validAttentionID(id string) bool {
	return uuidPattern.MatchString(id)
}

// attentionRow mirrors master.attention_requests for WS broadcasts.
type attentionRow struct {
	ID               string          `json:"id"`
	TenantID         string          `json:"tenant_id"`
	BotName          string          `json:"bot_name"`
	ModuleInstanceID *string         `json:"module_instance_id"`
	Kind             string          `json:"kind"`
	Status           string          `json:"status"`
	Title            *string         `json:"title"`
	Prompt           *string         `json:"prompt"`
	Payload          json.RawMessage `json:"payload"`
	Sensitive        bool            `json:"sensitive"`
	Attempt          int             `json:"attempt"`
	LastError        *string         `json:"last_error"`
	ExpiresAt        *time.Time      `json:"expires_at"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
	ResolvedAt       *time.Time      `json:"resolved_at"`
	ResolvedBy       *string         `json:"resolved_by"`
	ResolvedNote     *string         `json:"resolved_note"`
}

const attentionColumns = `id, tenant_id, bot_name, module_instance_id, kind, status, title, prompt, payload, sensitive, attempt, last_error, expires_at, created_at, updated_at, resolved_at, resolved_by, resolved_note`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAttention(scanner rowScanner) (attentionRow, error) {
	var row attentionRow
	var payload []byte
	err := scanner.Scan(
		&row.ID, &row.TenantID, &row.BotName, &row.ModuleInstanceID, &row.Kind,
		&row.Status, &row.Title, &row.Prompt, &payload, &row.Sensitive,
		&row.Attempt, &row.LastError, &row.ExpiresAt, &row.CreatedAt,
		&row.UpdatedAt, &row.ResolvedAt, &row.ResolvedBy, &row.ResolvedNote,
	)
	if len(payload) > 0 {
		row.Payload = json.RawMessage(payload)
	} else {
		row.Payload = json.RawMessage(`{}`)
	}
	return row, err
}

// BroadcastAttention pushes an attention event to all dashboard subscribers of a tenant.
func (h *Hub) BroadcastAttention(tenantID string, payload any) {
	h.BroadcastEvent("bot:attention:"+tenantID, payload)
}

// IsBotConnected reports whether the tenant's named bot currently has a live WS connection.
func (h *Hub) IsBotConnected(tenantID, botName string) bool {
	h.mutex.RLock()
	defer h.mutex.RUnlock()
	for _, c := range h.clients {
		if c.TenantID == tenantID && c.ConnectionType == connectionTypeBot && c.Name == botName {
			return true
		}
	}
	return false
}

type botAttentionPayload struct {
	ID               string          `json:"id"`
	ModuleInstanceID *string         `json:"moduleInstanceId"`
	Kind             string          `json:"kind"`
	Title            *string         `json:"title"`
	Prompt           *string         `json:"prompt"`
	Payload          json.RawMessage `json:"payload"`
	Sensitive        bool            `json:"sensitive"`
	Attempt          int             `json:"attempt"`
	LastError        *string         `json:"lastError"`
	ExpiresAt        *time.Time      `json:"expiresAt"`
}

func (h *Hub) handleBotAttentionCreate(client *Client, raw json.RawMessage) {
	var data botAttentionPayload
	if err := json.Unmarshal(raw, &data); err != nil {
		h.sendProtocolError(client, "bot:attention-create", "invalid attention payload")
		return
	}
	if _, ok := validAttentionKinds[data.Kind]; !ok {
		h.sendProtocolError(client, "bot:attention-create", "invalid attention kind")
		return
	}
	if data.ID == "" {
		data.ID = newUUID()
	}
	if !validAttentionID(data.ID) {
		h.sendProtocolError(client, "bot:attention-create", "valid attention id is required")
		return
	}
	if len(data.Payload) == 0 || !json.Valid(data.Payload) {
		data.Payload = json.RawMessage(`{}`)
	}

	if h.dbPool == nil {
		now := time.Now().UTC()
		h.BroadcastAttention(client.TenantID, map[string]any{
			"action": "create",
			"request": map[string]any{
				"id": data.ID, "tenant_id": client.TenantID, "bot_name": client.Name,
				"module_instance_id": data.ModuleInstanceID, "kind": data.Kind,
				"status": "pending", "title": data.Title, "prompt": data.Prompt,
				"payload": data.Payload, "sensitive": data.Sensitive, "attempt": data.Attempt,
				"last_error": data.LastError, "expires_at": data.ExpiresAt,
				"created_at": now, "updated_at": now,
			},
		})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()

	var existingID string
	err := h.dbPool.QueryRow(ctx, `
		SELECT id::text FROM master.attention_requests
		WHERE tenant_id = $1 AND bot_name = $2
		  AND status IN ('pending', 'processing')
		  AND (id = $3::uuid OR (kind = $4 AND kind IN ('submit', 'notice') AND COALESCE(module_instance_id, '') = COALESCE($5, '')
		       AND COALESCE(payload->>'action', '') = COALESCE($6, '')))
		ORDER BY created_at DESC LIMIT 1`,
		client.TenantID, client.Name, data.ID, data.Kind, data.ModuleInstanceID,
		jsonStringField(data.Payload, "action"),
	).Scan(&existingID)
	if err == nil && existingID != "" {
		h.updateExistingAttention(ctx, client, existingID, data, true)
		return
	}

	_, err = h.dbPool.Exec(ctx, `
		INSERT INTO master.attention_requests
			(id, tenant_id, bot_name, module_instance_id, kind, title, prompt, payload, sensitive, attempt, last_error, expires_at)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12)`,
		data.ID, client.TenantID, client.Name, data.ModuleInstanceID, data.Kind,
		data.Title, data.Prompt, string(data.Payload), data.Sensitive, data.Attempt,
		data.LastError, data.ExpiresAt,
	)
	if err != nil {
		h.sendProtocolError(client, "bot:attention-create", "failed to persist attention request")
		return
	}
	h.broadcastAttentionRow(ctx, client.TenantID, data.ID, "create")
}

func jsonStringField(raw json.RawMessage, field string) string {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	value, _ := obj[field].(string)
	return value
}

func (h *Hub) updateExistingAttention(ctx context.Context, client *Client, id string, data botAttentionPayload, broadcastCreate bool) {
	_, err := h.dbPool.Exec(ctx, `
		UPDATE master.attention_requests
		SET module_instance_id = $1, title = $2, prompt = $3, payload = $4::jsonb,
		    sensitive = $5, attempt = $6, last_error = $7, expires_at = $8,
		    updated_at = now()
		WHERE id = $1::uuid AND tenant_id = $9 AND bot_name = $10 AND status IN ('pending', 'processing')`,
		id, data.Title, data.Prompt, string(data.Payload), data.Sensitive, data.Attempt,
		data.LastError, data.ExpiresAt, client.TenantID, client.Name,
	)
	if err != nil {
		h.sendProtocolError(client, "bot:attention-create", "failed to update attention request")
		return
	}
	action := "update"
	if broadcastCreate {
		action = "create"
	}
	h.broadcastAttentionRow(ctx, client.TenantID, id, action)
}

type botAttentionUpdatePayload struct {
	ID           string          `json:"id"`
	Status       *string         `json:"status"`
	Title        *string         `json:"title"`
	Prompt       *string         `json:"prompt"`
	Payload      json.RawMessage `json:"payload"`
	Attempt      *int            `json:"attempt"`
	LastError    *string         `json:"lastError"`
	ClearError   bool            `json:"clearError"`
	ExpiresAt    *time.Time      `json:"expiresAt"`
	ResolvedAt   *time.Time      `json:"resolvedAt"`
	ResolvedBy   *string         `json:"resolvedBy"`
	ResolvedNote *string         `json:"resolvedNote"`
}

func (h *Hub) handleBotAttentionUpdate(client *Client, raw json.RawMessage) {
	var data botAttentionUpdatePayload
	if err := json.Unmarshal(raw, &data); err != nil || !validAttentionID(data.ID) {
		h.sendProtocolError(client, "bot:attention-update", "invalid attention update")
		return
	}
	if data.Payload != nil && !json.Valid(data.Payload) {
		h.sendProtocolError(client, "bot:attention-update", "invalid attention payload")
		return
	}
	if h.dbPool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()

	var status *string
	if data.Status != nil {
		switch *data.Status {
		case "pending", "processing", "resolved", "expired", "cancelled":
			status = data.Status
		default:
			h.sendProtocolError(client, "bot:attention-update", "invalid attention status")
			return
		}
	}

	_, err := h.dbPool.Exec(ctx, `
		UPDATE master.attention_requests
		SET status = COALESCE($3, status),
		    title = COALESCE($4, title),
		    prompt = COALESCE($5, prompt),
		    payload = COALESCE($6::jsonb, payload),
		    attempt = COALESCE($7, attempt),
		    last_error = CASE WHEN $8 THEN NULL ELSE COALESCE($9, last_error) END,
		    expires_at = CASE WHEN $10 THEN NULL ELSE COALESCE($11, expires_at) END,
		    resolved_at = COALESCE($12, CASE WHEN $3 IN ('resolved', 'expired', 'cancelled') THEN now() ELSE resolved_at END),
		    resolved_by = COALESCE($13, resolved_by),
		    resolved_note = COALESCE($14, resolved_note),
		    updated_at = now()
		WHERE id = $1::uuid AND tenant_id = $2 AND bot_name = $15`,
		data.ID, client.TenantID, status, data.Title, data.Prompt, nullableJSON(data.Payload),
		data.Attempt, data.ClearError, data.LastError, data.ExpiresAt == nil, data.ExpiresAt,
		data.ResolvedAt, data.ResolvedBy, data.ResolvedNote, client.Name,
	)
	if err != nil {
		h.sendProtocolError(client, "bot:attention-update", "failed to update attention request")
		return
	}
	h.broadcastAttentionRow(ctx, client.TenantID, data.ID, "update")
	if data.Status != nil {
		h.notifyLiveAssistAttentionStatus(data.ID, *data.Status)
	}
}

func nullableJSON(raw json.RawMessage) *string {
	if len(raw) == 0 {
		return nil
	}
	text := string(raw)
	return &text
}

type botAttentionReconcilePayload struct {
	RequestIDs []string `json:"requestIds"`
}

func (h *Hub) handleBotAttentionReconcile(client *Client, raw json.RawMessage) {
	var data botAttentionReconcilePayload
	if err := json.Unmarshal(raw, &data); err != nil {
		h.sendProtocolError(client, "bot:attention-reconcile", "invalid reconcile payload")
		return
	}
	if h.dbPool == nil {
		return
	}
	activeIDs := make([]string, 0, len(data.RequestIDs))
	for _, id := range data.RequestIDs {
		if validAttentionID(id) {
			activeIDs = append(activeIDs, id)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()

	rows, err := h.dbPool.Query(ctx, `
		UPDATE master.attention_requests
		SET status = 'expired', updated_at = now(), resolved_at = now(),
		    resolved_by = 'system', resolved_note = 'bot no longer waiting (reconcile)'
		WHERE tenant_id = $1 AND bot_name = $2
		  AND status IN ('pending', 'processing')
		  AND kind IN ('otp', 'notice', 'live_assist')
		  AND NOT (id::text = ANY($3::text[]))
		RETURNING `+attentionColumns,
		client.TenantID, client.Name, activeIDs,
	)
	if err != nil {
		h.sendProtocolError(client, "bot:attention-reconcile", "failed to reconcile attention requests")
		return
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scanAttention(rows)
		if err != nil {
			continue
		}
		h.BroadcastAttention(client.TenantID, map[string]any{
			"action":  "update",
			"request": row,
		})
		h.notifyLiveAssistAttentionStatus(row.ID, "expired")
	}
	// Reconcile also re-joins any viewer sessions whose live assist request is
	// still active after a temporary bot WS reconnect.
	h.activateLiveAssistSessionsForBot(client, activeIDs)
}

func (h *Hub) activateLiveAssistSessionsForBot(client *Client, activeIDs []string) {
	for _, requestID := range activeIDs {
		h.mutex.Lock()
		session := h.liveAssist[requestID]
		matched := session != nil && session.TenantID == client.TenantID && session.BotName == client.Name
		if matched {
			session.BotDisconnected = false
		}
		h.mutex.Unlock()
		if !matched {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
		h.updateAttentionStatusForLiveAssist(ctx, client.TenantID, requestID, "processing")
		cancel()
		if err := h.ForwardToBot(client.TenantID, client.Name, mustJSON(map[string]any{
			"event": "live-assist:join",
			"data":  map[string]any{"requestId": requestID, "botName": client.Name},
		})); err == nil {
			h.mutex.RLock()
			current := h.liveAssist[requestID]
			var viewer *Client
			if current != nil {
				viewer = h.clients[current.ViewerClientID]
			}
			h.mutex.RUnlock()
			if viewer != nil {
				h.sendFrame(viewer, "live-assist:state", map[string]any{
					"requestId": requestID,
					"status":    "processing",
				})
			}
		}
	}
}

func (h *Hub) broadcastAttentionRow(ctx context.Context, tenantID, id, action string) {
	row, err := scanAttention(h.dbPool.QueryRow(ctx,
		`SELECT `+attentionColumns+` FROM master.attention_requests
		 WHERE id = $1::uuid AND tenant_id = $2 ORDER BY created_at DESC LIMIT 1`,
		id, tenantID,
	))
	if err != nil {
		return
	}
	h.BroadcastAttention(tenantID, map[string]any{
		"action":  action,
		"request": row,
	})
}

// ExpireAttention lazily expires due requests for a tenant (optionally a single bot).
func (h *Hub) ExpireAttention(ctx context.Context, tenantID, botName string) error {
	return h.expireAttentionRows(ctx, tenantID, botName)
}

// releaseLiveAssistViewerByClient is completed by the Live Assist hub support.
func (h *Hub) releaseLiveAssistViewerByClient(client *Client) {
	h.releaseLiveAssistForClient(client)
}

// expireAttentionRows lazily expires due requests for a tenant.
func (h *Hub) expireAttentionRows(ctx context.Context, tenantID, botName string) error {
	if h.dbPool == nil {
		return nil
	}
	query := `UPDATE master.attention_requests
		SET status = 'expired', updated_at = now(), resolved_at = now(),
		    resolved_by = 'system', resolved_note = 'expired'
		WHERE tenant_id = $1 AND status IN ('pending', 'processing')
		  AND expires_at IS NOT NULL AND expires_at <= now() AND kind <> 'submit'`
	args := []any{tenantID}
	if botName != "" {
		query += ` AND bot_name = $2`
		args = append(args, botName)
	}
	_, err := h.dbPool.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("expire attention requests: %w", err)
	}
	return nil
}

func normalizeAttentionStatuses(raw string) []string {
	var statuses []string
	for _, part := range strings.Split(raw, ",") {
		value := strings.TrimSpace(part)
		switch value {
		case "pending", "processing", "resolved", "expired", "cancelled":
			statuses = append(statuses, value)
		}
	}
	return statuses
}

package websocket

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"
)

type liveAssistSession struct {
	RequestID       string
	TenantID        string
	BotName         string
	ViewerClientID  string
	BotDisconnected bool
}

type liveAssistRequestInfo struct {
	BotName   string
	Kind      string
	Status    string
	ExpiresAt *time.Time
	ModuleID  *string
}

func (h *Hub) getLiveAssistRequest(ctx context.Context, tenantID, requestID string) (liveAssistRequestInfo, bool) {
	if h.dbPool == nil {
		return liveAssistRequestInfo{}, false
	}
	var info liveAssistRequestInfo
	err := h.dbPool.QueryRow(ctx, `
		SELECT bot_name, kind, status, expires_at, module_instance_id
		FROM master.attention_requests
		WHERE tenant_id = $1 AND id = $2::uuid
		ORDER BY created_at DESC LIMIT 1`,
		tenantID, requestID,
	).Scan(&info.BotName, &info.Kind, &info.Status, &info.ExpiresAt, &info.ModuleID)
	return info, err == nil
}

func (h *Hub) updateAttentionStatusForLiveAssist(ctx context.Context, tenantID, requestID, status string) {
	if h.dbPool == nil {
		return
	}
	query := `UPDATE master.attention_requests
		SET status = $3, updated_at = now()
		WHERE tenant_id = $1 AND id = $2::uuid AND status IN ('pending', 'processing')`
	args := []any{tenantID, requestID, status}
	if status == "expired" {
		query = `UPDATE master.attention_requests
			SET status = 'expired', updated_at = now(), resolved_at = now(),
			    resolved_by = 'system', resolved_note = 'live assist expired'
			WHERE tenant_id = $1 AND id = $2::uuid AND status IN ('pending', 'processing')`
		args = []any{tenantID, requestID}
	}
	if _, err := h.dbPool.Exec(ctx, query, args...); err != nil {
		slog.Warn("failed to update live assist attention status", "request_id", requestID, "err", err)
		return
	}
	h.broadcastAttentionRow(ctx, tenantID, requestID, "update")
}

func (h *Hub) handleClientLiveAssistJoin(client *Client, raw json.RawMessage) {
	if client.ConnectionType != connectionTypeClient {
		h.sendProtocolError(client, "live-assist:join", "only dashboard clients can join live assist")
		return
	}
	var data struct {
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || !validAttentionID(data.RequestID) {
		h.sendFrame(client, "live-assist:error", map[string]any{"code": "invalid", "message": "valid requestId is required"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()
	info, ok := h.getLiveAssistRequest(ctx, client.TenantID, data.RequestID)
	if !ok {
		h.sendFrame(client, "live-assist:error", map[string]any{
			"requestId": data.RequestID, "code": "not_found", "message": "Live assist request tidak ditemukan",
		})
		return
	}
	if info.Kind != "live_assist" {
		h.sendFrame(client, "live-assist:error", map[string]any{
			"requestId": data.RequestID, "code": "invalid_kind", "message": "Request bukan live_assist",
		})
		return
	}
	if info.Status == "resolved" || info.Status == "expired" || info.Status == "cancelled" {
		h.sendFrame(client, "live-assist:error", map[string]any{
			"requestId": data.RequestID, "code": "final", "message": "Request sudah selesai",
			"status": info.Status,
		})
		return
	}
	if info.ExpiresAt != nil && !info.ExpiresAt.After(time.Now()) {
		h.updateAttentionStatusForLiveAssist(ctx, client.TenantID, data.RequestID, "expired")
		h.sendFrame(client, "live-assist:error", map[string]any{
			"requestId": data.RequestID, "code": "expired", "message": "Live assist sudah kedaluwarsa",
			"status": "expired",
		})
		return
	}

	botConnected := h.IsBotConnected(client.TenantID, info.BotName)
	h.mutex.Lock()
	existing := h.liveAssist[data.RequestID]
	if existing != nil && existing.ViewerClientID != "" && existing.ViewerClientID != client.ID {
		h.mutex.Unlock()
		h.sendFrame(client, "live-assist:error", map[string]any{
			"requestId": data.RequestID,
			"code":      "viewer_exists",
			"message":   "Viewer lain sudah terhubung untuk request ini",
		})
		return
	}
	h.liveAssist[data.RequestID] = &liveAssistSession{
		RequestID:       data.RequestID,
		TenantID:        client.TenantID,
		BotName:         info.BotName,
		ViewerClientID:  client.ID,
		BotDisconnected: !botConnected,
	}
	h.mutex.Unlock()

	if botConnected {
		h.updateAttentionStatusForLiveAssist(ctx, client.TenantID, data.RequestID, "processing")
		if err := h.ForwardToBot(client.TenantID, info.BotName, mustJSON(map[string]any{
			"event": "live-assist:join",
			"data":  map[string]any{"requestId": data.RequestID, "botName": info.BotName},
		})); err != nil {
			h.markLiveAssistBotDisconnected(data.RequestID)
			return
		}
		h.sendFrame(client, "live-assist:state", map[string]any{
			"requestId": data.RequestID,
			"status":    "processing",
		})
	} else {
		h.sendFrame(client, "live-assist:state", map[string]any{
			"requestId": data.RequestID,
			"status":    "bot_disconnected",
		})
	}
}

func (h *Hub) handleClientLiveAssistLeave(client *Client, raw json.RawMessage) {
	if client.ConnectionType != connectionTypeClient {
		return
	}
	var data struct {
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || !validAttentionID(data.RequestID) {
		return
	}
	h.releaseLiveAssistSessionByViewer(data.RequestID, client.ID)
}

func (h *Hub) releaseLiveAssistSessionByViewer(requestID, viewerID string) {
	h.mutex.Lock()
	session := h.liveAssist[requestID]
	if session == nil || session.ViewerClientID != viewerID {
		h.mutex.Unlock()
		return
	}
	delete(h.liveAssist, requestID)
	tenantID := session.TenantID
	botName := session.BotName
	h.mutex.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()
	if h.dbPool != nil {
		_, _ = h.dbPool.Exec(ctx, `
			UPDATE master.attention_requests
			SET status = 'pending', updated_at = now()
			WHERE tenant_id = $1 AND id = $2::uuid AND status = 'processing'`,
			tenantID, requestID,
		)
		h.broadcastAttentionRow(ctx, tenantID, requestID, "update")
	}
	_ = h.ForwardToBot(tenantID, botName, mustJSON(map[string]any{
		"event": "live-assist:leave",
		"data":  map[string]any{"requestId": requestID},
	}))
}

func (h *Hub) handleClientLiveAssistControl(client *Client, event string, raw json.RawMessage) {
	if client.ConnectionType != connectionTypeClient {
		h.sendProtocolError(client, event, "only dashboard clients can send live assist controls")
		return
	}
	var data struct {
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || !validAttentionID(data.RequestID) {
		h.sendFrame(client, "live-assist:error", map[string]any{"code": "invalid", "message": "valid requestId is required"})
		return
	}
	h.mutex.RLock()
	session := h.liveAssist[data.RequestID]
	validViewer := session != nil && session.ViewerClientID == client.ID
	botName := ""
	tenantID := ""
	botDisconnected := false
	if validViewer {
		botName = session.BotName
		tenantID = session.TenantID
		botDisconnected = session.BotDisconnected
	}
	h.mutex.RUnlock()
	if !validViewer {
		h.sendFrame(client, "live-assist:error", map[string]any{
			"requestId": data.RequestID, "code": "not_viewer", "message": "Sesi viewer tidak aktif",
		})
		return
	}
	if botDisconnected || !h.IsBotConnected(tenantID, botName) {
		// Never queue input while bot is disconnected.
		h.sendFrame(client, "live-assist:state", map[string]any{
			"requestId": data.RequestID, "status": "bot_disconnected",
		})
		return
	}
	if event == "live-assist:finish" || event == "live-assist:cancel" {
		// Forward and let the bot resolve/cancel the request authoritatively.
		_ = h.ForwardToBot(tenantID, botName, mustJSON(map[string]any{
			"event": event,
			"data":  map[string]any{"requestId": data.RequestID},
		}))
		return
	}
	// Input relay: forward payload as-is only for the active viewer.
	_ = h.ForwardToBot(tenantID, botName, mustJSON(map[string]any{
		"event": "live-assist:input",
		"data":  json.RawMessage(raw),
	}))
}

func (h *Hub) handleBotLiveAssistFrame(client *Client, raw json.RawMessage) {
	if client.ConnectionType != connectionTypeBot {
		h.sendProtocolError(client, "live-assist:frame", "only bots can send live assist frames")
		return
	}
	var data struct {
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || !validAttentionID(data.RequestID) {
		return
	}
	h.mutex.RLock()
	session := h.liveAssist[data.RequestID]
	var viewer *Client
	if session != nil && session.TenantID == client.TenantID && session.BotName == client.Name {
		viewer = h.clients[session.ViewerClientID]
	}
	h.mutex.RUnlock()
	if viewer != nil {
		h.sendFrame(viewer, "live-assist:frame", json.RawMessage(raw))
	}
}

func (h *Hub) handleBotLiveAssistState(client *Client, raw json.RawMessage) {
	if client.ConnectionType != connectionTypeBot {
		h.sendProtocolError(client, "live-assist:state", "only bots can send live assist state")
		return
	}
	var data struct {
		RequestID string `json:"requestId"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || !validAttentionID(data.RequestID) {
		return
	}
	h.mutex.Lock()
	session := h.liveAssist[data.RequestID]
	var viewer *Client
	remove := false
	if session != nil && session.TenantID == client.TenantID && session.BotName == client.Name {
		viewer = h.clients[session.ViewerClientID]
		if data.Status == "resolved" || data.Status == "cancelled" || data.Status == "expired" {
			remove = true
			delete(h.liveAssist, data.RequestID)
		}
	}
	h.mutex.Unlock()
	if viewer != nil {
		h.sendFrame(viewer, "live-assist:state", json.RawMessage(raw))
	}
	_ = remove
}

func (h *Hub) resumeLiveAssistSessionsForBot(client *Client) {
	if client.ConnectionType != connectionTypeBot {
		return
	}
	var requestIDs []string
	h.mutex.Lock()
	for id, session := range h.liveAssist {
		if session.TenantID == client.TenantID && session.BotName == client.Name && session.BotDisconnected {
			session.BotDisconnected = false
			requestIDs = append(requestIDs, id)
		}
	}
	h.mutex.Unlock()
	for _, requestID := range requestIDs {
		ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
		h.updateAttentionStatusForLiveAssist(ctx, client.TenantID, requestID, "processing")
		cancel()
		if err := h.ForwardToBot(client.TenantID, client.Name, mustJSON(map[string]any{
			"event": "live-assist:join",
			"data":  map[string]any{"requestId": requestID, "botName": client.Name},
		})); err == nil {
			h.mutex.RLock()
			session := h.liveAssist[requestID]
			var viewer *Client
			if session != nil {
				viewer = h.clients[session.ViewerClientID]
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

func (h *Hub) markLiveAssistBotDisconnected(requestID string) {
	h.mutex.Lock()
	session := h.liveAssist[requestID]
	if session == nil {
		h.mutex.Unlock()
		return
	}
	session.BotDisconnected = true
	tenantID := session.TenantID
	botName := session.BotName
	var viewer *Client
	if session.ViewerClientID != "" {
		viewer = h.clients[session.ViewerClientID]
	}
	h.mutex.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
	defer cancel()
	if h.dbPool != nil {
		_, _ = h.dbPool.Exec(ctx, `
			UPDATE master.attention_requests
			SET status = 'pending', updated_at = now()
			WHERE tenant_id = $1 AND id = $2::uuid AND status = 'processing'`,
			tenantID, requestID,
		)
		h.broadcastAttentionRow(ctx, tenantID, requestID, "update")
	}
	if viewer != nil {
		h.sendFrame(viewer, "live-assist:state", map[string]any{
			"requestId": requestID,
			"status":    "bot_disconnected",
		})
	}
	_ = botName
}

func (h *Hub) releaseLiveAssistForClient(client *Client) {
	if client.ConnectionType == connectionTypeClient {
		var ids []string
		h.mutex.RLock()
		for id, session := range h.liveAssist {
			if session.ViewerClientID == client.ID {
				ids = append(ids, id)
			}
		}
		h.mutex.RUnlock()
		for _, id := range ids {
			h.releaseLiveAssistSessionByViewer(id, client.ID)
		}
		return
	}
	if client.ConnectionType == connectionTypeBot {
		var ids []string
		h.mutex.Lock()
		for id, session := range h.liveAssist {
			if session.TenantID == client.TenantID && session.BotName == client.Name {
				session.BotDisconnected = true
				ids = append(ids, id)
			}
		}
		h.mutex.Unlock()
		for _, id := range ids {
			h.markLiveAssistBotDisconnected(id)
		}
	}
}

func (h *Hub) closeLiveAssistSessionForRequest(requestID string, status string, note string) {
	h.mutex.Lock()
	session := h.liveAssist[requestID]
	if session == nil {
		h.mutex.Unlock()
		return
	}
	var viewer *Client
	if session.ViewerClientID != "" {
		viewer = h.clients[session.ViewerClientID]
	}
	delete(h.liveAssist, requestID)
	h.mutex.Unlock()
	if viewer != nil {
		h.sendFrame(viewer, "live-assist:state", map[string]any{
			"requestId": requestID,
			"status":    status,
			"note":      note,
		})
	}
}

func (h *Hub) notifyLiveAssistAttentionStatus(requestID, status string) {
	if status == "resolved" || status == "cancelled" || status == "expired" {
		h.closeLiveAssistSessionForRequest(requestID, status, "")
	}
}

func (h *Hub) expireLiveAssistSessions() {
	h.mutex.RLock()
	sessions := make([]*liveAssistSession, 0, len(h.liveAssist))
	for _, session := range h.liveAssist {
		copySession := *session
		sessions = append(sessions, &copySession)
	}
	h.mutex.RUnlock()
	for _, session := range sessions {
		ctx, cancel := context.WithTimeout(context.Background(), h.dbTimeout)
		info, ok := h.getLiveAssistRequest(ctx, session.TenantID, session.RequestID)
		if !ok {
			cancel()
			h.closeLiveAssistSessionForRequest(session.RequestID, "expired", "Live assist tidak ditemukan")
			continue
		}
		expired := info.Status == "resolved" || info.Status == "cancelled" || info.Status == "expired" ||
			(info.ExpiresAt != nil && !info.ExpiresAt.After(time.Now()))
		if expired {
			wasActive := info.Status == "pending" || info.Status == "processing"
			if wasActive {
				h.updateAttentionStatusForLiveAssist(ctx, session.TenantID, session.RequestID, "expired")
			}
			cancel()
			finalStatus := info.Status
			note := "Live assist berakhir"
			if wasActive {
				finalStatus = "expired"
				note = "Live assist timeout"
			}
			h.closeLiveAssistSessionForRequest(session.RequestID, finalStatus, note)
			continue
		}
		cancel()
	}
}

func mustJSON(value any) []byte {
	bytes, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return bytes
}

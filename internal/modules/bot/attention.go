package bot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"atlas-api/internal/middleware"
	"atlas-api/internal/response"
)

type AttentionRecord struct {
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

const attentionSelectColumns = `id::text, tenant_id, bot_name, module_instance_id, kind, status, title, prompt, payload, sensitive, attempt, last_error, expires_at, created_at, updated_at, resolved_at, resolved_by, resolved_note`

func scanAttentionRecord(row pgx.Row) (AttentionRecord, error) {
	var record AttentionRecord
	var payload []byte
	err := row.Scan(
		&record.ID, &record.TenantID, &record.BotName, &record.ModuleInstanceID,
		&record.Kind, &record.Status, &record.Title, &record.Prompt, &payload,
		&record.Sensitive, &record.Attempt, &record.LastError, &record.ExpiresAt,
		&record.CreatedAt, &record.UpdatedAt, &record.ResolvedAt, &record.ResolvedBy,
		&record.ResolvedNote,
	)
	if len(payload) > 0 {
		record.Payload = json.RawMessage(payload)
	} else {
		record.Payload = json.RawMessage(`{}`)
	}
	return record, err
}

func isValidAttentionID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

func (h *BotHandler) findAttentionByID(ctx context.Context, tenantID, id string) (AttentionRecord, error) {
	return scanAttentionRecord(h.dbPool.QueryRow(ctx,
		`SELECT `+attentionSelectColumns+` FROM master.attention_requests
		 WHERE tenant_id = $1 AND id = $2::uuid
		 ORDER BY created_at DESC LIMIT 1`,
		tenantID, id,
	))
}

func (h *BotHandler) broadcastAttention(ctx context.Context, tenantID, id string) {
	if h.wsHub == nil {
		return
	}
	record, err := h.findAttentionByID(ctx, tenantID, id)
	if err != nil {
		return
	}
	h.wsHub.BroadcastAttention(tenantID, map[string]any{
		"action":  "update",
		"request": record,
	})
}

func (h *BotHandler) ListAttention(w http.ResponseWriter, r *http.Request) {
	uCtx, ok := middleware.GetUserContext(r.Context())
	if !ok {
		response.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	botName := r.URL.Query().Get("botName")
	if botName == "" {
		botName = r.URL.Query().Get("bot_name")
	}
	if h.wsHub != nil {
		_ = h.wsHub.ExpireAttention(r.Context(), uCtx.TenantID, botName)
	}

	statuses := normalizeAttentionStatusList(r.URL.Query().Get("status"))
	if raw := r.URL.Query().Get("status"); raw != "" && len(statuses) == 0 {
		response.Error(w, http.StatusBadRequest, "invalid status filter")
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind != "" && !validAttentionKind(kind) {
		response.Error(w, http.StatusBadRequest, "invalid kind filter")
		return
	}

	page, limit, offset := response.ParsePagination(r)
	if limit > 100 {
		limit = 100
	}

	where := []string{"tenant_id = $1"}
	args := []any{uCtx.TenantID}
	add := func(clause string, value any) {
		args = append(args, value)
		where = append(where, strings.Replace(clause, "?", "$"+strconv.Itoa(len(args)), 1))
	}
	if botName != "" {
		add("bot_name = ?", botName)
	}
	if len(statuses) > 0 {
		add("status = ANY(?)", statuses)
	}
	if kind != "" {
		add("kind = ?", kind)
	}
	whereSQL := strings.Join(where, " AND ")

	var total int64
	if err := h.dbPool.QueryRow(r.Context(),
		`SELECT COUNT(*) FROM master.attention_requests WHERE `+whereSQL, args...,
	).Scan(&total); err != nil {
		response.Error(w, http.StatusInternalServerError, "failed to count attention requests", err)
		return
	}

	args = append(args, limit, offset)
	rows, err := h.dbPool.Query(r.Context(),
		`SELECT `+attentionSelectColumns+` FROM master.attention_requests
		 WHERE `+whereSQL+`
		 ORDER BY created_at DESC
		 LIMIT $`+strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)),
		args...,
	)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "failed to list attention requests", err)
		return
	}
	defer rows.Close()

	records := make([]AttentionRecord, 0)
	for rows.Next() {
		record, err := scanAttentionRecord(rows)
		if err != nil {
			response.Error(w, http.StatusInternalServerError, "failed to scan attention request", err)
			return
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		response.Error(w, http.StatusInternalServerError, "failed to read attention requests", err)
		return
	}
	response.JSON(w, http.StatusOK, response.NewPaginationResponse(records, total, page, limit))
}

func (h *BotHandler) GetAttention(w http.ResponseWriter, r *http.Request) {
	uCtx, ok := middleware.GetUserContext(r.Context())
	if !ok {
		response.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := chi.URLParam(r, "id")
	if !isValidAttentionID(id) {
		response.Error(w, http.StatusBadRequest, "invalid attention id")
		return
	}
	if h.wsHub != nil {
		_ = h.wsHub.ExpireAttention(r.Context(), uCtx.TenantID, "")
	}
	record, err := h.findAttentionByID(r.Context(), uCtx.TenantID, id)
	if errors.Is(err, pgx.ErrNoRows) {
		response.Error(w, http.StatusNotFound, "attention request not found")
		return
	}
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "failed to fetch attention request", err)
		return
	}
	response.JSON(w, http.StatusOK, record)
}

func (h *BotHandler) RespondAttention(w http.ResponseWriter, r *http.Request) {
	uCtx, ok := middleware.GetUserContext(r.Context())
	if !ok {
		response.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := chi.URLParam(r, "id")
	if !isValidAttentionID(id) {
		response.Error(w, http.StatusBadRequest, "invalid attention id")
		return
	}
	var req struct {
		Value *string `json:"value"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			response.Error(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	if h.wsHub != nil {
		_ = h.wsHub.ExpireAttention(r.Context(), uCtx.TenantID, "")
	}
	record, err := h.findAttentionByID(r.Context(), uCtx.TenantID, id)
	if errors.Is(err, pgx.ErrNoRows) {
		response.Error(w, http.StatusNotFound, "attention request not found")
		return
	}
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "failed to fetch attention request", err)
		return
	}
	if record.Status != "pending" {
		response.Error(w, http.StatusConflict, "attention request is not pending")
		return
	}
	if h.wsHub == nil || !h.wsHub.IsBotConnected(uCtx.TenantID, record.BotName) {
		response.Error(w, http.StatusConflict, "bot offline")
		return
	}

	switch record.Kind {
	case "otp":
		if req.Value == nil || strings.TrimSpace(*req.Value) == "" {
			response.Error(w, http.StatusBadRequest, "otp value is required")
			return
		}
		value := strings.TrimSpace(*req.Value)
		if _, err := h.dbPool.Exec(r.Context(), `
			UPDATE master.attention_requests
			SET status = 'processing', last_error = NULL, updated_at = now()
			WHERE tenant_id = $1 AND id = $2::uuid AND status = 'pending'`,
			uCtx.TenantID, id,
		); err != nil {
			response.Error(w, http.StatusInternalServerError, "failed to update attention request", err)
			return
		}
		if err := h.forwardAttention(r.Context(), uCtx.TenantID, record.BotName, "attention:respond", map[string]any{
			"requestId":        record.ID,
			"botName":          record.BotName,
			"moduleInstanceId": record.ModuleInstanceID,
			"kind":             record.Kind,
			"value":            value,
		}); err != nil {
			_, _ = h.dbPool.Exec(r.Context(), `
				UPDATE master.attention_requests
				SET status = 'pending', updated_at = now()
				WHERE tenant_id = $1 AND id = $2::uuid AND status = 'processing'`,
				uCtx.TenantID, id,
			)
			response.Error(w, http.StatusConflict, err.Error())
			return
		}
	case "submit":
		if _, err := h.dbPool.Exec(r.Context(), `
			UPDATE master.attention_requests
			SET status = 'processing', updated_at = now()
			WHERE tenant_id = $1 AND id = $2::uuid AND status = 'pending'`,
			uCtx.TenantID, id,
		); err != nil {
			response.Error(w, http.StatusInternalServerError, "failed to update attention request", err)
			return
		}
		if err := h.forwardAttention(r.Context(), uCtx.TenantID, record.BotName, "attention:respond", map[string]any{
			"requestId":        record.ID,
			"botName":          record.BotName,
			"moduleInstanceId": record.ModuleInstanceID,
			"kind":             record.Kind,
		}); err != nil {
			_, _ = h.dbPool.Exec(r.Context(), `
				UPDATE master.attention_requests
				SET status = 'pending', updated_at = now()
				WHERE tenant_id = $1 AND id = $2::uuid AND status = 'processing'`,
				uCtx.TenantID, id,
			)
			response.Error(w, http.StatusConflict, err.Error())
			return
		}
	case "notice":
		if _, err := h.dbPool.Exec(r.Context(), `
			UPDATE master.attention_requests
			SET status = 'resolved', resolved_at = now(), resolved_by = 'dashboard', updated_at = now()
			WHERE tenant_id = $1 AND id = $2::uuid AND status = 'pending'`,
			uCtx.TenantID, id,
		); err != nil {
			response.Error(w, http.StatusInternalServerError, "failed to update attention request", err)
			return
		}
		// The bot does not need to receive an acknowledgement for notices.
	default:
		response.Error(w, http.StatusBadRequest, "attention kind cannot be responded to via REST")
		return
	}

	h.broadcastAttention(r.Context(), uCtx.TenantID, id)
	updated, err := h.findAttentionByID(r.Context(), uCtx.TenantID, id)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "failed to reload attention request", err)
		return
	}
	response.JSON(w, http.StatusOK, updated)
}

func (h *BotHandler) ResendAttention(w http.ResponseWriter, r *http.Request) {
	uCtx, ok := middleware.GetUserContext(r.Context())
	if !ok {
		response.Error(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id := chi.URLParam(r, "id")
	if !isValidAttentionID(id) {
		response.Error(w, http.StatusBadRequest, "invalid attention id")
		return
	}
	if h.wsHub != nil {
		_ = h.wsHub.ExpireAttention(r.Context(), uCtx.TenantID, "")
	}
	record, err := h.findAttentionByID(r.Context(), uCtx.TenantID, id)
	if errors.Is(err, pgx.ErrNoRows) {
		response.Error(w, http.StatusNotFound, "attention request not found")
		return
	}
	if err != nil {
		response.Error(w, http.StatusInternalServerError, "failed to fetch attention request", err)
		return
	}
	if record.Kind != "otp" {
		response.Error(w, http.StatusBadRequest, "resend is only supported for otp requests")
		return
	}
	if record.Status != "pending" {
		response.Error(w, http.StatusConflict, "attention request is not pending")
		return
	}
	if h.wsHub == nil || !h.wsHub.IsBotConnected(uCtx.TenantID, record.BotName) {
		response.Error(w, http.StatusConflict, "bot offline")
		return
	}
	if err := h.forwardAttention(r.Context(), uCtx.TenantID, record.BotName, "attention:resend", map[string]any{
		"requestId":        record.ID,
		"botName":          record.BotName,
		"moduleInstanceId": record.ModuleInstanceID,
		"kind":             record.Kind,
	}); err != nil {
		response.Error(w, http.StatusConflict, err.Error())
		return
	}
	response.JSON(w, http.StatusOK, map[string]string{"message": "resend requested"})
}

func (h *BotHandler) forwardAttention(ctx context.Context, tenantID, botName, event string, data map[string]any) error {
	if h.wsHub == nil {
		return errors.New("bot is not connected")
	}
	msg, err := json.Marshal(map[string]any{"event": event, "data": data})
	if err != nil {
		return err
	}
	if err := h.wsHub.ForwardToBot(tenantID, botName, msg); err != nil {
		return errors.New("bot offline")
	}
	return nil
}

func validAttentionKind(kind string) bool {
	switch kind {
	case "otp", "submit", "notice", "live_assist":
		return true
	}
	return false
}

func normalizeAttentionStatusList(raw string) []string {
	var statuses []string
	for _, part := range strings.Split(raw, ",") {
		value := strings.TrimSpace(part)
		if value == "" {
			continue
		}
		switch value {
		case "pending", "processing", "resolved", "expired", "cancelled":
			statuses = append(statuses, value)
		}
	}
	return statuses
}

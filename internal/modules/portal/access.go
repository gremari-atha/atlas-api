package portal

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"atlas-api/internal/modules/portalaccess"
	"atlas-api/internal/response"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func accessFailure(w http.ResponseWriter, r *http.Request, err error) {
	var problem *portalaccess.Error
	if errors.As(err, &problem) {
		checkoutFailure(w, r, problem.Status, problem.Code, problem.Reference, nil)
		return
	}
	fail(w, r, 503, "access_unavailable")
}
func accessID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "checkoutID"))
	if err != nil {
		fail(w, r, 404, "unauthorized_checkout")
		return uuid.Nil, false
	}
	return id, true
}
func (h *Handler) claim(w http.ResponseWriter, r *http.Request) {
	var input struct {
		TransactionID string `json:"transaction_id"`
	}
	if !decode(w, r, &input) {
		return
	}
	id, err := h.access.Claim(r.Context(), purchaseScope(r), input.TransactionID)
	if err != nil {
		accessFailure(w, r, err)
		return
	}
	response.JSON(w, 200, map[string]any{"data": map[string]any{"id": id}})
}
func (h *Handler) open(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Accepted bool `json:"accepted"`
	}
	if !decode(w, r, &input) {
		return
	}
	id, ok := accessID(w, r)
	if !ok {
		return
	}
	value, err := h.access.Open(r.Context(), purchaseScope(r), id, input.Accepted)
	if err != nil {
		accessFailure(w, r, err)
		return
	}
	response.JSON(w, 200, map[string]any{"data": value})
}
func (h *Handler) account(w http.ResponseWriter, r *http.Request) {
	id, ok := accessID(w, r)
	if !ok {
		return
	}
	value, err := h.access.Account(r.Context(), purchaseScope(r), id)
	if err != nil {
		accessFailure(w, r, err)
		return
	}
	response.JSON(w, 200, map[string]any{"data": value})
}

func (h *Handler) inbox(w http.ResponseWriter, r *http.Request) {
	id, ok := accessID(w, r)
	if !ok {
		return
	}
	var before int64
	if raw := r.URL.Query().Get("before"); raw != "" {
		var err error
		before, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || before <= 0 {
			fail(w, r, 422, "invalid_cursor")
			return
		}
	}
	value, err := h.access.Inbox(r.Context(), purchaseScope(r), id, before)
	if err != nil {
		accessFailure(w, r, err)
		return
	}
	response.JSON(w, 200, map[string]any{"data": value})
}
func (h *Handler) message(w http.ResponseWriter, r *http.Request) {
	id, ok := accessID(w, r)
	if !ok {
		return
	}
	messageID, err := strconv.ParseInt(chi.URLParam(r, "messageID"), 10, 64)
	if err != nil || messageID <= 0 {
		fail(w, r, 404, "message_not_found")
		return
	}
	value, err := h.access.Message(r.Context(), purchaseScope(r), id, messageID)
	if err != nil {
		accessFailure(w, r, err)
		return
	}
	if strings.EqualFold(strings.TrimSpace(value.Method), "RAW") {
		// A separate document with an opaque sandbox origin, even if a customer
		// navigates directly rather than using the UI's sandboxed iframe.
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'self'")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(value.Value))
		return
	}
	response.JSON(w, 200, map[string]any{"data": map[string]string{"value": value.Value, "extract_method": value.Method}})
}

func (h *Handler) otpCode(w http.ResponseWriter, r *http.Request) {
	id, ok := accessID(w, r)
	if !ok {
		return
	}
	value, err := h.access.Code(r.Context(), purchaseScope(r), id, nil)
	if err != nil {
		accessFailure(w, r, err)
		return
	}
	response.JSON(w, 200, map[string]any{"data": value})
}
func (h *Handler) copyOTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		OperationID uuid.UUID `json:"operation_id"`
	}
	if !decode(w, r, &input) {
		return
	}
	id, ok := accessID(w, r)
	if !ok {
		return
	}
	value, err := h.access.Code(r.Context(), purchaseScope(r), id, &input.OperationID)
	if err != nil {
		accessFailure(w, r, err)
		return
	}
	response.JSON(w, 200, map[string]any{"data": value})
}

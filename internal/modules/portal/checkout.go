package portal

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/catalog"
	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/response"
	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func purchaseScope(r *http.Request) checkout.Scope {
	portal := identity(r)
	browser, _ := r.Context().Value(browserContextKey{}).(uuid.UUID)
	return checkout.Scope{Tenant: portal.Tenant, PortalID: portal.ID, BrowserID: browser}
}

func (h *Handler) paymentCredential(ctx context.Context, tenant string, portalID, config uuid.UUID) (string, error) {
	var encrypted string
	var version int
	// Rotation within the same explicitly declared integration may revoke the
	// original API key. Use its latest replacement without changing the saved
	// merchant/body/scope, even if current config has switched accounts. Prefer
	// current when matching; a different account/merchant never supplies a key.
	err := h.db.QueryRow(ctx, `SELECT replacement.api_key_encrypted,replacement.key_version
		FROM `+database.TenantTable(tenant, "portal_payment_config")+` p JOIN `+database.TenantTable(tenant, "portal_config")+` c ON c.portal_id=$2
		JOIN LATERAL (SELECT candidate.api_key_encrypted,candidate.key_version FROM `+database.TenantTable(tenant, "portal_payment_config")+` candidate
		WHERE candidate.integration_identity=p.integration_identity AND candidate.merchant_code=p.merchant_code
		ORDER BY (candidate.id=c.current_payment_config_id) DESC,candidate.created_at DESC,candidate.id DESC LIMIT 1) replacement ON true
		WHERE p.id=$1`, config, portalID).Scan(&encrypted, &version)
	if err != nil {
		return "", err
	}
	return h.decrypt(portalID.String(), "notipay-api", encrypted, version)
}

func (h *Handler) createCheckout(w http.ResponseWriter, r *http.Request) {
	var input checkout.Input
	if !decode(w, r, &input) {
		return
	}
	scope := purchaseScope(r)
	// Existing status/resume must remain usable during operator/provider outages.
	// Prepare checks saved idempotency before sales/limiter. Invalid peer fails
	// only the new-payment limiter; it must not break an existing intent resume.
	peer := h.checkoutIP(r)
	intent, existing, err := h.checkouts.Prepare(r.Context(), scope, input, r.Header.Get("Idempotency-Key"), peer)
	if err != nil {
		if errors.Is(err, checkout.ErrActiveCheckout) {
			checkoutFailure(w, r, 409, "active_checkout_exists", intent.SupportReference, intent)
			return
		}
		var changed *checkout.QuoteChanged
		if errors.As(err, &changed) {
			checkoutFailure(w, r, 409, "quote_changed", "", changed.Quote)
			return
		}
		var problem *catalog.Error
		switch {
		case errors.Is(err, checkout.ErrInvalidIntent):
			fail(w, r, 422, "invalid_checkout")
		case errors.Is(err, checkout.ErrIdempotencyConflict):
			checkoutFailure(w, r, 409, "idempotency_conflict", intent.SupportReference, nil)
		case errors.Is(err, checkout.ErrSalesDisabled):
			fail(w, r, 409, "sales_disabled")
		case errors.Is(err, checkout.ErrOutOfStock):
			fail(w, r, 409, "out_of_stock")
		case errors.Is(err, checkout.ErrRateLimited):
			w.Header().Set("Retry-After", "600")
			fail(w, r, 429, "rate_limited")
		case errors.As(err, &problem):
			fail(w, r, problem.Status, problem.Code)
		default:
			fail(w, r, 503, "checkout_temporarily_unavailable")
		}
		return
	}
	if h.payments != nil {
		// Processing errors leave a durable due intent; never create another ID.
		_ = h.payments.Process(r.Context(), scope.Tenant, intent.ID)
	}
	view, err := h.checkouts.Read(r.Context(), scope, intent.ID)
	if err != nil {
		checkoutFailure(w, r, 503, "checkout_temporarily_unavailable", intent.SupportReference, intent)
		return
	}
	status := 201
	if existing {
		status = 200
	}
	if !h.accessView(w, r, &view) {
		return
	}
	response.JSON(w, status, map[string]any{"data": view})
}

func checkoutFailure(w http.ResponseWriter, r *http.Request, status int, code, reference string, data any) {
	problem := map[string]string{"code": code, "message": code, "request_id": chimiddleware.GetReqID(r.Context())}
	if reference != "" {
		problem["support_reference"] = reference
	}
	result := map[string]any{"error": problem}
	if data != nil {
		result["data"] = data
	}
	response.JSON(w, status, result)
}

func (h *Handler) accessView(w http.ResponseWriter, r *http.Request, view *checkout.View) bool {
	if view.FulfillmentState != "ready" {
		view.Access = &checkout.AccessView{State: "unavailable"}
		return true
	}
	access, err := h.access.Status(r.Context(), purchaseScope(r), view.ID)
	if err != nil {
		checkoutFailure(w, r, 503, "access_unavailable", view.SupportReference, nil)
		return false
	}
	view.Access = &access
	return true
}

func (h *Handler) trustedProxy(ip netip.Addr) bool {
	for _, prefix := range h.trustedProxies {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// checkoutIP never changes RemoteAddr/log authority. Walk XFF from the verified
// socket peer right-to-left and stop at the first untrusted hop; the caller's
// forged leftmost address is not authoritative. Malformed chains fall back to
// the actual peer. Forwarded/X-Real-IP are intentionally not alternative inputs.
func (h *Handler) checkoutIP(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(peer)
	if err != nil || ip.Zone() != "" {
		return ""
	}
	ip = ip.Unmap()
	if !h.trustedProxy(ip) {
		return ip.String()
	}
	forwarded := r.Header.Values("X-Forwarded-For")
	if len(forwarded) != 1 || len(forwarded[0]) > 4096 {
		return ip.String()
	}
	parts := strings.Split(forwarded[0], ",")
	if len(parts) > 32 {
		return ip.String()
	}
	chain := make([]netip.Addr, len(parts))
	for i, value := range parts {
		address, err := netip.ParseAddr(strings.TrimSpace(value))
		if err != nil || address.Zone() != "" {
			return ip.String()
		}
		chain[i] = address.Unmap()
	}
	for i := len(chain) - 1; i >= 0 && h.trustedProxy(ip); i-- {
		ip = chain[i]
	}
	return ip.String()
}

func (h *Handler) readCheckout(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "checkoutID"))
	if err != nil {
		fail(w, r, 404, "unauthorized_checkout")
		return
	}
	view, err := h.checkouts.Read(r.Context(), purchaseScope(r), id)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, 404, "unauthorized_checkout")
		return
	}
	if err != nil {
		fail(w, r, 503, "checkout_temporarily_unavailable")
		return
	}
	if !h.accessView(w, r, &view) {
		return
	}
	response.JSON(w, 200, map[string]any{"data": view})
}

func (h *Handler) activeCheckout(w http.ResponseWriter, r *http.Request) {
	view, err := h.checkouts.Active(r.Context(), purchaseScope(r))
	if errors.Is(err, pgx.ErrNoRows) {
		response.JSON(w, 200, map[string]any{"data": nil})
		return
	}
	if err != nil {
		fail(w, r, 503, "checkout_temporarily_unavailable")
		return
	}
	if !h.accessView(w, r, &view) {
		return
	}
	response.JSON(w, 200, map[string]any{"data": view})
}

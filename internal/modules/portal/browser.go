package portal

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/response"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const browserCookie = "__Host-atlas_portal_browser"
const browserMaxAge = 30 * 24 * time.Hour

type portalIdentity struct {
	ID     uuid.UUID
	Tenant string
}
type portalContextKey struct{}
type browserContextKey struct{}

func identity(r *http.Request) portalIdentity {
	return r.Context().Value(portalContextKey{}).(portalIdentity)
}

func (h *Handler) portalScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var portal portalIdentity
		err := h.db.QueryRow(r.Context(), `SELECT id,tenant_id FROM master.portal_registry WHERE slug=$1`, chi.URLParam(r, "slug")).Scan(&portal.ID, &portal.Tenant)
		if errors.Is(err, pgx.ErrNoRows) {
			fail(w, r, 404, "portal_not_found")
			return
		}
		if err != nil {
			fail(w, r, 503, "portal_unavailable")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), portalContextKey{}, portal)))
	})
}

func (h *Handler) publicConfig(w http.ResponseWriter, r *http.Request) {
	var brand, whatsapp, theme, colorTheme string
	var enabled bool
	var logo *uuid.UUID
	var logoKey *string
	tenant := identity(r).Tenant
	err := h.db.QueryRow(r.Context(), `SELECT c.brand_name,c.whatsapp,c.theme,c.color_theme,c.sales_enabled,c.logo_media_id,m.storage_key FROM `+database.TenantTable(tenant, "portal_config")+` c LEFT JOIN `+database.TenantTable(tenant, "media_asset")+` m ON m.id=c.logo_media_id AND m.state='ready' WHERE c.singleton`).Scan(&brand, &whatsapp, &theme, &colorTheme, &enabled, &logo, &logoKey)
	if err != nil {
		fail(w, r, 503, "portal_unavailable")
		return
	}
	var logoURL *string
	if logoKey != nil {
		value := h.origin + "/_portal-media/" + *logoKey
		logoURL = &value
	}
	response.JSON(w, 200, map[string]any{"data": map[string]any{
		"brand_name": brand, "whatsapp": whatsapp, "theme": theme, "color_theme": colorTheme, "sales_enabled": enabled, "logo_media_id": logo, "configured": true,
		"logo_url": logoURL,
	}})
}

func (h *Handler) publicSecurity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Del("Access-Control-Allow-Origin")
		w.Header().Del("Access-Control-Allow-Credentials")
		w.Header().Del("Access-Control-Allow-Headers")
		w.Header().Del("Access-Control-Allow-Methods")
		if origin := r.Header.Get("Origin"); origin != "" && origin != h.origin {
			fail(w, r, 403, "origin_denied")
			return
		}
		if r.Method == "OPTIONS" {
			if !h.trustedBrowserMutation(w, r) {
				return
			}
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Public CORS isolation includes unknown paths and provider ingress, independent
// of browser-only Origin/CSRF policy on the storefront subtree.
func publicCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "Access-Control-Allow-Headers", "Access-Control-Allow-Methods"} {
			w.Header().Del(name)
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) trustedBrowserMutation(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Origin") != h.origin {
		fail(w, r, 403, "origin_denied")
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		fail(w, r, 403, "origin_denied")
		return false
	}
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" && mode != "cors" && mode != "same-origin" {
		fail(w, r, 403, "origin_denied")
		return false
	}
	return true
}

func browserToken(r *http.Request) ([]byte, bool) {
	cookie, err := r.Cookie(browserCookie)
	if err != nil {
		return nil, false
	}
	token, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil || len(token) != 32 || base64.RawURLEncoding.EncodeToString(token) != cookie.Value {
		return nil, false
	}
	return token, true
}

func csrfToken(token []byte) string {
	mac := hmac.New(sha256.New, token)
	_, _ = mac.Write([]byte("atlas:portal:csrf:v1"))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Browser protects future checkout/access mutations. Neither a tenant token nor
// a checkout UUID can substitute for the browser cookie and its CSRF proof.
func (h *Handler) Browser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := browserToken(r)
		if !ok {
			fail(w, r, 401, "browser_required")
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			if !h.trustedBrowserMutation(w, r) {
				return
			}
			if !hmac.Equal([]byte(r.Header.Get("X-CSRF-Token")), []byte(csrfToken(token))) {
				fail(w, r, 403, "csrf_denied")
				return
			}
		}
		hash := sha256.Sum256(token)
		var id uuid.UUID
		err := h.db.QueryRow(r.Context(), `SELECT id FROM master.portal_browser WHERE token_hash=$1 AND expires_at>NOW()`, hash[:]).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			fail(w, r, 401, "browser_required")
			return
		}
		if err != nil {
			fail(w, r, 503, "browser_unavailable")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), browserContextKey{}, id)))
	})
}

func (h *Handler) bootstrap(w http.ResponseWriter, r *http.Request) {
	if !h.trustedBrowserMutation(w, r) {
		return
	}
	var input struct{}
	if !decode(w, r, &input) {
		return
	}
	token, ok := browserToken(r)
	if ok {
		hash := sha256.Sum256(token)
		var id uuid.UUID
		err := h.db.QueryRow(r.Context(), `UPDATE master.portal_browser SET last_seen_at=NOW(),expires_at=NOW()+($2::bigint*INTERVAL '1 second') WHERE token_hash=$1 AND expires_at>NOW() RETURNING id`, hash[:], int64(h.browserMaxAge/time.Second)).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			ok = false
		} else if err != nil {
			fail(w, r, 503, "browser_unavailable")
			return
		}
	}
	if !ok {
		token = make([]byte, 32)
		if _, err := rand.Read(token); err != nil {
			fail(w, r, 503, "browser_unavailable")
			return
		}
		hash := sha256.Sum256(token)
		if _, err := h.db.Exec(r.Context(), `INSERT INTO master.portal_browser(id,token_hash,expires_at) VALUES($1,$2,NOW()+($3::bigint*INTERVAL '1 second'))`, uuid.New(), hash[:], int64(h.browserMaxAge/time.Second)); err != nil {
			fail(w, r, 503, "browser_unavailable")
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: browserCookie, Value: base64.RawURLEncoding.EncodeToString(token), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(h.browserMaxAge / time.Second), Expires: time.Now().UTC().Add(h.browserMaxAge)})
	response.JSON(w, 200, map[string]any{"data": map[string]string{"csrf_token": csrfToken(token)}})
}

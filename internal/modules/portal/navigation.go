package portal

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// InternalHandler is served on a separate, unpublished listener. It only checks
// document navigation against the registry; it never selects a tenant schema or
// grants a browser/account capability. Do not mount it on the public API router.
func (h *Handler) InternalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /navigation", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		slug, ok := navigationSlug(r.Header.Get("X-Original-URI"))
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		var exists bool
		if err := h.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM master.portal_registry WHERE slug=$1)`, slug).Scan(&exists); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !exists {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func navigationSlug(raw string) (string, bool) {
	if len(raw) > 1024 || !strings.HasPrefix(raw, "/") {
		return "", false
	}
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.IsAbs() || u.RawQuery != "" || u.RawPath != "" || u.Fragment != "" {
		return "", false
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"), "/")
	if len(parts) == 0 || !slugPattern.MatchString(parts[0]) || reservedSlugs[parts[0]] {
		return "", false
	}
	if len(parts) == 1 {
		return parts[0], true
	}
	if len(parts) != 3 {
		return "", false
	}
	switch parts[1] {
	case "listings":
		id, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || id < 1 || strconv.FormatInt(id, 10) != parts[2] {
			return "", false
		}
	case "checkouts":
		if len(parts[2]) != 36 {
			return "", false
		}
		if _, err := uuid.Parse(parts[2]); err != nil {
			return "", false
		}
	default:
		return "", false
	}
	return parts[0], true
}

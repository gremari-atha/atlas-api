package middleware_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"atlas-api/internal/middleware"
)

func TestPortalFailureLogDoesNotCopyCallerPathsOrIdentity(t *testing.T) {
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buffer, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	handler := middleware.StructuredLogger(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }))
	r := httptest.NewRequest("POST", "/_portal-api/CANARY_SECRET_PATH", strings.NewReader(`{"code":"CANARY_SECRET_BODY"}`))
	r.Header.Set("x-tenant-id", "CANARY_SECRET_HEADER")
	r.Header.Set("Cookie", "CANARY_SECRET_COOKIE")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if strings.Contains(buffer.String(), "CANARY_SECRET") {
		t.Fatal("public failure log copied a caller-provided secret")
	}
}

func TestPortalTransactionIDIsNotCopiedIntoTenantFailureAccessLog(t *testing.T) {
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buffer, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	const ap = "APAAAAAAAAAAAAAAAAAAAAAAAAAA"
	handler := middleware.StructuredLogger(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/transaction/"+ap, nil))
	if strings.Contains(buffer.String(), ap) {
		t.Fatal("tenant transaction access failure logged a full claim code")
	}
}

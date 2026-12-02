package main

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
)

func TestLegacyCORSNeverShortCircuitsPortalAuthorization(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) })
	for _, method := range []string{"GET", "POST", "OPTIONS"} {
		for _, path := range []string{"/_portal-api/v1/portals/example/bootstrap", "/_portal-media/file"} {
			r := httptest.NewRequest(method, path, nil)
			r.Header.Set("Origin", "https://hostile.example")
			w := httptest.NewRecorder()
			corsMiddleware(next).ServeHTTP(w, r)
			if w.Code != 403 || w.Header().Get("Access-Control-Allow-Origin") != "" || w.Header().Get("Access-Control-Allow-Credentials") != "" {
				t.Fatal("legacy CORS bypassed portal authorization")
			}
		}
	}
}

func TestPortalStartupRejectsInvalidConfigBeforeDatabase(t *testing.T) {
	if os.Getenv("ATLAS_PORTAL_STARTUP_CHILD") == "1" {
		main()
		return
	}
	command := exec.Command(os.Args[0], "-test.run=^TestPortalStartupRejectsInvalidConfigBeforeDatabase$")
	command.Dir = t.TempDir() // No production .env loader access.
	command.Env = []string{"ATLAS_PORTAL_STARTUP_CHILD=1", "PORTAL_ROUTES_ENABLED=true", "PORTAL_PUBLIC_ORIGIN=https://portal.example.test", "PORTAL_SECRETS_KEY=", "OTP_ENCRYPTION_KEY=" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{42}, 32)), "DATABASE_URL=postgres://portal_test:synthetic@127.0.0.1:1/atlas_portal_test?sslmode=disable", "REDIS_URL=redis://127.0.0.1:1/15"}
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "invalid portal configuration") || strings.Contains(string(output), "failed to initialize postgres") {
		t.Fatalf("invalid portal config did not fail before service initialization: %v %s", err, output)
	}
}

func TestPortalKeepsSocketPeerAndGeneratesItsOwnRequestID(t *testing.T) {
	r := httptest.NewRequest("POST", "/_portal-api/v1/portals/example/bootstrap", nil)
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("X-Forwarded-For", "198.51.100.1")
	r.Header.Set("X-Request-ID", "CANARY_SECRET_ID")
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RemoteAddr != "127.0.0.1:12345" {
			t.Fatal("untrusted forwarded IP overrode socket peer")
		}
		if id := chimiddleware.GetReqID(r.Context()); id == "" || id == "CANARY_SECRET_ID" {
			t.Fatal("public request ID was not generated")
		}
	})
	requestIDMiddleware(realIPMiddleware(next)).ServeHTTP(httptest.NewRecorder(), r)
}

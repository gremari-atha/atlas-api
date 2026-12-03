package portal_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/portal"
	"github.com/go-chi/chi/v5"
)

func portalTestDirectory(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("browser runner location unavailable")
	}
	return filepath.Dir(file)
}

func TestPortalBrowserBootstrapOpenResponseLossAndRawIsolation(t *testing.T) {
	f := newCapacityFixture(t)
	id, ap := readyAccessCheckout(t, f)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.platform_product_portal SET enable_inbox=true WHERE platform_product_id=1;INSERT INTO portal_http.portal_listing_subject(platform_product_id,email_subject_id) VALUES(1,1)`); err != nil {
		t.Fatal(err)
	}
	var router http.Handler
	var external atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_portal-api/") {
			router.ServeHTTP(w, r)
			return
		}
		if r.URL.Path != "/" {
			if r.URL.Path == "/exfil" {
				external.Add(1)
			}
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><title>Synthetic API browser harness</title><body>Fixture only</body>`))
	}))
	defer server.Close()
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: server.URL, CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}})
	if err != nil {
		t.Fatal(err)
	}
	routes := chi.NewRouter()
	h.RegisterRoutes(routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	router = routes
	bounded, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	command := exec.CommandContext(bounded, "node", "browser/access.mjs")
	command.Dir = portalTestDirectory(t)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = command.Process.Kill() }()
	if err := json.NewEncoder(stdin).Encode(map[string]string{"origin": server.URL, "id": id, "ap": ap}); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "OPENED" {
		_ = command.Wait()
		t.Fatalf("browser init/open failed: %s", stderr.String())
	}
	var rawID string
	body := `<script>parent.SYNTHETIC_RAW_CANARY='stolen';fetch('` + server.URL + `/exfil')</script><img src="` + server.URL + `/exfil"><p>Synthetic RAW content</p>`
	if err := f.pool.QueryRow(ctx, `INSERT INTO portal_http.email_message_ts(tenant_id,from_email,subject,email_date,parsed_data,extract_method) VALUES('portal_http','transaction@example.test','Synthetic login',clock_timestamp(),$1,'RAW') RETURNING id::text`, body).Scan(&rawID); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(stdin).Encode(map[string]string{"rawID": rawID}); err != nil {
		t.Fatal(err)
	}
	var output []string
	for scanner.Scan() {
		output = append(output, scanner.Text())
	}
	if err := command.Wait(); err != nil {
		t.Fatalf("browser security gate failed: %s", stderr.String())
	}
	if external.Load() != 0 {
		t.Fatal("RAW document loaded unsafe external resources")
	}
	if !strings.Contains(strings.Join(output, "\n"), "PASS browser") {
		t.Fatal("browser runner didn't report assertions complete")
	}
}

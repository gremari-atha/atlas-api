package portal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/portal"
	"atlas-api/internal/modules/tenant"
	"atlas-api/internal/testenv"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type portalFixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	router  http.Handler
	token   string
	handler *portal.Handler
	routes  *chi.Mux
}

func newPortalFixture(t *testing.T) *portalFixture {
	t.Helper()
	dbURL := testenv.DatabaseURL(t)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	sandbox := t.TempDir()
	if err := os.Symlink(filepath.Join(root, "migrations"), filepath.Join(sandbox, "migrations")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sandbox)
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM master.tenant WHERE id='portal_http'`); err != nil {
			t.Errorf("synthetic tenant cleanup: %v", err)
		}
		if _, err := pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS portal_http CASCADE`); err != nil {
			t.Errorf("synthetic schema cleanup: %v", err)
		}
		pool.Close()
	})
	if _, err := pool.Exec(context.Background(), `INSERT INTO master.tenant(id,secret) VALUES('portal_http','synthetic-tenant-only'); CREATE SCHEMA portal_http`); err != nil {
		t.Fatal(err)
	}
	if err := tenant.RunTenantMigrations(dbURL, "portal_http"); err != nil {
		t.Fatal(err)
	}
	// Keep real hypertables/policies installed, but do not let autonomous
	// Timescale jobs mutate their catalogs during this disposable schema's DDL
	// teardown. Portal worker tests run their own actual Asynq jobs explicitly.
	if _, err := pool.Exec(context.Background(), `SELECT alter_job(j.job_id,scheduled=>false)
		FROM timescaledb_information.jobs j
		WHERE j.hypertable_schema='portal_http' OR j.hypertable_name IN
		(SELECT materialization_hypertable_name FROM timescaledb_information.continuous_aggregates WHERE view_schema='portal_http')`); err != nil {
		t.Fatal(err)
	}
	handler, err := portal.NewHandler(pool, portal.Options{
		PublicOrigin:      "https://portal.example.test",
		CurrentKeyVersion: 1,
		Keys:              map[int][]byte{1: bytes.Repeat([]byte{42}, 32)},
	})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	handler.RegisterRoutes(router, middleware.NewAuthMiddleware(pool, "synthetic-superadmin"))
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"tenant_id": "portal_http", "role": "USER"}).SignedString([]byte("synthetic-tenant-only"))
	if err != nil {
		t.Fatal(err)
	}
	return &portalFixture{t: t, pool: pool, router: router, token: token, handler: handler, routes: router}
}

func (f *portalFixture) tenantRequest(method, body string, want int) map[string]any {
	f.t.Helper()
	req := httptest.NewRequest(method, "/portal", strings.NewReader(body))
	req.Header.Set("Authorization", "VC "+f.token)
	req.Header.Set("x-tenant-id", "portal_http")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	if w.Code != want {
		f.t.Fatalf("%s /portal: got%d want%d: %s", method, w.Code, want, w.Body.String())
	}
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		f.t.Fatal(err)
	}
	return result
}

func TestPortalConfigStartsDisabledAndMasksSecrets(t *testing.T) {
	f := newPortalFixture(t)
	result := f.tenantRequest("PUT", `{"slug":"Example-Shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","theme":"dark","api_key":"CANARY_API_PRIVATE","webhook_secret":"CANARY_WEBHOOK_PRIVATE","merchant_code":"fixture","revision":0}`, 200)
	data := result["data"].(map[string]any)
	if data["slug"] != "example-shop" || data["sales_enabled"] != false || data["revision"] != float64(1) {
		t.Fatalf("unexpected config: %v", data)
	}
	if data["api_key_configured"] != true || data["webhook_secret_configured"] != true {
		t.Fatal("configured secret flags missing")
	}
	for _, result := range []map[string]any{result, f.tenantRequest("GET", "", 200)} {
		encoded, _ := json.Marshal(result)
		if bytes.Contains(encoded, []byte("CANARY_")) || bytes.Contains(encoded, []byte("encrypted")) {
			t.Fatal("configuration response leaked secret material")
		}
	}
}

func TestPortalConfigColorThemeDefaultsValidatesAndPreserves(t *testing.T) {
	f := newPortalFixture(t)
	initial := f.tenantRequest("GET", "", 200)["data"].(map[string]any)
	if initial["color_theme"] != "ocean" {
		t.Fatalf("unconfigured color_theme: %v", initial["color_theme"])
	}
	created := f.tenantRequest("PUT", `{"slug":"theme-shop","brand_name":"Synthetic shop","color_theme":"indigo","revision":0}`, 200)["data"].(map[string]any)
	if created["color_theme"] != "indigo" {
		t.Fatalf("saved color_theme: %v", created["color_theme"])
	}
	preserved := f.tenantRequest("PUT", `{"slug":"theme-shop","brand_name":"Synthetic shop","revision":1}`, 200)["data"].(map[string]any)
	if preserved["color_theme"] != "indigo" {
		t.Fatalf("legacy PUT reset color_theme: %v", preserved["color_theme"])
	}
	f.tenantRequest("PUT", `{"slug":"theme-shop","brand_name":"Synthetic shop","color_theme":"neon","revision":2}`, 422)
	updated := f.tenantRequest("PUT", `{"slug":"theme-shop","brand_name":"Synthetic shop","color_theme":"rose","revision":2}`, 200)["data"].(map[string]any)
	if updated["color_theme"] != "rose" {
		t.Fatalf("updated color_theme: %v", updated["color_theme"])
	}
	req := httptest.NewRequest("GET", "/_portal-api/v1/portals/theme-shop/config", nil)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"color_theme":"rose"`) {
		t.Fatalf("public color_theme missing: %d %s", w.Code, w.Body.String())
	}
}

func TestPortalPublicDisabledConfigAndBrowserBootstrap(t *testing.T) {
	f := newPortalFixture(t)
	var beforeCount int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM master.portal_browser`).Scan(&beforeCount); err != nil {
		t.Fatal(err)
	}
	f.tenantRequest("PUT", `{"slug":"example-shop","brand_name":"Synthetic shop","revision":0}`, 200)
	request := func(method, path, origin string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/_portal-api/v1/portals/example-shop/"+path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		return w
	}
	w := request("GET", "config", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"sales_enabled":false`) {
		t.Fatalf("disabled portal must remain configured: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "api_key") || strings.Contains(w.Body.String(), "tenant_id") || strings.Contains(w.Body.String(), "merchant_code") {
		t.Fatal("public config exposed tenant/payment fields")
	}
	for _, origin := range []string{"", "https://hostile.example", "https://portal.example.test.evil"} {
		w = request("POST", "bootstrap", origin, nil)
		if w.Code != 403 || len(w.Result().Cookies()) != 0 {
			t.Fatalf("untrusted bootstrap accepted: %d", w.Code)
		}
	}
	w = request("POST", "bootstrap", "https://portal.example.test", nil)
	if w.Code != 200 {
		t.Fatalf("bootstrap failed: %d %s", w.Code, w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("bootstrap must initialize one cookie")
	}
	cookie := cookies[0]
	if cookie.Name != "__Host-atlas_portal_browser" || !cookie.HttpOnly || !cookie.Secure || cookie.Path != "/" || cookie.Domain != "" || cookie.SameSite != http.SameSiteLaxMode || cookie.MaxAge != 30*24*60*60 {
		t.Fatalf("unsafe cookie attributes: name=%s", cookie.Name)
	}
	if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), cookie.Value) {
		t.Fatal("bootstrap leaked/cached cookie")
	}
	var first map[string]any
	if json.Unmarshal(w.Body.Bytes(), &first) != nil {
		t.Fatal("invalid bootstrap JSON")
	}
	csrf := first["data"].(map[string]any)["csrf_token"]
	if csrf == nil || csrf == "" {
		t.Fatal("missing CSRF token")
	}
	w = request("POST", "bootstrap", "https://portal.example.test", cookie)
	if w.Code != 200 {
		t.Fatal("bootstrap resume failed")
	}
	var second map[string]any
	if json.Unmarshal(w.Body.Bytes(), &second) != nil {
		t.Fatal("invalid bootstrap JSON")
	}
	if second["data"].(map[string]any)["csrf_token"] != csrf {
		t.Fatal("bootstrap rotated valid browser identity")
	}
	var count int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM master.portal_browser`).Scan(&count); err != nil || count != beforeCount+1 {
		t.Fatalf("browser bootstrap created extra identity: %d %v", count, err)
	}
}

func TestPortalSlugRevisionActivationAndCiphertextIsolation(t *testing.T) {
	f := newPortalFixture(t)
	f.tenantRequest("PUT", `{"slug":"incomplete-shop","sales_enabled":true,"revision":0}`, 422)
	var count int
	if f.pool.QueryRow(context.Background(), `SELECT count(*) FROM master.portal_registry WHERE tenant_id='portal_http'`).Scan(&count) != nil || count != 0 {
		t.Fatal("failed initial activation left a registry/config behind")
	}
	f.tenantRequest("PUT", `{"slug":"example-shop","brand_name":"Synthetic","api_key":"CANARY_API_PRIVATE","webhook_secret":"CANARY_WEBHOOK_PRIVATE","merchant_code":"fixture","revision":0}`, 200)
	f.tenantRequest("PUT", `{"slug":"other-shop","revision":1}`, 409)
	if _, err := f.pool.Exec(context.Background(), `UPDATE master.portal_registry SET slug='different-shop' WHERE tenant_id='portal_http'`); err == nil {
		t.Fatal("database allowed permanent slug mutation")
	}
	f.tenantRequest("PUT", `{"slug":"example-shop","revision":0}`, 409)
	result := f.tenantRequest("PUT", `{"slug":"example-shop","brand_name":"Synthetic","whatsapp":"+628123456789","theme":"dark","sales_enabled":true,"api_key":"","webhook_secret":"","revision":1}`, 200)
	if result["data"].(map[string]any)["sales_enabled"] != true {
		t.Fatal("blank secrets must preserve saved values")
	}
	var encryptedAPI, encryptedWebhook string
	if err := f.pool.QueryRow(context.Background(), `SELECT api_key_encrypted,webhook_secret_encrypted FROM portal_http.portal_payment_config ORDER BY created_at DESC LIMIT 1`).Scan(&encryptedAPI, &encryptedWebhook); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(encryptedAPI, "CANARY_") || strings.Contains(encryptedWebhook, "CANARY_") || encryptedAPI == encryptedWebhook {
		t.Fatal("secrets must be independently encrypted at rest")
	}
	// Swapping ciphertext purposes must fail authentication, not produce flags
	// that imply corrupted integration configuration is usable.
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.portal_payment_config SET api_key_encrypted=webhook_secret_encrypted`); err != nil {
		t.Fatal(err)
	}
	f.tenantRequest("GET", "", 503)
}

func TestPortalConcurrentSlugCollisionRollsBackLoser(t *testing.T) {
	f := newPortalFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO master.tenant(id,secret) VALUES('portal_http_two','synthetic-two');CREATE SCHEMA portal_http_two`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(ctx, `DELETE FROM master.tenant WHERE id='portal_http_two';DROP SCHEMA IF EXISTS portal_http_two CASCADE`)
	})
	if err := tenant.RunTenantMigrations(testenv.DatabaseURL(t), "portal_http_two"); err != nil {
		t.Fatal(err)
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"tenant_id": "portal_http_two", "role": "USER"}).SignedString([]byte("synthetic-two"))
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	statuses := make(chan int, 2)
	var group sync.WaitGroup
	for _, auth := range []struct{ tenant, token string }{{"portal_http", f.token}, {"portal_http_two", token}} {
		group.Add(1)
		go func(tenant, token string) {
			defer group.Done()
			<-start
			req := httptest.NewRequest("PUT", "/portal", strings.NewReader(`{"slug":"one-permanent-slug","revision":0}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "VC "+token)
			req.Header.Set("x-tenant-id", tenant)
			w := httptest.NewRecorder()
			f.router.ServeHTTP(w, req)
			statuses <- w.Code
		}(auth.tenant, auth.token)
	}
	close(start)
	group.Wait()
	close(statuses)
	counts := map[int]int{}
	for code := range statuses {
		counts[code]++
	}
	if counts[200] != 1 || counts[409] != 1 {
		t.Fatalf("slug race must have exactly one winner: %v", counts)
	}
	var configCount int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_config)+(SELECT count(*) FROM portal_http_two.portal_config)`).Scan(&configCount); err != nil || configCount != 1 {
		t.Fatalf("half-configured slug loser: count=%d err=%v", configCount, err)
	}
	// Tenant credentials cannot select another schema through its header.
	req := httptest.NewRequest("GET", "/portal", nil)
	req.Header.Set("Authorization", "VC "+f.token)
	req.Header.Set("x-tenant-id", "portal_http_two")
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatal("cross-tenant configuration header was accepted")
	}
}

func TestPortalUnknownRoutesAndHostileOriginNeverInheritCORS(t *testing.T) {
	f := newPortalFixture(t)
	f.tenantRequest("PUT", `{"slug":"example-shop","revision":0}`, 200)
	for _, tc := range []struct {
		method, path, origin string
		want                 int
	}{
		{"GET", "/_portal-api/v1/portals/unknown/config", "", 404},
		{"GET", "/_portal-api/unknown", "", 404},
		{"GET", "/_portal-api/v1/portals/example-shop/config", "https://hostile.example", 403},
		{"OPTIONS", "/_portal-api/v1/portals/example-shop/bootstrap", "https://hostile.example", 403},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		// Simulate a legacy middleware that has already reflected an Origin.
		w.Header().Set("Access-Control-Allow-Origin", tc.origin)
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		f.router.ServeHTTP(w, req)
		if w.Code != tc.want || !strings.Contains(w.Header().Get("Content-Type"), "application/json") || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Credentials") != "" || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("unsafe portal route: %s status%d headers%v", tc.path, w.Code, w.Header())
		}
	}
}

func TestPortalKeyRotationKeepsOldVersionReadable(t *testing.T) {
	f := newPortalFixture(t)
	f.tenantRequest("PUT", `{"slug":"rotating-shop","api_key":"CANARY_API_PRIVATE","webhook_secret":"CANARY_WEBHOOK_PRIVATE","merchant_code":"fixture","revision":0}`, 200)
	rotated, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 2, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32), 2: bytes.Repeat([]byte{43}, 32)}})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	rotated.RegisterRoutes(router, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	f.router = router
	f.tenantRequest("GET", "", 200)
	f.tenantRequest("PUT", `{"slug":"rotating-shop","revision":1}`, 200)
	var versions int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(DISTINCT key_version) FROM portal_http.portal_payment_config`).Scan(&versions); err != nil || versions != 2 {
		t.Fatal("rotation lost immutable payment configuration")
	}
	missingOld, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 3, Keys: map[int][]byte{3: bytes.Repeat([]byte{44}, 32)}})
	if err != nil {
		t.Fatal(err)
	}
	router = chi.NewRouter()
	missingOld.RegisterRoutes(router, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	f.router = router
	f.tenantRequest("GET", "", 503)
}

func TestPortalBrowserCSRFAndOriginAreNotLegacyAuthFallbacks(t *testing.T) {
	f := newPortalFixture(t)
	f.tenantRequest("PUT", `{"slug":"example-shop","revision":0}`, 200)
	// Protected sentinel belongs only to this test router, not production build.
	f.routes.With(f.handler.Browser).Post("/browser-sentinel", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	req := httptest.NewRequest("POST", "/_portal-api/v1/portals/example-shop/bootstrap", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://portal.example.test")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal("bootstrap failed")
	}
	cookie := w.Result().Cookies()[0]
	var bootstrap struct {
		Data struct {
			CSRF string `json:"csrf_token"`
		} `json:"data"`
	}
	if json.Unmarshal(w.Body.Bytes(), &bootstrap) != nil {
		t.Fatal("bad bootstrap")
	}
	for _, tc := range []struct {
		origin, csrf string
		cookie       bool
		want         int
	}{
		{"https://portal.example.test", bootstrap.Data.CSRF, true, 204},
		{"https://portal.example.test", "", true, 403},
		{"https://portal.example.test", "forged", true, 403},
		{"https://evil.example", bootstrap.Data.CSRF, true, 403},
		{"", bootstrap.Data.CSRF, true, 403},
		{"https://portal.example.test", bootstrap.Data.CSRF, false, 401},
	} {
		req := httptest.NewRequest("POST", "/browser-sentinel", nil)
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("X-CSRF-Token", tc.csrf)
		req.Header.Set("Authorization", "VC "+f.token)
		req.Header.Set("x-tenant-id", "portal_http")
		if tc.cookie {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("browser guard got%d want%d", w.Code, tc.want)
		}
	}
	// Even a correctly signed CSRF proof cannot resurrect an expired browser.
	if _, err := f.pool.Exec(context.Background(), `UPDATE master.portal_browser SET expires_at=NOW()-INTERVAL '1 second'`); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("POST", "/browser-sentinel", nil)
	req.AddCookie(cookie)
	req.Header.Set("Origin", "https://portal.example.test")
	req.Header.Set("X-CSRF-Token", bootstrap.Data.CSRF)
	w = httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatal("expired browser was accepted")
	}
}

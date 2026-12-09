package portal_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/catalog"
	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/modules/portal"
	"atlas-api/internal/testnotipay"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func checkoutRedis(t *testing.T) *redis.Client {
	t.Helper()
	raw := os.Getenv("TEST_REDIS_URL")
	u, err := url.Parse(raw)
	if raw == "" || err != nil || u.Hostname() != "127.0.0.1" || u.Path != "/15" {
		t.Fatal("explicit disposable TEST_REDIS_URL required")
	}
	port, _ := strconv.Atoi(u.Port())
	if port < 1024 || port == 6379 {
		t.Fatal("Redis must be disposable high-port loopback")
	}
	options, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal("invalid disposable Redis URL")
	}
	client := redis.NewClient(options)
	t.Cleanup(func() { client.Close() })
	return client
}

func TestCheckoutLimiterAtomicBrowserAndIPWindows(t *testing.T) {
	client := checkoutRedis(t)
	limiter := checkout.NewLimiter(client, 5, 20)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	portal, browser := uuid.New(), uuid.New()
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Go(func() {
			if limiter.Allow(ctx, portal, browser, "192.0.2.1", uuid.New()) == nil {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 5 {
		t.Fatalf("concurrent browser window accepted%d want5", accepted.Load())
	}
	for i := 0; i < 15; i++ {
		if err := limiter.Allow(ctx, portal, uuid.New(), "192.0.2.1", uuid.New()); err != nil {
			t.Fatalf("IP limit early at%d: %v", i, err)
		}
	}
	if err := limiter.Allow(ctx, portal, uuid.New(), "192.0.2.1", uuid.New()); err == nil {
		t.Fatal("twenty-first IP payment allowed")
	}
	if err := limiter.Allow(ctx, uuid.New(), browser, "192.0.2.1", uuid.New()); err != nil {
		t.Fatal("portal limit crossed tenant scope")
	}
	closed := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 50 * time.Millisecond, MaxRetries: -1})
	defer closed.Close()
	if err := checkout.NewLimiter(closed, 5, 20).Allow(ctx, portal, uuid.New(), "192.0.2.2", uuid.New()); err == nil {
		t.Fatal("limiter failure allowed new payment")
	}
}

func TestCheckoutIntentQuoteReservationAndDisabledIdempotentResume(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	ctx := context.Background()
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
	quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	var portalID uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT portal_id FROM portal_http.portal_config`).Scan(&portalID); err != nil {
		t.Fatal(err)
	}
	scope := checkout.Scope{Tenant: "portal_http", PortalID: portalID, BrowserID: uuid.New()}
	store := checkout.NewStore(f.pool, checkout.NewLimiter(client, 5, 20))
	input := checkout.Input{ListingID: 1, CustomerName: "Synthetic Buyer", QuoteHash: quote.Hash}
	input.QuoteHash = hex.EncodeToString(make([]byte, 32))
	if _, _, err := store.Prepare(ctx, scope, input, uuid.New().String(), "192.0.2.1"); err == nil {
		t.Fatal("changed quote accepted")
	}
	var count int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_checkout)+(SELECT count(*) FROM portal_http.portal_reservation)`).Scan(&count); err != nil || count != 0 {
		t.Fatal("changed quote created intent or hold")
	}
	input.QuoteHash = quote.Hash
	key := uuid.New().String()
	intent, existing, err := store.Prepare(ctx, scope, input, key, "192.0.2.1")
	if err != nil || existing || intent.ID == uuid.Nil {
		t.Fatalf("new checkout %v", err)
	}
	if intent.PaymentState != "creating" || intent.SupportReference == "" {
		t.Fatal("intent not durable creating state")
	}
	f.tenantRequest("PUT", `{"revision":2,"slug":"capacity-shop","sales_enabled":false}`, 200)
	resumed, existing, err := store.Prepare(ctx, scope, input, key, "192.0.2.1")
	if err != nil || !existing || resumed.ID != intent.ID {
		t.Fatalf("disabled same-intent resume %v", err)
	}
	f.request("PATCH", "/platform-product/1", `{"portal":{"active":false,"revision":1}}`, 200)
	resumed, existing, err = checkout.NewReadOnlyStore(f.pool).Prepare(ctx, scope, input, key, "")
	if err != nil || !existing || resumed.ID != intent.ID {
		t.Fatalf("hidden listing/provider missing blocked resume: %v", err)
	}
	input.CustomerName = "Different buyer"
	if _, _, err := store.Prepare(ctx, scope, input, key, "192.0.2.1"); !errors.Is(err, checkout.ErrIdempotencyConflict) {
		t.Fatalf("changed intent key accepted: %v", err)
	}
	var held, links int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_reservation WHERE state='held'),(SELECT count(*) FROM portal_http.portal_browser_link)`).Scan(&held, &links); err != nil || held != 1 || links != 1 {
		t.Fatal("intent/hold/buyer-link not atomic")
	}
}

func TestCheckoutLostProviderResponseKeepsHoldAndRetriesSavedIntent(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	client := checkoutRedis(t)
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
	quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	var portalID uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT portal_id FROM portal_http.portal_config`).Scan(&portalID); err != nil {
		t.Fatal(err)
	}
	scope := checkout.Scope{Tenant: "portal_http", PortalID: portalID, BrowserID: uuid.New()}
	store := checkout.NewStore(f.pool, checkout.NewLimiter(client, 5, 20))
	intent, _, err := store.Prepare(ctx, scope, checkout.Input{ListingID: 1, CustomerName: "Synthetic", QuoteHash: quote.Hash}, uuid.New().String(), "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	var key, body string
	calls := 0
	created := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var raw json.RawMessage
		if json.NewDecoder(r.Body).Decode(&raw) != nil {
			t.Error("invalid provider intent")
			return
		}
		if calls == 1 {
			key = r.Header.Get("Idempotency-Key")
			body = string(raw)
			created++
		} else if key != r.Header.Get("Idempotency-Key") || body != string(raw) {
			t.Error("changed saved provider intent")
			w.WriteHeader(409)
			return
		}
		if calls == 1 {
			w.WriteHeader(503)
			return
		}
		var saved struct {
			Merchant, Mode string
			Amount         int64
			Reference      string `json:"reference_id"`
		}
		json.Unmarshal(raw, &saved)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(testnotipay.Representation(checkout.Payment{OrderID: testnotipay.Order(saved.Reference), ID: "synthetic-paid", Kind: "payment", MerchantCode: "fixture", MerchantName: "Synthetic", Mode: "qris_payload", Reference: saved.Reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "synthetic-qris", Status: "pending", StatusVersion: 1, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Minute), CheckingEndsAt: time.Now().UTC().Add(2 * time.Minute)}))
	}))
	defer server.Close()
	provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	processor := checkout.NewProcessor(f.pool, provider, func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic-api", nil })
	if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	var state string
	var held int
	if err := f.pool.QueryRow(ctx, `SELECT payment_state,(SELECT count(*) FROM portal_http.portal_reservation WHERE state='held') FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&state, &held); err != nil || state != "creation_unknown" || held != 1 {
		t.Fatal("lost response released hold or claimed no payment")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET next_action_at=NOW() WHERE id=$1`, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	var total int64
	if err := f.pool.QueryRow(ctx, `SELECT payment_state,total FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&state, &total); err != nil || state != "pending" || total != 7037 || created != 1 || calls != 2 {
		t.Fatalf("same intent recovery state%s total%d create%d calls%d err%v", state, total, created, calls, err)
	}
}

func TestCheckoutBrowserHTTPPaymentOwnershipAndDeadlineProjection(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
	f.request("POST", "/promo", `{"code":"SAVE15","discount_type":"percent","discount_value":15}`, 201)
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var input struct {
			Reference string `json:"reference_id"`
			Amount    int64  `json:"amount"`
		}
		json.NewDecoder(r.Body).Decode(&input)
		if input.Amount != 5900 || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("checkout didn't use secret/principal snapshot")
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(testnotipay.Representation(checkout.Payment{OrderID: testnotipay.Order(input.Reference), ID: "synthetic-http-payment", Kind: "payment", MerchantCode: "fixture", MerchantName: "Synthetic merchant", Mode: "qris_payload", Reference: input.Reference, Amount: 5900, UniqueCode: 37, Total: 5937, QRISPayload: "synthetic-http-qr", Status: "pending", StatusVersion: 1, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Minute), CheckingEndsAt: time.Now().UTC().Add(2 * time.Minute)}))
	}))
	defer server.Close()
	handler, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, CheckoutRedis: client, NotipayOrigin: server.URL, NotipayTransport: server.Client().Transport})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	handler.RegisterRoutes(router, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	var cookie *http.Cookie
	csrf := ""
	call := func(method, path, body, key string, want int) map[string]any {
		t.Helper()
		r := httptest.NewRequest(method, "/_portal-api/v1/portals/capacity-shop"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://portal.example.test")
		r.Header.Set("X-CSRF-Token", csrf)
		r.Header.Set("Idempotency-Key", key)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got%d want%d: %s", method, path, w.Code, want, w.Body.String())
		}
		for _, value := range w.Result().Cookies() {
			cookie = value
		}
		var result map[string]any
		if json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal("invalid checkout JSON")
		}
		return result
	}
	csrf = call("POST", "/bootstrap", `{}`, "", 200)["data"].(map[string]any)["csrf_token"].(string)
	quote := call("POST", "/quote", `{"listing_id":"1","promo_code":"SAVE15"}`, "", 200)["data"].(map[string]any)
	body := `{"listing_id":"1","customer_name":"Synthetic","promo_code":"save15","quote_hash":"` + quote["quote_hash"].(string) + `"}`
	key := uuid.New().String()
	created := call("POST", "/checkouts", body, key, 201)["data"].(map[string]any)
	id := created["id"].(string)
	if created["total"] != float64(5937) || created["qris_payload"] != "synthetic-http-qr" || created["ap_id"] != nil {
		t.Fatalf("unsafe payment projection: %v", created)
	}
	if !strings.HasSuffix(created["server_time"].(string), "Z") || !strings.HasSuffix(created["expires_at"].(string), "Z") {
		t.Fatal("checkout server/deadline projection must be UTC")
	}
	call("POST", "/checkouts", body, key, 200)
	if calls != 1 {
		t.Fatal("browser poll/retry fanned out provider request")
	}
	call("GET", "/checkouts/active", "", "", 200)
	// All new mutations must pass existing browser security before reserving.
	savedCSRF := csrf
	csrf = ""
	call("POST", "/checkouts", body, uuid.New().String(), 403)
	csrf = savedCSRF
	conflict := call("POST", "/checkouts", strings.Replace(body, "Synthetic", "Different", 1), key, 409)
	if conflict["error"].(map[string]any)["support_reference"] != created["support_reference"] {
		t.Fatal("saved checkout conflict missing safe support reference")
	}
	call("POST", "/checkouts", body, uuid.New().String(), 409)
	for _, origin := range []string{"", "https://hostile.example.test"} {
		r := httptest.NewRequest("POST", "/_portal-api/v1/portals/capacity-shop/checkouts", strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", csrf)
		r.Header.Set("Idempotency-Key", uuid.New().String())
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal("checkout accepted missing/hostile Origin")
		}
	}
	call("POST", "/checkouts", `{"listing_id":"1","customer_name":"Synthetic","quote_hash":"x","tenant_id":"foreign"}`, uuid.New().String(), 400)
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.portal_checkout SET expires_at=NOW()-INTERVAL '1 second' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	status := call("GET", "/checkouts/"+id, "", "", 200)["data"].(map[string]any)
	if status["qris_payload"] != nil || status["payment_phase"] != "verifying" {
		t.Fatal("expired QR remained visible")
	}
	cookie = nil
	csrf = call("POST", "/bootstrap", `{}`, "", 200)["data"].(map[string]any)["csrf_token"].(string)
	call("GET", "/checkouts/"+id, "", "", 404)
	call("GET", "/checkouts/active", "", "", 200)
	if calls != 1 {
		t.Fatal("status read contacted provider")
	}
}

func TestCheckoutNoProviderRejectsNewIntentButKeepsExistingResume(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	ctx := context.Background()
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
	quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, CheckoutRedis: client})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	handler.RegisterRoutes(router, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	bootstrap := httptest.NewRequest("POST", "/_portal-api/v1/portals/capacity-shop/bootstrap", strings.NewReader(`{}`))
	bootstrap.Header.Set("Origin", "https://portal.example.test")
	bootstrap.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, bootstrap)
	var session struct {
		Data struct {
			CSRF string `json:"csrf_token"`
		}
	}
	if json.Unmarshal(w.Body.Bytes(), &session) != nil || w.Code != 200 {
		t.Fatal("bootstrap failed")
	}
	cookie := w.Result().Cookies()[0]
	body := `{"listing_id":"1","customer_name":"Synthetic","quote_hash":"` + quote.Hash + `"}`
	r := httptest.NewRequest("POST", "/_portal-api/v1/portals/capacity-shop/checkouts", strings.NewReader(body))
	r.Header.Set("Origin", "https://portal.example.test")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CSRF-Token", session.Data.CSRF)
	r.Header.Set("Idempotency-Key", uuid.New().String())
	r.AddCookie(cookie)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatalf("no provider accepted new intent: code%d %s", w.Code, w.Body.String())
	}
	var count int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_checkout`).Scan(&count); err != nil || count != 0 {
		t.Fatal("no provider still reserved capacity")
	}
}

func TestCheckoutTrustedProxyLimitsIgnoreForgedForwarding(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.account_profile SET max_user=20`); err != nil {
		t.Fatal(err)
	}
	quote, err := catalog.NewStore(f.pool).Quote(context.Background(), "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer server.Close()
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, CheckoutRedis: client, NotipayOrigin: server.URL, NotipayTransport: server.Client().Transport, CheckoutBrowserLimit: 2, CheckoutIPLimit: 1, TrustedProxyCIDRs: []string{"10.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	h.RegisterRoutes(router, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	for _, test := range []struct {
		peer, xff string
		status    int
	}{
		{"192.0.2.1:90", "198.51.100.1", 201},
		{"192.0.2.1:90", "198.51.100.2", 429}, // direct caller cannot evade peer cap.
		{"10.0.0.1:90", "203.0.113.1", 201},
		{"10.0.0.1:90", "198.51.100.9, 203.0.113.1", 429}, // forged leftmost is ignored.
		{"10.0.0.1:90", "203.0.113.2, 10.0.0.2", 201},
	} {
		r := httptest.NewRequest("POST", "/_portal-api/v1/portals/capacity-shop/bootstrap", strings.NewReader(`{}`))
		r.Header.Set("Origin", "https://portal.example.test")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		var session struct {
			Data struct {
				CSRF string `json:"csrf_token"`
			}
		}
		json.Unmarshal(w.Body.Bytes(), &session)
		r = httptest.NewRequest("POST", "/_portal-api/v1/portals/capacity-shop/checkouts", strings.NewReader(`{"listing_id":"1","customer_name":"Synthetic","quote_hash":"`+quote.Hash+`"}`))
		r.RemoteAddr = test.peer
		r.Header.Set("X-Forwarded-For", test.xff)
		r.Header.Set("Origin", "https://portal.example.test")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", session.Data.CSRF)
		r.Header.Set("Idempotency-Key", uuid.New().String())
		r.AddCookie(w.Result().Cookies()[0])
		w = httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != test.status {
			t.Fatalf("peer%s xff%s got%d want%d %s", test.peer, test.xff, w.Code, test.status, w.Body.String())
		}
	}
}

func prepareCheckout(t *testing.T, f *catalogFixture, client *redis.Client) (*checkout.Store, checkout.Scope, checkout.Intent) {
	t.Helper()
	ctx := context.Background()
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
	quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	var portalID uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT portal_id FROM portal_http.portal_config`).Scan(&portalID); err != nil {
		t.Fatal(err)
	}
	scope := checkout.Scope{Tenant: "portal_http", PortalID: portalID, BrowserID: uuid.New()}
	store := checkout.NewStore(f.pool, checkout.NewLimiter(client, 5, 20))
	intent, _, err := store.Prepare(ctx, scope, checkout.Input{ListingID: 1, CustomerName: "Synthetic", QuoteHash: quote.Hash}, uuid.New().String(), "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	return store, scope, intent
}

func TestCheckoutLateReadFailureCannotDelayConfirmedSuccess(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var payment checkout.Payment
	now := time.Now().UTC().Truncate(time.Microsecond)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(503)
			w.Write([]byte(`{"status_code":"503","atlas":{"error_code":"database_unavailable"}}`))
			return
		}
		var request struct {
			Reference string `json:"reference_id"`
		}
		json.NewDecoder(r.Body).Decode(&request)
		payment = checkout.Payment{OrderID: testnotipay.Order(request.Reference), ID: "synthetic-race", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: request.Reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "pending", StatusVersion: 1, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(testnotipay.Representation(payment))
	}))
	defer server.Close()
	provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	processor := checkout.NewProcessor(f.pool, provider, func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic", nil })
	if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET next_action_at=NOW() WHERE id=$1`, intent.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- processor.Process(ctx, "portal_http", intent.ID) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider read did not start")
	}
	// CP07 event-ingress seam writes an authenticated terminal state while HTTP
	// is in flight. Its signature validation is tested by CP07, not bypassed in app.
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET payment_state='succeeded',payment_version=3,next_action_at=NOW() WHERE id=$1`, intent.ID); err != nil {
		t.Fatal(err)
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "succeeded" || view.QRISPayload != nil {
		t.Fatalf("late failure regressed confirmed payment %v", err)
	}
	var immediate bool
	var lastError *string
	if err := f.pool.QueryRow(ctx, `SELECT next_action_at<=NOW(),last_error_code FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&immediate, &lastError); err != nil || !immediate || lastError != nil {
		t.Fatalf("late failure delayed fulfillment or replaced terminal diagnostics: due%v error%v db%v", immediate, lastError, err)
	}
}

func TestCheckoutConcurrentIntentAndLastSlot(t *testing.T) {
	for _, sameBrowser := range []bool{true, false} {
		t.Run(fmt.Sprintf("same_browser_%v", sameBrowser), func(t *testing.T) {
			f := newCapacityFixture(t)
			client := checkoutRedis(t)
			ctx := context.Background()
			f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
			if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=1`); err != nil {
				t.Fatal(err)
			}
			quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
			if err != nil {
				t.Fatal(err)
			}
			var portalID uuid.UUID
			if err := f.pool.QueryRow(ctx, `SELECT portal_id FROM portal_http.portal_config`).Scan(&portalID); err != nil {
				t.Fatal(err)
			}
			store := checkout.NewStore(f.pool, checkout.NewLimiter(client, 5, 20))
			input := checkout.Input{ListingID: 1, CustomerName: "Synthetic", QuoteHash: quote.Hash}
			scope := checkout.Scope{Tenant: "portal_http", PortalID: portalID, BrowserID: uuid.New()}
			key := uuid.New().String()
			type result struct {
				intent   checkout.Intent
				existing bool
				err      error
			}
			results := make(chan result, 2)
			start := make(chan struct{})
			for i := 0; i < 2; i++ {
				workerScope, workerKey := scope, key
				if i == 1 && !sameBrowser {
					workerScope.BrowserID = uuid.New()
					workerKey = uuid.New().String()
				}
				go func() {
					<-start
					intent, existing, err := store.Prepare(ctx, workerScope, input, workerKey, "192.0.2.1")
					results <- result{intent, existing, err}
				}()
			}
			close(start)
			a, b := <-results, <-results
			if sameBrowser {
				if a.err != nil || b.err != nil || a.intent.ID != b.intent.ID || a.existing == b.existing {
					t.Fatalf("doubleclick created different intent: %+v %+v", a, b)
				}
			} else {
				if (a.err == nil) == (b.err == nil) || (a.err != nil && !errors.Is(a.err, checkout.ErrOutOfStock)) || (b.err != nil && !errors.Is(b.err, checkout.ErrOutOfStock)) {
					t.Fatalf("last slot race: %v/%v", a.err, b.err)
				}
			}
			var count int
			if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_checkout`).Scan(&count); err != nil || count != 1 {
				t.Fatal("race persisted multiple intents")
			}
			if sameBrowser {
				if _, _, err := store.Prepare(ctx, scope, input, uuid.New().String(), "192.0.2.1"); !errors.Is(err, checkout.ErrActiveCheckout) {
					t.Fatalf("second active browser intent allowed: %v", err)
				}
			}
		})
	}
}

func TestCheckoutProviderRejectionOnlyReleasesProvenFirstAttempt(t *testing.T) {
	for _, firstUnknown := range []bool{false, true} {
		t.Run(fmt.Sprintf("prior_unknown_%v", firstUnknown), func(t *testing.T) {
			f := newCapacityFixture(t)
			client := checkoutRedis(t)
			store, scope, intent := prepareCheckout(t, f, client)
			ctx := context.Background()
			calls := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				if firstUnknown && calls == 1 {
					w.WriteHeader(503)
					w.Write([]byte(`{"status_code":"503","atlas":{"error_code":"database_unavailable"}}`))
					return
				}
				w.WriteHeader(409)
				w.Write([]byte(`{"status_code":"409","atlas":{"error_code":"insufficient_credit"}}`))
			}))
			defer server.Close()
			provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			processor := checkout.NewProcessor(f.pool, provider, func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic", nil })
			if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
				t.Fatal(err)
			}
			if firstUnknown {
				if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET next_action_at=NOW() WHERE id=$1`, intent.ID); err != nil {
					t.Fatal(err)
				}
				if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
			}
			view, err := store.Read(ctx, scope, intent.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantState, wantReserved := "creation_failed", float64(0)
			if firstUnknown {
				wantState, wantReserved = "creation_unknown", 1
			}
			if view.PaymentState != wantState {
				t.Fatalf("state%s want%s", view.PaymentState, wantState)
			}
			profile := f.request("GET", "/account-profile/1", "", 200)
			if profile["reserved_count"] != wantReserved {
				t.Fatal("unknown was released or definite first rejection still held")
			}
		})
	}
}

func TestCheckoutRedisOutageRollsBackNewIntentAndKeepsResume(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=2`); err != nil {
		t.Fatal(err)
	}
	quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.ID != intent.ID {
		t.Fatalf("Redis outage blocked DB status %v", err)
	}
	other := scope
	other.BrowserID = uuid.New()
	if _, _, err := store.Prepare(ctx, other, checkout.Input{ListingID: 1, CustomerName: "Synthetic", QuoteHash: quote.Hash}, uuid.New().String(), "192.0.2.2"); !errors.Is(err, checkout.ErrLimiterUnavailable) {
		t.Fatalf("Redis outage allowed new intent: %v", err)
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["reserved_count"] != float64(1) {
		t.Fatal("Redis failure did not roll back new hold")
	}
	var count int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_checkout`).Scan(&count); err != nil || count != 1 {
		t.Fatal("Redis failure committed new checkout")
	}
}

func TestCheckoutDeadlineDoesNotProveExpiredPayment(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET payment_state='verifying',notipay_id='synthetic-deadline',unique_code=37,total=7037,qris_payload='must-hide',expires_at=NOW()-INTERVAL '2 minutes',checking_ends_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, intent.ID); err != nil {
		t.Fatal(err)
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentPhase != "unknown" || view.PaymentState != "verifying" || view.QRISPayload != nil {
		t.Fatalf("deadline claimed definite payment result: %+v %v", view, err)
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["reserved_count"] != float64(1) {
		t.Fatal("deadline released unresolved reservation")
	}
}

func TestCheckoutPaymentSnapshotAndMonotonicStatus(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	var reference string
	if err := f.pool.QueryRow(ctx, `SELECT notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	payment := checkout.Payment{OrderID: testnotipay.Order(reference), ID: "synthetic-status", Kind: "payment", MerchantCode: "fixture", MerchantName: "Synthetic", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "original-qr", Status: "pending", StatusVersion: 1, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	replies := make(chan checkout.Payment, 1)
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(testnotipay.Representation(<-replies))
	}))
	defer server.Close()
	provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	processor := checkout.NewProcessor(f.pool, provider, func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic", nil })
	process := func(reply checkout.Payment) checkout.View {
		t.Helper()
		replies <- reply
		if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET next_action_at=NOW() WHERE id=$1`, intent.ID); err != nil {
			t.Fatal(err)
		}
		if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
			t.Fatal(err)
		}
		view, err := store.Read(ctx, scope, intent.ID)
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	process(payment)
	changed := payment
	changed.StatusVersion = 2
	changed.QRISPayload = "changed-qr"
	view := process(changed)
	if view.QRISPayload == nil || *view.QRISPayload != "original-qr" {
		t.Fatal("provider read replaced immutable QR snapshot")
	}
	payment.Status = "verifying"
	payment.StatusVersion = 2
	if view := process(payment); view.PaymentState != "verifying" || view.QRISPayload != nil {
		t.Fatal("verifying projection wrong")
	}
	old := payment
	old.Status = "pending"
	old.StatusVersion = 1
	if view := process(old); view.PaymentState != "verifying" {
		t.Fatal("old provider version regressed status")
	}
	old.StatusVersion = 3
	if view := process(old); view.PaymentState != "verifying" {
		t.Fatal("newer version allowed invalid transition")
	}
	payment.Status = "success"
	payment.StatusVersion = 3
	if view := process(payment); view.PaymentState != "succeeded" || view.Total == nil || *view.Total != 7037 || view.APID != nil {
		t.Fatal("success was not separate from fulfillment")
	}
	if err := processor.Process(ctx, "portal_http", intent.ID); err != nil || calls != 6 {
		t.Fatal("terminal payment contacted provider")
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["reserved_count"] != float64(1) {
		t.Fatal("payment success consumed reservation before fulfillment")
	}
}

func TestCheckoutAPIKeyRotationRetainsSavedMerchantAndIntent(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	ctx := context.Background()
	calls := 0
	var firstBody, firstKey string
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
	quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			firstBody, firstKey = string(raw), r.Header.Get("Idempotency-Key")
			w.WriteHeader(503)
			w.Write([]byte(`{"status_code":"503","atlas":{"error_code":"database_unavailable"}}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer synthetic-rotated" {
			t.Error("active payment did not follow same-integration API rotation")
			w.WriteHeader(401)
			w.Write([]byte(`{"status_code":"401","atlas":{"error_code":"unauthenticated"}}`))
			return
		}
		if firstBody != string(raw) || firstKey != r.Header.Get("Idempotency-Key") {
			t.Error("credential rotation changed immutable intent")
		}
		var saved struct {
			Reference string `json:"reference_id"`
		}
		json.Unmarshal(raw, &saved)
		now := time.Now().UTC()
		json.NewEncoder(w).Encode(testnotipay.Representation(checkout.Payment{OrderID: testnotipay.Order(saved.Reference), ID: "synthetic-rotation", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: saved.Reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "pending", StatusVersion: 1, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}))
	}))
	defer server.Close()
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, CheckoutRedis: client, NotipayOrigin: server.URL, NotipayTransport: server.Client().Transport})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	h.RegisterRoutes(router, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	var cookie *http.Cookie
	csrf := ""
	call := func(path, body, key string, want int) map[string]any {
		t.Helper()
		r := httptest.NewRequest("POST", "/_portal-api/v1/portals/capacity-shop"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://portal.example.test")
		r.Header.Set("X-CSRF-Token", csrf)
		r.Header.Set("Idempotency-Key", key)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("rotation checkout code%d want%d %s", w.Code, want, w.Body.String())
		}
		for _, v := range w.Result().Cookies() {
			cookie = v
		}
		var result map[string]any
		json.Unmarshal(w.Body.Bytes(), &result)
		return result["data"].(map[string]any)
	}
	csrf = call("/bootstrap", `{}`, "", 200)["csrf_token"].(string)
	key := uuid.New().String()
	body := `{"listing_id":"1","customer_name":"Synthetic","quote_hash":"` + quote.Hash + `"}`
	created := call("/checkouts", body, key, 201)
	id := created["id"].(string)
	f.tenantRequest("PUT", `{"revision":2,"slug":"capacity-shop","sales_enabled":false,"api_key":"synthetic-rotated"}`, 200)
	// Switching current integration again must not revive its revoked first key
	// or send the new account's credentials with an old merchant's saved intent.
	f.tenantRequest("PUT", `{"revision":3,"slug":"capacity-shop","sales_enabled":false,"api_key":"synthetic-other-account","webhook_secret":"synthetic-other-secret","merchant_code":"other-merchant","new_integration":true}`, 200)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET next_action_at=NOW() WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	resumed := call("/checkouts", body, key, 200)
	if resumed["payment_state"] != "pending" || calls != 2 {
		t.Fatalf("rotation broke existing checkout %v", resumed["payment_state"])
	}
}

func TestCheckoutDisabledIncompleteConfigIsSalesDisabled(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	ctx := context.Background()
	var portalID uuid.UUID
	if err := f.pool.QueryRow(ctx, `UPDATE portal_http.portal_config SET current_payment_config_id=NULL RETURNING portal_id`).Scan(&portalID); err != nil {
		t.Fatal(err)
	}
	store := checkout.NewStore(f.pool, checkout.NewLimiter(client, 5, 20))
	_, _, err := store.Prepare(ctx, checkout.Scope{Tenant: "portal_http", PortalID: portalID, BrowserID: uuid.New()}, checkout.Input{ListingID: 1, CustomerName: "Synthetic", QuoteHash: strings.Repeat("0", 64)}, uuid.New().String(), "192.0.2.1")
	if !errors.Is(err, checkout.ErrSalesDisabled) {
		t.Fatalf("incomplete disabled portal not mapped to sales_disabled: %v", err)
	}
}

func TestCheckoutTimeoutBeforeOrAfterProviderCommitRecoversOnePayment(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed_%v", committed), func(t *testing.T) {
			f := newCapacityFixture(t)
			client := checkoutRedis(t)
			store, scope, intent := prepareCheckout(t, f, client)
			ctx := context.Background()
			var mu sync.Mutex
			calls, creates := 0, 0
			var savedKey, savedBody string
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			now := time.Now().UTC().Truncate(time.Microsecond)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				calls++
				call := calls
				if call == 1 {
					savedKey, savedBody = r.Header.Get("Idempotency-Key"), string(raw)
					if committed {
						creates++
					}
				} else {
					if r.Header.Get("Idempotency-Key") != savedKey || string(raw) != savedBody {
						t.Error("timeout recovery changed intent")
					}
					if creates == 0 {
						creates++
					}
				}
				mu.Unlock()
				if call == 1 {
					<-release
					return
				}
				var request struct {
					Reference string `json:"reference_id"`
				}
				json.Unmarshal(raw, &request)
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(testnotipay.Representation(checkout.Payment{OrderID: testnotipay.Order(request.Reference), ID: "synthetic-timeout", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: request.Reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "pending", StatusVersion: 1, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}))
			}))
			defer server.Close()
			defer unblock()
			provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			credential := func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic", nil }
			processor := checkout.NewProcessor(f.pool, provider, credential)
			attempt, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			_ = processor.Process(attempt, "portal_http", intent.ID)
			unblock()
			profile := f.request("GET", "/account-profile/1", "", 200)
			if profile["reserved_count"] != float64(1) {
				t.Fatal("timeout released uncertain payment")
			}
			if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET lease_until=NOW()-INTERVAL '1 second',next_action_at=NOW() WHERE id=$1`, intent.ID); err != nil {
				t.Fatal(err)
			}
			// Fresh processor instance models recovery using only persisted intent.
			if err := checkout.NewProcessor(f.pool, provider, credential).Process(ctx, "portal_http", intent.ID); err != nil {
				t.Fatal(err)
			}
			view, err := store.Read(ctx, scope, intent.ID)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || view.PaymentState != "pending" || view.Total == nil || *view.Total != 7037 || creates != 1 || calls != 2 {
				t.Fatalf("timeout recovery state%s creates%d calls%d err%v", view.PaymentState, creates, calls, err)
			}
		})
	}
}

func TestCheckoutReplicaLeaseDoesNotDispatchSecondProviderRequest(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	_, _, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		close(entered)
		<-release
		w.WriteHeader(503)
	}))
	defer server.Close()
	defer unblock()
	provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	credentials := func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic", nil }
	done := make(chan error, 1)
	go func() {
		done <- checkout.NewProcessor(f.pool, provider, credentials).Process(ctx, "portal_http", intent.ID)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider request not entered")
	}
	if err := checkout.NewProcessor(f.pool, provider, credentials).Process(ctx, "portal_http", intent.ID); err != nil || calls.Load() != 1 {
		t.Fatal("replica ignored live durable lease")
	}
	// Fence the old generation as reconciliation/cleanup can do; a late result
	// must not clear the new lease or replace its error/due state.
	owner := uuid.New()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET generation=generation+1,lease_owner=$2,last_error_code='new_generation' WHERE id=$1`, intent.ID, owner); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var stored uuid.UUID
	var code string
	if err := f.pool.QueryRow(ctx, `SELECT lease_owner,last_error_code FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&stored, &code); err != nil || stored != owner || code != "new_generation" {
		t.Fatal("stale provider result ignored generation fence")
	}
}

func TestCheckoutConfirmedExpiredReleasesReservationOnce(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	now := time.Now().UTC()
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var request struct {
			Reference string `json:"reference_id"`
		}
		json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(testnotipay.Representation(checkout.Payment{OrderID: testnotipay.Order(request.Reference), ID: "synthetic-expired", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: request.Reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "expired-qr", Status: "expired", StatusVersion: 3, CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(-2 * time.Minute), CheckingEndsAt: now.Add(-time.Minute)}))
	}))
	defer server.Close()
	provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	processor := checkout.NewProcessor(f.pool, provider, func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic", nil })
	for i := 0; i < 2; i++ {
		if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
			t.Fatal(err)
		}
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "expired" || view.QRISPayload != nil || calls != 1 {
		t.Fatal("expired payment projection/replay wrong")
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["reserved_count"] != float64(0) {
		t.Fatal("confirmed expired payment still holds capacity")
	}
}

func TestCheckoutResumeReturnsOriginalSaleSnapshot(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	f.request("PATCH", "/product-variant/1", `{"base_price":9000,"duration":7200000}`, 200)
	f.request("PATCH", "/platform-product/1", `{"name":"Changed listing","portal":{"active":false,"revision":1,"rules":["changed rule"]}}`, 200)
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	json.Unmarshal(raw, &result)
	snapshot, ok := result["snapshot"].(map[string]any)
	if !ok || snapshot["principal"] != float64(7000) || snapshot["name"] != "Synthetic listing" || snapshot["duration"] == float64(7200000) {
		t.Fatalf("resume lost original sale snapshot: %s", raw)
	}
}

package portal_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/portal"
	"atlas-api/internal/security"
	"atlas-api/internal/testenv"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pquernaotp "github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

func hotpAccess(t *testing.T, f *catalogFixture) (*security.OTPCrypto, string, string) {
	t.Helper()
	id, ap := readyAccessCheckout(t, f)
	ctx := context.Background()
	crypto, err := security.NewOTPCrypto(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	seed := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	encrypted, err := crypto.Encrypt("portal_http", seed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.otp(account_id,label,otp_type,algorithm,digits,counter,secret_encrypted,secret_fingerprint) VALUES(1,'Synthetic HOTP','hotp','sha1',6,0,$1,$2);UPDATE portal_http.platform_product_portal SET enable_otp=true WHERE platform_product_id=1`, pgx.QueryExecModeSimpleProtocol, encrypted, []byte("synthetic-fingerprint")); err != nil {
		t.Fatal(err)
	}
	return crypto, id, ap
}

func otpAccessBrowser(t *testing.T, f *catalogFixture, pool *pgxpool.Pool, crypto *security.OTPCrypto, id, ap string) *portalBrowser {
	t.Helper()
	h, err := portal.NewHandler(pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, OTPCrypto: crypto})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	h.RegisterRoutes(router, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	browser := newPortalBrowser(t, router)
	browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
	browser.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)
	return browser
}

func TestPortalHOTPPreviewDoesNotConsumeAndCopyOperationReplaysOneCounter(t *testing.T) {
	f := newCapacityFixture(t)
	crypto, id, ap := hotpAccess(t, f)
	ctx := context.Background()
	browser := otpAccessBrowser(t, f, f.pool, crypto, id, ap)
	for i := 0; i < 3; i++ {
		value := browser.call("GET", "/checkouts/"+id+"/otp", "", 200)["data"].(map[string]any)
		if value["code"] != "755224" || value["period_end"] != nil {
			t.Fatal("HOTP preview advanced or exposed countdown")
		}
		encoded, _ := json.Marshal(value)
		for _, private := range []string{"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", "secret", "counter", "next_code", "otpauth://"} {
			if strings.Contains(string(encoded), private) {
				t.Fatal("portal OTP projection leaked private material")
			}
		}
	}
	op := uuid.New().String()
	body := `{"operation_id":"` + op + `"}`
	for i := 0; i < 3; i++ {
		value := browser.call("POST", "/checkouts/"+id+"/otp/copy", body, 200)["data"].(map[string]any)
		if value["code"] != "755224" {
			t.Fatal("lost-response/copy-failure replay didn't return original consumed code")
		}
	}
	preview := browser.call("GET", "/checkouts/"+id+"/otp", "", 200)["data"].(map[string]any)
	if preview["code"] != "287082" {
		t.Fatal("idempotent copy consumed more than one counter")
	}
	var counter int64
	if err := f.pool.QueryRow(ctx, `SELECT counter FROM portal_http.otp WHERE account_id=1`).Scan(&counter); err != nil || counter != 1 {
		t.Fatal("HOTP counter not exactly1")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.platform_product_portal SET enable_otp=false WHERE platform_product_id=1`); err != nil {
		t.Fatal(err)
	}
	browser.call("GET", "/checkouts/"+id+"/otp", "", 403)
	browser.call("POST", "/checkouts/"+id+"/otp/copy", body, 403)
}

func TestPortalHOTPConcurrentCopyAndStorageFaultAreAtomic(t *testing.T) {
	f := newCapacityFixture(t)
	crypto, id, ap := hotpAccess(t, f)
	ctx := context.Background()
	browser := otpAccessBrowser(t, f, f.pool, crypto, id, ap)
	body := `{"operation_id":"` + uuid.New().String() + `"}`
	start := make(chan struct{})
	results := make(chan int, 8)
	var group sync.WaitGroup
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			results <- browser.status("POST", "/checkouts/"+id+"/otp/copy", body)
		}()
	}
	close(start)
	group.Wait()
	close(results)
	for code := range results {
		if code != 200 {
			t.Fatalf("same operation copy got%d", code)
		}
	}
	var count int64
	if err := f.pool.QueryRow(ctx, `SELECT counter FROM portal_http.otp WHERE account_id=1`).Scan(&count); err != nil || count != 1 {
		t.Fatal("parallel same-operation advanced HOTP twice")
	}
	if _, err := f.pool.Exec(ctx, `CREATE FUNCTION portal_http.synthetic_hotp_fault() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic operation write failure'; END; $$;CREATE TRIGGER synthetic_hotp_fault BEFORE INSERT ON portal_http.portal_hotp_operation FOR EACH ROW EXECUTE FUNCTION portal_http.synthetic_hotp_fault()`); err != nil {
		t.Fatal(err)
	}
	faultOp := `{"operation_id":"` + uuid.New().String() + `"}`
	problem := browser.call("POST", "/checkouts/"+id+"/otp/copy", faultOp, 503)
	if problem["error"].(map[string]any)["support_reference"] == nil {
		t.Fatal("known checkout storage failure lost safe support reference")
	}
	if _, err := f.pool.Exec(ctx, `DROP TRIGGER synthetic_hotp_fault ON portal_http.portal_hotp_operation`); err != nil {
		t.Fatal(err)
	}
	recovered := browser.call("POST", "/checkouts/"+id+"/otp/copy", faultOp, 200)["data"].(map[string]any)
	if recovered["code"] != "287082" {
		t.Fatal("failed operation storage committed counter without result")
	}
}

type otpWaitTrace struct {
	start   chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (t *otpWaitTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, `"portal_http"."otp"`) && strings.Contains(data.SQL, "FOR UPDATE") {
		t.once.Do(func() { close(t.start); <-t.release })
	}
	return ctx
}
func (*otpWaitTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestPortalHOTPAccessExpiryWhileWaitingCannotConsumeOrReturnCode(t *testing.T) {
	f := newCapacityFixture(t)
	crypto, id, ap := hotpAccess(t, f)
	ctx := context.Background()
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	config, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer = &otpWaitTrace{start: reached, release: release}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { unblock(); pool.Close() }()
	browser := otpAccessBrowser(t, f, pool, crypto, id, ap)
	var deadline time.Time
	if err := f.pool.QueryRow(ctx, `UPDATE portal_http.portal_access SET access_expires_at=clock_timestamp()+INTERVAL '1 second' WHERE checkout_id=$1 RETURNING access_expires_at`, id).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- browser.status("POST", "/checkouts/"+id+"/otp/copy", `{"operation_id":"`+uuid.New().String()+`"}`)
	}()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("OTP request didn't reach controlled wait")
	}
	// Deliberately cross the exact saved authorization deadline, not an
	// arbitrary scheduling delay intended to probabilistically trigger a race.
	<-time.After(time.Until(deadline) + 20*time.Millisecond)
	unblock()
	if code := <-done; code != 410 {
		t.Fatalf("late OTP request got%d want410", code)
	}
	var counter int64
	if err := f.pool.QueryRow(ctx, `SELECT counter FROM portal_http.otp WHERE account_id=1`).Scan(&counter); err != nil || counter != 0 {
		t.Fatal("expired in-flight operation consumed HOTP")
	}
}

func TestPortalTimeOTPUsesCurrentPeriodAndNeverReturnsSeedOrNextCode(t *testing.T) {
	for _, kind := range []string{"totp", "steamtotp"} {
		t.Run(kind, func(t *testing.T) {
			f := newCapacityFixture(t)
			crypto, id, ap := hotpAccess(t, f)
			ctx := context.Background()
			period, digits := 45, 8
			encoder := pquernaotp.EncoderDefault
			if kind == "steamtotp" {
				period, digits, encoder = 30, 5, pquernaotp.EncoderSteam
			}
			if _, err := f.pool.Exec(ctx, `UPDATE portal_http.otp SET otp_type=$1,counter=NULL,period=$2,digits=$3 WHERE account_id=1`, kind, period, digits); err != nil {
				t.Fatal(err)
			}
			browser := otpAccessBrowser(t, f, f.pool, crypto, id, ap)
			for _, method := range []string{"GET", "POST"} {
				suffix, body := "", ""
				if method == "POST" {
					suffix = "/copy"
					body = `{"operation_id":"` + uuid.New().String() + `"}`
				}
				value := browser.call(method, "/checkouts/"+id+"/otp"+suffix, body, 200)["data"].(map[string]any)
				now, err := time.Parse(time.RFC3339Nano, value["server_time"].(string))
				if err != nil {
					t.Fatal(err)
				}
				end, err := time.Parse(time.RFC3339Nano, value["period_end"].(string))
				if err != nil || !end.After(now) || end.Sub(now) > time.Duration(period)*time.Second {
					t.Fatal("stale or hardcoded30s OTP window")
				}
				// Independent official-library oracle; RFC fixed vectors are also
				// covered by existing otp package tests in the full required gate.
				want, err := totp.GenerateCodeCustom("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", now, totp.ValidateOpts{Period: uint(period), Digits: pquernaotp.Digits(digits), Algorithm: pquernaotp.AlgorithmSHA1, Encoder: encoder})
				if err != nil || value["code"] != want {
					t.Fatal("portal time OTP doesn't match independent reference")
				}
				encoded, _ := json.Marshal(value)
				for _, private := range []string{"GEZDGNBV", "secret", "next_code", "otpauth://"} {
					if strings.Contains(string(encoded), private) {
						t.Fatal("time OTP leaked secret/next value")
					}
				}
			}
		})
	}
}

func TestPortalHOTPReplayCannotReturnCredentialUnlinkedFromAccount(t *testing.T) {
	f := newCapacityFixture(t)
	crypto, id, ap := hotpAccess(t, f)
	ctx := context.Background()
	browser := otpAccessBrowser(t, f, f.pool, crypto, id, ap)
	body := `{"operation_id":"` + uuid.New().String() + `"}`
	browser.call("POST", "/checkouts/"+id+"/otp/copy", body, 200)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.otp SET account_id=NULL WHERE account_id=1`); err != nil {
		t.Fatal(err)
	}
	browser.call("GET", "/checkouts/"+id+"/otp", "", 404)
	browser.call("POST", "/checkouts/"+id+"/otp/copy", body, 404)
}

func TestPortalHOTPExpiredSavedOperationNeverBecomesNewConsume(t *testing.T) {
	f := newCapacityFixture(t)
	crypto, id, ap := hotpAccess(t, f)
	ctx := context.Background()
	browser := otpAccessBrowser(t, f, f.pool, crypto, id, ap)
	body := `{"operation_id":"` + uuid.New().String() + `"}`
	browser.call("POST", "/checkouts/"+id+"/otp/copy", body, 200)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_hotp_operation SET expires_at=clock_timestamp()`); err != nil {
		t.Fatal(err)
	}
	browser.call("POST", "/checkouts/"+id+"/otp/copy", body, 410)
	var counter int64
	if err := f.pool.QueryRow(ctx, `SELECT counter FROM portal_http.otp WHERE account_id=1`).Scan(&counter); err != nil || counter != 1 {
		t.Fatal("expired result was treated as new consume")
	}
}

func TestPortalTimeOTPWaitSamplesNewPeriodAfterCredentialLock(t *testing.T) {
	f := newCapacityFixture(t)
	crypto, id, ap := hotpAccess(t, f)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.otp SET otp_type='totp',counter=NULL,period=1 WHERE account_id=1`); err != nil {
		t.Fatal(err)
	}
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	config, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer = &otpWaitTrace{start: reached, release: release}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { unblock(); pool.Close() }()
	browser := otpAccessBrowser(t, f, pool, crypto, id, ap)
	type response struct {
		status int
		body   []byte
	}
	done := make(chan response, 1)
	go func() {
		r := httptest.NewRequest("GET", "/_portal-api/v1/portals/capacity-shop/checkouts/"+id+"/otp", nil)
		r.AddCookie(browser.cookie)
		w := httptest.NewRecorder()
		browser.router.ServeHTTP(w, r)
		done <- response{w.Code, w.Body.Bytes()}
	}()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("time OTP didn't reach wait barrier")
	}
	var initial time.Time
	if err := f.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&initial); err != nil {
		t.Fatal(err)
	}
	boundary := initial.Truncate(time.Second).Add(2 * time.Second)
	<-time.After(time.Until(boundary) + 20*time.Millisecond)
	unblock()
	result := <-done
	if result.status != 200 {
		t.Fatalf("post-wait time OTP got%d", result.status)
	}
	var body struct {
		Data struct {
			Server time.Time `json:"server_time"`
			End    time.Time `json:"period_end"`
		}
	}
	if err := json.Unmarshal(result.body, &body); err != nil {
		t.Fatal(err)
	}
	if body.Data.Server.Before(boundary) || !body.Data.End.After(body.Data.Server) {
		t.Fatal("OTP code sampled a period from before blocking lock")
	}
}

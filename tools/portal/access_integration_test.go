package portal_test

import (
	"atlas-api/internal/modules/tenant"
	"atlas-api/internal/testenv"
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas-api/internal/modules/catalog"
	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/testnotipay"
)

type portalBrowser struct {
	t      *testing.T
	router http.Handler
	cookie *http.Cookie
	csrf   string
}

func newPortalBrowser(t *testing.T, router http.Handler) *portalBrowser {
	t.Helper()
	b := &portalBrowser{t: t, router: router}
	b.csrf = b.call("POST", "/bootstrap", `{}`, 200)["data"].(map[string]any)["csrf_token"].(string)
	return b
}

func (b *portalBrowser) call(method, path, body string, want int) map[string]any {
	b.t.Helper()
	r := httptest.NewRequest(method, "/_portal-api/v1/portals/capacity-shop"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "https://portal.example.test")
	r.Header.Set("X-CSRF-Token", b.csrf)
	if b.cookie != nil {
		r.AddCookie(b.cookie)
	}
	w := httptest.NewRecorder()
	b.router.ServeHTTP(w, r)
	if w.Code != want {
		b.t.Fatalf("%s %s got%d want%d: %s", method, path, w.Code, want, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		b.t.Fatal("sensitive public response missing cache/referrer policy")
	}
	for _, cookie := range w.Result().Cookies() {
		b.cookie = cookie
	}
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		b.t.Fatal("invalid portal JSON")
	}
	return result
}

func (b *portalBrowser) status(method, path, body string) int {
	r := httptest.NewRequest(method, "/_portal-api/v1/portals/capacity-shop"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "https://portal.example.test")
	r.Header.Set("X-CSRF-Token", b.csrf)
	r.AddCookie(b.cookie)
	w := httptest.NewRecorder()
	b.router.ServeHTTP(w, r)
	return w.Code
}

func readyAccessCheckout(t *testing.T, f *catalogFixture) (string, string) {
	t.Helper()
	store, scope, intent := paidCheckout(t, f)
	if err := checkout.NewFulfiller(f.pool, nil).Process(context.Background(), "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	view, err := store.Read(context.Background(), scope, intent.ID)
	if err != nil || view.APID == nil {
		t.Fatal("synthetic ready fixture failed")
	}
	return intent.ID.String(), *view.APID
}

func TestPortalClaimAndExplicitOpenBindOneBrowserAndKeepOriginalDeadline(t *testing.T) {
	f := newCapacityFixture(t)
	id, ap := readyAccessCheckout(t, f)
	a := newPortalBrowser(t, f.routes)
	b := newPortalBrowser(t, f.routes)
	claim := `{"transaction_id":"` + strings.ToLower(ap) + `"}`
	for _, browser := range []*portalBrowser{a, b} {
		linked := browser.call("POST", "/claims", claim, 200)["data"].(map[string]any)
		if linked["id"] != id {
			t.Fatal("claim didn't resolve original ready checkout")
		}
		preview := browser.call("GET", "/checkouts/"+id, "", 200)["data"].(map[string]any)
		if preview["ap_id"] != ap {
			t.Fatal("authorized preview missing transaction code")
		}
		browser.call("GET", "/checkouts/"+id+"/account", "", 403)
	}
	a.call("POST", "/checkouts/"+id+"/open", `{"accepted":false}`, 422)
	first := a.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)["data"].(map[string]any)
	deadline, err := time.Parse(time.RFC3339Nano, first["access_expires_at"].(string))
	if err != nil {
		t.Fatal(err)
	}
	server, err := time.Parse(time.RFC3339Nano, first["server_time"].(string))
	if err != nil || deadline.Sub(server) > 10*time.Minute || !deadline.After(server) {
		t.Fatal("access window not bounded at server")
	}
	account := a.call("GET", "/checkouts/"+id+"/account", "", 200)["data"].(map[string]any)
	if account["login"] != "transaction@example.test" || account["password"] != "synthetic-only" || account["access_expires_at"] != first["access_expires_at"] {
		t.Fatal("wrong or unstable account projection")
	}
	for i := 0; i < 3; i++ {
		again := a.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)["data"].(map[string]any)
		if again["access_expires_at"] != first["access_expires_at"] {
			t.Fatal("refresh/reopen extended original deadline")
		}
	}
	b.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 409)
	b.call("GET", "/checkouts/"+id+"/account", "", 409)
	b.call("POST", "/claims", claim, 409)
	lost := newPortalBrowser(t, f.routes)
	lost.call("POST", "/claims", claim, 409)
	lost.call("GET", "/checkouts/"+id+"/account", "", 404)
	var users int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM portal_http.account_user`).Scan(&users); err != nil || users != 1 {
		t.Fatal("claim/open created another user")
	}
}

func TestPortalTwoBrowsersConcurrentFirstOpenHasOneOwner(t *testing.T) {
	f := newCapacityFixture(t)
	id, ap := readyAccessCheckout(t, f)
	a, b := newPortalBrowser(t, f.routes), newPortalBrowser(t, f.routes)
	for _, browser := range []*portalBrowser{a, b} {
		browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
	}
	start := make(chan struct{})
	results := make(chan int, 2)
	var group sync.WaitGroup
	for _, browser := range []*portalBrowser{a, b} {
		group.Add(1)
		go func(browser *portalBrowser) {
			defer group.Done()
			<-start
			results <- browser.status("POST", "/checkouts/"+id+"/open", `{"accepted":true}`)
		}(browser)
	}
	close(start)
	group.Wait()
	close(results)
	success, used := 0, 0
	for status := range results {
		switch status {
		case 200:
			success++
		case 409:
			used++
		default:
			t.Fatalf("unexpected first-open race status%d", status)
		}
	}
	if success != 1 || used != 1 {
		t.Fatal("two browsers opened the same grant")
	}
	var opened time.Time
	if err := f.pool.QueryRow(context.Background(), `SELECT opened_at FROM portal_http.portal_access WHERE checkout_id=$1`, id).Scan(&opened); err != nil {
		t.Fatal(err)
	}
}

func TestPortalAccessRevalidatesCurrentUserMappingAndAllDeadlines(t *testing.T) {
	for _, change := range []string{"deleted", "inactive", "expired", "moved", "profile_reassigned", "window_elapsed", "retention_elapsed", "short_user"} {
		t.Run(change, func(t *testing.T) {
			f := newCapacityFixture(t)
			id, ap := readyAccessCheckout(t, f)
			ctx := context.Background()
			browser := newPortalBrowser(t, f.routes)
			if change == "short_user" {
				if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_user SET expired_at=clock_timestamp()+INTERVAL '1 minute'`); err != nil {
					t.Fatal(err)
				}
			}
			browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
			opened := browser.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)["data"].(map[string]any)
			if change == "short_user" {
				end, _ := time.Parse(time.RFC3339Nano, opened["access_expires_at"].(string))
				now, _ := time.Parse(time.RFC3339Nano, opened["server_time"].(string))
				if end.Sub(now) > time.Minute {
					t.Fatal("open ignored earlier user expiry")
				}
				return
			}
			statements := map[string]string{
				"deleted": `DELETE FROM portal_http.account_user`, "inactive": `UPDATE portal_http.account_user SET status='inactive'`, "expired": `UPDATE portal_http.account_user SET expired_at=clock_timestamp()`,
				"moved":              `INSERT INTO portal_http.account_profile(name,max_user,allow_generate,account_id) VALUES('Synthetic other profile',5,true,1);UPDATE portal_http.account_user SET account_profile_id=2`,
				"profile_reassigned": `INSERT INTO portal_http.account(account_password,subscription_expiry,status,billing,email_id,product_variant_id) VALUES('other-secret',NOW()+INTERVAL '1 year','ready','manual',1,1);UPDATE portal_http.account_profile SET account_id=2 WHERE id=1`,
				"window_elapsed":     `UPDATE portal_http.portal_access SET access_expires_at=clock_timestamp()-INTERVAL '1 second'`,
				"retention_elapsed":  `UPDATE portal_http.portal_checkout SET purge_after=clock_timestamp()`,
			}
			if _, err := f.pool.Exec(ctx, statements[change]); err != nil {
				t.Fatal(err)
			}
			for _, route := range []struct{ method, path, body string }{{"GET", "/account", ""}, {"POST", "/open", `{"accepted":true}`}} {
				result := browser.call(route.method, "/checkouts/"+id+route.path, route.body, 410)
				encoded, _ := json.Marshal(result)
				if strings.Contains(string(encoded), "synthetic-only") || result["error"].(map[string]any)["support_reference"] == nil {
					t.Fatal("expired request leaked credentials or lost support reference")
				}
			}
		})
	}
}

func TestPortalInboxListAndRawDetailShareMailboxSubjectAndWindowAuthorization(t *testing.T) {
	f := newCapacityFixture(t)
	id, ap := readyAccessCheckout(t, f)
	ctx := context.Background()
	browser := newPortalBrowser(t, f.routes)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.platform_product_portal SET enable_inbox=true WHERE platform_product_id=1;INSERT INTO portal_http.portal_listing_subject(platform_product_id,email_subject_id) VALUES(1,1)`); err != nil {
		t.Fatal(err)
	}
	browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
	browser.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)
	var rawID, otherID, oldID, subjectID string
	for _, row := range []struct {
		mailbox, subject, body, method, date string
		target                               *string
	}{
		{" TRANSACTION@EXAMPLE.TEST ", " synthetic LOGIN ", "123456", "REGEX", "clock_timestamp()", nil},
		{"transaction@example.test", "Synthetic login", `<script>parent.SYNTHETIC_PRIVATE_MAILBOX='stolen'</script><img src="https://hostile.example.test/x"><b>synthetic RAW</b>`, "RAW", "clock_timestamp()", &rawID},
		{"other@example.test", "Synthetic login", "SYNTHETIC_OTHER_MAILBOX", "RAW", "clock_timestamp()", &otherID},
		{"transaction@example.test", "Synthetic login", "SYNTHETIC_OLD_BACKFILL", "RAW", "clock_timestamp()-INTERVAL '1 day'", &oldID},
		{"transaction@example.test", "Unselected subject", "SYNTHETIC_UNSELECTED_SUBJECT", "RAW", "clock_timestamp()", &subjectID},
	} {
		var messageID string
		if err := f.pool.QueryRow(ctx, `INSERT INTO portal_http.email_message_ts(tenant_id,from_email,subject,email_date,parsed_data,extract_method) VALUES('portal_http',$1,$2,`+row.date+`,$3,$4) RETURNING id::text`, row.mailbox, row.subject, row.body, row.method).Scan(&messageID); err != nil {
			t.Fatal(err)
		}
		if row.target != nil {
			*row.target = messageID
		}
	}
	listed := browser.call("GET", "/checkouts/"+id+"/inbox", "", 200)["data"].(map[string]any)["messages"].([]any)
	if len(listed) != 2 {
		t.Fatalf("mailbox/subject/window list matched%d want2", len(listed))
	}
	encoded, _ := json.Marshal(listed)
	if strings.Contains(string(encoded), "<script>") || !strings.Contains(string(encoded), "123456") {
		t.Fatal("list leaked raw HTML or omitted extracted value")
	}
	for _, forbidden := range []string{otherID, oldID, subjectID} {
		browser.call("GET", "/checkouts/"+id+"/inbox/"+forbidden, "", 404)
	}
	r := httptest.NewRequest("GET", "/_portal-api/v1/portals/capacity-shop/checkouts/"+id+"/inbox/"+rawID, nil)
	r.AddCookie(browser.cookie)
	w := httptest.NewRecorder()
	f.routes.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'none'") || w.Header().Get("Referrer-Policy") != "no-referrer" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Fatal("RAW response lacks isolated origin/resource policy")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.platform_product_portal SET enable_inbox=false WHERE platform_product_id=1`); err != nil {
		t.Fatal(err)
	}
	browser.call("GET", "/checkouts/"+id+"/inbox", "", 403)
	browser.call("GET", "/checkouts/"+id+"/inbox/"+rawID, "", 403)
}

func TestPortalClaimCannotCrossTenantAndDisabledSalesDoesNotRevokeAccess(t *testing.T) {
	f := newCapacityFixture(t)
	id, ap := readyAccessCheckout(t, f)
	ctx := context.Background()
	browser := newPortalBrowser(t, f.routes)
	if _, err := f.pool.Exec(ctx, `INSERT INTO master.tenant(id,secret) VALUES('portal_access_other','synthetic-only');CREATE SCHEMA portal_access_other`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM master.tenant WHERE id='portal_access_other';DROP SCHEMA IF EXISTS portal_access_other CASCADE`)
	})
	if err := tenant.RunTenantMigrations(testenv.DatabaseURL(t), "portal_access_other"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO master.portal_registry(id,tenant_id,slug) VALUES($1,'portal_access_other','other-access-shop')`, uuid.New()); err != nil {
		t.Fatal(err)
	}
	for _, route := range []struct{ method, suffix, body string }{{"POST", "/claims", `{"transaction_id":"` + ap + `"}`}, {"GET", "/checkouts/" + id + "/account", ""}, {"GET", "/checkouts/" + id + "/inbox", ""}, {"GET", "/checkouts/" + id + "/otp", ""}} {
		r := httptest.NewRequest(route.method, "/_portal-api/v1/portals/other-access-shop"+route.suffix, strings.NewReader(route.body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://portal.example.test")
		r.Header.Set("X-CSRF-Token", browser.csrf)
		r.AddCookie(browser.cookie)
		w := httptest.NewRecorder()
		f.routes.ServeHTTP(w, r)
		if w.Code != 404 || strings.Contains(w.Body.String(), "synthetic-only") {
			t.Fatal("cross-tenant AP/checkout accepted")
		}
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_config SET sales_enabled=false;UPDATE portal_http.platform_product_portal SET active=false WHERE platform_product_id=1;UPDATE portal_http.email SET password='SYNTHETIC_MAILBOX_PASSWORD_CANARY' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
	browser.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)
	value := browser.call("GET", "/checkouts/"+id+"/account", "", 200)
	encoded, _ := json.Marshal(value)
	if strings.Contains(string(encoded), "SYNTHETIC_MAILBOX_PASSWORD_CANARY") {
		t.Fatal("mailbox password leaked in login projection")
	}
	browser.call("POST", "/claims", `{"transaction_id":"legacy-fixed-id"}`, 404)
	browser.call("POST", "/claims", `{"transaction_id":"`+ap+`","account_id":"999"}`, 400)
}

func TestPortalInboxProviderDateBackfillCannotEnterWindow(t *testing.T) {
	f := newCapacityFixture(t)
	id, ap := readyAccessCheckout(t, f)
	ctx := context.Background()
	browser := newPortalBrowser(t, f.routes)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.platform_product_portal SET enable_inbox=true WHERE platform_product_id=1;INSERT INTO portal_http.portal_listing_subject(platform_product_id,email_subject_id) VALUES(1,1)`); err != nil {
		t.Fatal(err)
	}
	browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
	opened := browser.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)["data"].(map[string]any)
	now, err := time.Parse(time.RFC3339Nano, opened["server_time"].(string))
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"outlook_receivedDateTime", "gmail_internalDate", "resend_created_at", "imap_envelope_date", "cloudflare_date_header"} {
		t.Run(provider, func(t *testing.T) {
			// These are the actual provider date fields copied by emailagg into
			// email_date; created_at is deliberately new to model a backfill.
			var messageID string
			if err := f.pool.QueryRow(ctx, `INSERT INTO portal_http.email_message_ts(tenant_id,from_email,subject,email_date,parsed_data,extract_method) VALUES('portal_http','transaction@example.test','Synthetic login',$1,$2,'RAW') RETURNING id::text`, now.Add(-time.Hour), "SYNTHETIC_OLD_"+provider).Scan(&messageID); err != nil {
				t.Fatal(err)
			}
			messages := browser.call("GET", "/checkouts/"+id+"/inbox", "", 200)["data"].(map[string]any)["messages"].([]any)
			if len(messages) != 0 {
				t.Fatal("provider-time old message admitted by new ingest timestamp")
			}
			browser.call("GET", "/checkouts/"+id+"/inbox/"+messageID, "", 404)
		})
	}
}

func TestPortalObservedShorterUserDeadlineCannotBeExtendedByRenewal(t *testing.T) {
	f := newCapacityFixture(t)
	id, ap := readyAccessCheckout(t, f)
	ctx := context.Background()
	browser := newPortalBrowser(t, f.routes)
	browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
	browser.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_user SET expired_at=clock_timestamp()+INTERVAL '1 minute'`); err != nil {
		t.Fatal(err)
	}
	short := browser.call("GET", "/checkouts/"+id+"/account", "", 200)["data"].(map[string]any)["access_expires_at"]
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_user SET expired_at=clock_timestamp()+INTERVAL '1 hour'`); err != nil {
		t.Fatal(err)
	}
	long := browser.call("GET", "/checkouts/"+id+"/account", "", 200)["data"].(map[string]any)["access_expires_at"]
	if short != long {
		t.Fatal("current account renewal extended a previously shortened access deadline")
	}
}

func TestPortalAccessMutationsRequireExactOriginCookieAndCSRF(t *testing.T) {
	f := newCapacityFixture(t)
	id, ap := readyAccessCheckout(t, f)
	browser := newPortalBrowser(t, f.routes)
	for _, route := range []struct{ path, body string }{{"/claims", `{"transaction_id":"` + ap + `"}`}, {"/checkouts/" + id + "/open", `{"accepted":true}`}, {"/checkouts/" + id + "/otp/copy", `{"operation_id":"` + uuid.New().String() + `"}`}} {
		for _, missing := range []string{"origin", "cookie", "csrf"} {
			r := httptest.NewRequest("POST", "/_portal-api/v1/portals/capacity-shop"+route.path, strings.NewReader(route.body))
			r.Header.Set("Content-Type", "application/json")
			if missing != "origin" {
				r.Header.Set("Origin", "https://portal.example.test")
			}
			if missing != "cookie" {
				r.AddCookie(browser.cookie)
			}
			if missing != "csrf" {
				r.Header.Set("X-CSRF-Token", browser.csrf)
			}
			w := httptest.NewRecorder()
			f.routes.ServeHTTP(w, r)
			want := 403
			if missing == "cookie" {
				want = 401
			}
			if w.Code != want {
				t.Fatalf("%s missing%s got%d want%d", route.path, missing, w.Code, want)
			}
		}
	}
	var unopened bool
	if err := f.pool.QueryRow(context.Background(), `SELECT opened_at IS NULL FROM portal_http.portal_access WHERE checkout_id=$1`, id).Scan(&unopened); err != nil || !unopened {
		t.Fatal("rejected browser mutation opened access")
	}
}

func TestPortalCheckoutStatusReportsAccessWithoutOpeningOrDisclosingCredentials(t *testing.T) {
	f := newCapacityFixture(t)
	id, ap := readyAccessCheckout(t, f)
	a, b := newPortalBrowser(t, f.routes), newPortalBrowser(t, f.routes)
	for _, browser := range []*portalBrowser{a, b} {
		browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
	}
	preview := a.call("GET", "/checkouts/"+id, "", 200)["data"].(map[string]any)
	access, ok := preview["access"].(map[string]any)
	if !ok || access["state"] != "unopened" || access["access_expires_at"] != nil {
		t.Fatal("checkout status doesn't expose safe unopened access state")
	}
	opened := a.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)["data"].(map[string]any)
	status := a.call("GET", "/checkouts/"+id, "", 200)["data"].(map[string]any)
	access = status["access"].(map[string]any)
	if access["state"] != "open" || access["access_expires_at"] != opened["access_expires_at"] {
		t.Fatal("status lost original open deadline")
	}
	encoded, _ := json.Marshal(status)
	if strings.Contains(string(encoded), "synthetic-only") || strings.Contains(string(encoded), "password") {
		t.Fatal("status read disclosed login credentials")
	}
	other := b.call("GET", "/checkouts/"+id, "", 200)["data"].(map[string]any)["access"].(map[string]any)
	if other["state"] != "used" {
		t.Fatal("status read didn't distinguish other browser owner")
	}
}

func TestPortalAccessWindowMinutesPerProductLiveAndImmutable(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	f.request("PATCH", "/platform-product/1", `{"portal":{"active":true,"access_window_minutes":5,"revision":1}}`, 200)

	store, scope, intent := paidCheckout(t, f)
	if err := checkout.NewFulfiller(f.pool, nil).Process(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.APID == nil {
		t.Fatal("ready fixture failed")
	}
	id, ap := intent.ID.String(), *view.APID
	browser := newPortalBrowser(t, f.routes)
	browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
	preview := browser.call("GET", "/checkouts/"+id, "", 200)["data"].(map[string]any)
	if preview["access_window_minutes"] != float64(5) {
		t.Fatalf("checkout view missing live duration: %v", preview["access_window_minutes"])
	}
	opened := browser.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)["data"].(map[string]any)
	firstDeadline, _ := time.Parse(time.RFC3339Nano, opened["access_expires_at"].(string))
	firstServer, _ := time.Parse(time.RFC3339Nano, opened["server_time"].(string))
	span := firstDeadline.Sub(firstServer)
	if span < 4*time.Minute+50*time.Second || span > 5*time.Minute+5*time.Second {
		t.Fatalf("access window is not 5 minutes: %v", span)
	}
	firstDeadlineText := opened["access_expires_at"].(string)

	f.request("PATCH", "/platform-product/1", `{"portal":{"active":true,"access_window_minutes":30,"revision":2}}`, 200)
	reopened := browser.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)["data"].(map[string]any)
	if reopened["access_expires_at"] != firstDeadlineText {
		t.Fatalf("config change altered an opened window: %v -> %v", firstDeadlineText, reopened["access_expires_at"])
	}
	preview = browser.call("GET", "/checkouts/"+id, "", 200)["data"].(map[string]any)
	if preview["access_window_minutes"] != float64(30) {
		t.Fatalf("checkout view did not reflect live duration: %v", preview["access_window_minutes"])
	}

	// An unopened purchase uses the latest duration at first open (no
	// checkout snapshot for the window). Avoid paidCheckout's fixed portal
	// config revision write because this fixture already advanced revision.
	quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	var portalID uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT portal_id FROM portal_http.portal_config`).Scan(&portalID); err != nil {
		t.Fatal(err)
	}
	unopenedScope := checkout.Scope{Tenant: "portal_http", PortalID: portalID, BrowserID: uuid.New()}
	unopenedStore := checkout.NewStore(f.pool, checkout.NewLimiter(checkoutRedis(t), 5, 20))
	unopenedIntent, _, err := unopenedStore.Prepare(ctx, unopenedScope, checkout.Input{ListingID: 1, CustomerName: "Synthetic", QuoteHash: quote.Hash}, uuid.New().String(), "192.0.2.2")
	if err != nil {
		t.Fatal(err)
	}
	var reference string
	if err := f.pool.QueryRow(ctx, `SELECT notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, unopenedIntent.ID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	payment := checkout.Payment{OrderID: testnotipay.Order(reference), ID: uuid.New().String(), Kind: "payment", MerchantCode: "fixture", MerchantName: "Synthetic", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "success", StatusVersion: 2, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	eventID := uuid.New().String()
	raw, _ := json.Marshal(testnotipay.Event(eventID, "payment.success", now, payment))
	signedNotipayRequest(t, f, unopenedScope.PortalID, raw, eventID, "synthetic", 204)
	if err := checkout.NewFulfiller(f.pool, nil).Process(ctx, "portal_http", unopenedIntent.ID); err != nil {
		t.Fatal(err)
	}
	unopenedView, err := unopenedStore.Read(ctx, unopenedScope, unopenedIntent.ID)
	if err != nil || unopenedView.APID == nil {
		t.Fatal("second ready fixture failed")
	}
	secondID, secondAP := unopenedIntent.ID.String(), *unopenedView.APID
	browser.call("POST", "/claims", `{"transaction_id":"`+secondAP+`"}`, 200)
	secondOpened := browser.call("POST", "/checkouts/"+secondID+"/open", `{"accepted":true}`, 200)["data"].(map[string]any)
	secondDeadline, _ := time.Parse(time.RFC3339Nano, secondOpened["access_expires_at"].(string))
	secondServer, _ := time.Parse(time.RFC3339Nano, secondOpened["server_time"].(string))
	span = secondDeadline.Sub(secondServer)
	if span < 29*time.Minute+50*time.Second || span > 30*time.Minute+5*time.Second {
		t.Fatalf("unopened purchase did not use latest 30 minute window: %v", span)
	}
}

func TestPortalAccountResolvesConfiguredProfileMetadataLive(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	f.request("PATCH", "/platform-product/1", `{"portal":{"active":true,"product_metadata":[{"title":"PIN","metadata":"pin"},{"title":"Hilang","metadata":"missing"}],"revision":1}}`, 200)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET metadata='{"pin":"0012","secret":"DO-NOT-LEAK"}' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	id, ap := readyAccessCheckout(t, f)
	browser := newPortalBrowser(t, f.routes)
	browser.call("POST", "/claims", `{"transaction_id":"`+ap+`"}`, 200)
	browser.call("POST", "/checkouts/"+id+"/open", `{"accepted":true}`, 200)
	account := browser.call("GET", "/checkouts/"+id+"/account", "", 200)["data"].(map[string]any)
	entries := account["profile_metadata"].([]any)
	if len(entries) != 2 {
		t.Fatalf("wrong resolved metadata: %v", account["profile_metadata"])
	}
	if entries[0].(map[string]any)["title"] != "PIN" || entries[0].(map[string]any)["value"] != "0012" {
		t.Fatalf("PIN not resolved: %v", entries[0])
	}
	if entries[1].(map[string]any)["value"] != "-" {
		t.Fatalf("missing key must resolve to '-': %v", entries[1])
	}
	if _, ok := account["metadata"]; ok {
		t.Fatal("raw profile metadata must not be returned")
	}
	encoded, _ := json.Marshal(account)
	if strings.Contains(string(encoded), "DO-NOT-LEAK") || strings.Contains(string(encoded), `"secret"`) {
		t.Fatalf("unconfigured profile metadata leaked: %s", encoded)
	}
	deadline := account["access_expires_at"].(string)

	f.request("PATCH", "/platform-product/1", `{"portal":{"active":true,"product_metadata":[{"title":"PIN","metadata":"pin"},{"title":"Baru","metadata":"pin"}],"revision":2}}`, 200)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET metadata='{"pin":"9999"}' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	refreshed := browser.call("GET", "/checkouts/"+id+"/account", "", 200)["data"].(map[string]any)
	entries = refreshed["profile_metadata"].([]any)
	if entries[0].(map[string]any)["value"] != "9999" || entries[1].(map[string]any)["title"] != "Baru" || entries[1].(map[string]any)["value"] != "9999" {
		t.Fatalf("live metadata refresh failed: %v", entries)
	}
	if refreshed["access_expires_at"] != deadline {
		t.Fatal("metadata refresh changed access deadline")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET metadata='not-json' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	broken := browser.call("GET", "/checkouts/"+id+"/account", "", 200)["data"].(map[string]any)
	for _, entry := range broken["profile_metadata"].([]any) {
		if entry.(map[string]any)["value"] != "-" {
			t.Fatalf("invalid profile metadata must fallback to '-': %v", entry)
		}
	}
	if broken["access_expires_at"] != deadline {
		t.Fatal("invalid metadata changed access deadline")
	}
}

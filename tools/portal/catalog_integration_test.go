package portal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/media"
	"atlas-api/internal/modules/product"
	"atlas-api/internal/modules/tenant"
	"atlas-api/internal/testenv"
	"github.com/golang-jwt/jwt/v5"
)

type catalogFixture struct{ *portalFixture }

func newCatalogFixture(t *testing.T) *catalogFixture {
	f := newPortalFixture(t)
	product.NewProductHandler(f.pool).RegisterRoutes(f.routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO portal_http.product(name) VALUES('Synthetic product');
		INSERT INTO portal_http.product_variant(name,duration,interval,cooldown,base_price,product_id) VALUES('One hour',3600000,3600000,0,7000,1);
		INSERT INTO portal_http.email_subject(context,subject,extract_method) VALUES('Synthetic','Synthetic login','RAW')`); err != nil {
		t.Fatal(err)
	}
	return &catalogFixture{portalFixture: f}
}

func (f *catalogFixture) request(method, path, body string, want int) map[string]any {
	f.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "VC "+f.token)
	r.Header.Set("x-tenant-id", "portal_http")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	if w.Code != want {
		f.t.Fatalf("%s %s got%d want%d: %s", method, path, w.Code, want, w.Body.String())
	}
	if want == 204 {
		return nil
	}
	var result map[string]any
	if json.Unmarshal(w.Body.Bytes(), &result) != nil {
		f.t.Fatal("invalid JSON")
	}
	return result
}

func TestPortalListingTypedExtensionAndAtomicValidation(t *testing.T) {
	f := newCatalogFixture(t)
	f.request("POST", "/platform-product", `{"platform":"portal","name":"Portal item","product_variant_id":"1","portal":{"active":true,"enable_inbox":true,"subject_ids":[],"rules":["One device"],"login_steps":[]}}`, 422)
	created := f.request("POST", "/platform-product", `{"platform":"portal","name":"Portal item","product_variant_id":"1","portal":{"active":true,"enable_inbox":true,"subject_ids":["1"],"rules":["One device"],"login_steps":[{"title":"Sign in","description":"Open the app"}]}}`, 201)
	id, ok := created["id"].(string)
	if !ok {
		t.Fatal("listing id not string")
	}
	for _, value := range []map[string]any{created, f.request("GET", "/platform-product/"+id, "", 200)} {
		extension, ok := value["portal"].(map[string]any)
		if !ok || extension["active"] != true || extension["enable_inbox"] != true || extension["revision"] != float64(1) {
			t.Fatalf("typed portal settings not persisted: %v", value)
		}
		if len(extension["subject_ids"].([]any)) != 1 || len(extension["login_steps"].([]any)) != 1 {
			t.Fatal("nested listing content lost")
		}
	}
	f.request("PATCH", "/platform-product/"+id, `{"platform":"Shopee"}`, 409)
}

func TestPortalListingRaceReorderRevisionAndDelete(t *testing.T) {
	f := newCatalogFixture(t)
	body := `{"platform":"portal","name":"Portal item","product_variant_id":"1","portal":{"rules":[],"login_steps":[{"title":"First","description":"One"},{"title":"Second","description":"Two"}]}}`
	start := make(chan struct{})
	statuses := make(chan int, 2)
	var group sync.WaitGroup
	for i := 0; i < 2; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			r := httptest.NewRequest("POST", "/platform-product", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "VC "+f.token)
			r.Header.Set("x-tenant-id", "portal_http")
			w := httptest.NewRecorder()
			f.router.ServeHTTP(w, r)
			statuses <- w.Code
		}()
	}
	close(start)
	group.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[201] != 1 || counts[409] != 1 {
		t.Fatalf("duplicate portal variant race: %v", counts)
	}
	list := f.request("GET", "/platform-product?platform=portal", "", 200)["data"].([]any)
	if len(list) != 1 {
		t.Fatal("duplicate listing persisted")
	}
	value := list[0].(map[string]any)
	id := value["id"].(string)
	extension := value["portal"].(map[string]any)
	steps := extension["login_steps"].([]any)
	extension["login_steps"] = []any{steps[1], steps[0]}
	encoded, _ := json.Marshal(map[string]any{"name": "Reordered", "portal": extension})
	updated := f.request("PATCH", "/platform-product/"+id, string(encoded), 200)
	got := updated["portal"].(map[string]any)
	if got["revision"] != float64(2) || got["login_steps"].([]any)[0].(map[string]any)["title"] != "Second" {
		t.Fatal("ordered update lost revision/position")
	}
	f.request("PATCH", "/platform-product/"+id, string(encoded), 409)
	f.request("DELETE", "/platform-product/"+id, "", 204)
	f.request("GET", "/platform-product/"+id, "", 404)
}

func TestPortalPromoCRUDCanonicalScopeAndRevision(t *testing.T) {
	f := newCatalogFixture(t)
	listing := f.request("POST", "/platform-product", `{"platform":"portal","name":"Portal item","product_variant_id":"1","portal":{}}`, 201)
	id := listing["id"].(string)
	created := f.request("POST", "/promo", `{"code":" save15 ","active":true,"discount_type":"percent","discount_value":15,"platform_product_id":"`+id+`"}`, 201)["data"].(map[string]any)
	promoID := created["id"].(string)
	if created["code"] != "SAVE15" || created["revision"] != float64(1) {
		t.Fatal("promo code/revision not canonical")
	}
	f.request("POST", "/promo", `{"code":"SAVE15","active":true,"discount_type":"price","discount_value":2000}`, 409)
	f.request("POST", "/promo", `{"code":"BAD","active":true,"discount_type":"percent","discount_value":100}`, 422)
	f.request("POST", "/promo", `{"code":"SCOPE","active":true,"discount_type":"nominal","discount_value":2000,"platform_product_id":"999999"}`, 422)
	updated := f.request("PATCH", "/promo/"+promoID, `{"code":"SAVE15","active":false,"discount_type":"nominal","discount_value":2000,"revision":1}`, 200)["data"].(map[string]any)
	if updated["active"] != false || updated["revision"] != float64(2) {
		t.Fatal("promo update failed")
	}
	f.request("PATCH", "/promo/"+promoID, `{"code":"SAVE15","active":true,"discount_type":"price","discount_value":2000,"revision":1}`, 409)
	f.request("DELETE", "/platform-product/"+id, "", 409)
	f.request("DELETE", "/promo/"+promoID, "", 204)
	f.request("DELETE", "/platform-product/"+id, "", 204)
}

func TestPortalPublicCatalogQuoteSnapshotsAndDisabledSales(t *testing.T) {
	f := newCatalogFixture(t)
	f.tenantRequest("PUT", `{"slug":"catalog-shop","brand_name":"Synthetic","whatsapp":"+628123456789","api_key":"synthetic-api","webhook_secret":"synthetic-webhook","merchant_code":"fixture","sales_enabled":true,"revision":0}`, 200)
	created := f.request("POST", "/platform-product", `{"platform":"portal","name":"Public item","product_variant_id":"1","portal":{"active":true,"rules":["One device"]}}`, 201)
	id := created["id"].(string)
	f.request("POST", "/promo", `{"code":"SAVE15","active":true,"discount_type":"percent","discount_value":15}`, 201)
	base := "/_portal-api/v1/portals/catalog-shop"
	var cookie *http.Cookie
	var csrf string
	call := func(method, path, body string, want int) map[string]any {
		t.Helper()
		r := httptest.NewRequest(method, base+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://portal.example.test")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if cookie != nil {
			r.AddCookie(cookie)
			r.Header.Set("X-CSRF-Token", csrf)
		}
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("public %s got%d want%d: %s", path, w.Code, want, w.Body.String())
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("public sale response cached")
		}
		if path == "/bootstrap" {
			cookie = w.Result().Cookies()[0]
		}
		for _, secret := range []string{"max_user", "profile_id", "allow_generate", "current_user_count", "tenant_id", "api_key"} {
			if strings.Contains(w.Body.String(), `"`+secret+`"`) {
				t.Fatalf("public projection leaked%s", secret)
			}
		}
		var result map[string]any
		if json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal("invalid JSON")
		}
		return result
	}
	csrf = call("POST", "/bootstrap", `{}`, 200)["data"].(map[string]any)["csrf_token"].(string)
	items := call("GET", "/catalog", "", 200)["data"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["available"] != false {
		t.Fatal("out-of-stock listing must remain visible")
	}
	call("GET", "/listings/"+id, "", 200)
	quote := call("POST", "/quote", `{"listing_id":"`+id+`","promo_code":"save15"}`, 200)["data"].(map[string]any)
	if quote["principal"] != float64(5900) || quote["base_price"] != float64(7000) || quote["quote_hash"] == "" {
		t.Fatalf("incorrect quote: %v", quote)
	}
	// Current guide/OTP edits don't change the approved sale terms; rules do.
	f.request("PATCH", "/platform-product/"+id, `{"portal":{"active":true,"enable_otp":true,"rules":["One device"],"revision":1}}`, 200)
	same := call("POST", "/quote", `{"listing_id":"`+id+`","promo_code":"SAVE15"}`, 200)["data"].(map[string]any)
	if same["quote_hash"] != quote["quote_hash"] {
		t.Fatal("non-sale options changed quote hash")
	}
	f.request("PATCH", "/platform-product/"+id, `{"portal":{"active":true,"rules":["Two devices"],"revision":2}}`, 200)
	changed := call("POST", "/quote", `{"listing_id":"`+id+`","promo_code":"SAVE15"}`, 200)["data"].(map[string]any)
	if changed["quote_hash"] == quote["quote_hash"] {
		t.Fatal("rule change didn't invalidate approved sale terms")
	}
	call("POST", "/quote", `{"listing_id":"`+id+`","promo_code":"UNKNOWN"}`, 422)
	var purchases int
	if err := f.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM portal_http.portal_checkout)+(SELECT count(*) FROM portal_http.portal_reservation)`).Scan(&purchases); err != nil || purchases != 0 {
		t.Fatal("quoting reserved capacity or created checkout")
	}
	f.tenantRequest("PUT", `{"revision":1,"sales_enabled":false}`, 200)
	if len(call("GET", "/catalog", "", 200)["data"].([]any)) != 0 {
		t.Fatal("disabled portal still sells")
	}
	call("POST", "/quote", `{"listing_id":"`+id+`"}`, 409)
}

func TestPortalPublicAvailabilityUsesNormalSelectionPolicy(t *testing.T) {
	f := newCatalogFixture(t)
	f.tenantRequest("PUT", `{"slug":"stock-shop","brand_name":"Synthetic","whatsapp":"+628123456789","api_key":"synthetic-api","webhook_secret":"synthetic-webhook","merchant_code":"fixture","sales_enabled":true,"revision":0}`, 200)
	created := f.request("POST", "/platform-product", `{"platform":"portal","name":"Stock item","product_variant_id":"1","portal":{"active":true}}`, 201)
	id := created["id"].(string)
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO portal_http.email(email,password) VALUES('synthetic@example.test','synthetic-only');
		INSERT INTO portal_http.account(account_password,subscription_expiry,status,email_id,product_variant_id) VALUES('synthetic-only',NOW()+INTERVAL '1 day','active',1,1);
		INSERT INTO portal_http.account_profile(name,max_user,allow_generate,account_id) VALUES('Synthetic profile',1,true,1)`); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		r := httptest.NewRequest("GET", "/_portal-api/v1/portals/stock-shop/listings/"+id, nil)
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		var item struct{ Data struct{ Available bool } }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &item) != nil || item.Data.Available != want {
			t.Fatalf("availability want%v got%d %s", want, w.Code, w.Body.String())
		}
	}
	check(true)
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.account_profile SET allow_generate=false`); err != nil {
		t.Fatal(err)
	}
	check(false)
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.account_profile SET allow_generate=true;UPDATE portal_http.account SET freeze_until=NOW()+INTERVAL '1 hour'`); err != nil {
		t.Fatal(err)
	}
	check(false)
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.account SET freeze_until=NULL;INSERT INTO portal_http.account_user(name,status,account_id,account_profile_id,expired_at) VALUES('Synthetic user','active',1,1,NOW()+INTERVAL '1 hour')`); err != nil {
		t.Fatal(err)
	}
	check(false)
	f.request("PATCH", "/platform-product/"+id, `{"portal":{"active":false,"revision":1}}`, 200)
	r := httptest.NewRequest("GET", "/_portal-api/v1/portals/stock-shop/listings/"+id, nil)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatal("inactive listing public")
	}
}

func TestPortalListingMediaReferencesAndWrongTenantSubjects(t *testing.T) {
	f := newMediaFixture(t)
	product.NewProductHandler(f.pool).RegisterRoutes(f.routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	c := &catalogFixture{portalFixture: f.portalFixture}
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO portal_http.product(name) VALUES('Synthetic');INSERT INTO portal_http.product_variant(name,duration,interval,cooldown,base_price,product_id) VALUES('Variant',3600000,3600000,0,7000,1)`); err != nil {
		t.Fatal(err)
	}
	// No such subject in the authenticated tenant: never accept foreign IDs.
	c.request("POST", "/platform-product", `{"platform":"portal","name":"Invalid","product_variant_id":"1","portal":{"enable_inbox":true,"subject_ids":["99999"]}}`, 422)
	c.request("POST", "/platform-product", `{"platform":"portal","name":"Invalid media","product_variant_id":"1","portal":{"image_media_id":"00000000-0000-0000-0000-000000000001"}}`, 422)
	var input bytes.Buffer
	_ = png.Encode(&input, image.NewNRGBA(image.Rect(0, 0, 4, 4)))
	w := f.upload(input.Bytes(), "listing.png")
	if w.Code != 201 {
		t.Fatal("Media upload failed")
	}
	var uploaded struct{ Data media.Asset }
	if json.Unmarshal(w.Body.Bytes(), &uploaded) != nil {
		t.Fatal("bad JSON")
	}
	mediaID := uploaded.Data.ID.String()
	listing := c.request("POST", "/platform-product", `{"platform":"portal","name":"Image listing","product_variant_id":"1","portal":{"image_media_id":"`+mediaID+`","login_steps":[{"image_media_id":"`+mediaID+`","title":"Guide","description":"Synthetic"}]}}`, 201)
	r := httptest.NewRequest("DELETE", "/media/"+mediaID, nil)
	r.Header.Set("Authorization", "VC "+f.token)
	r.Header.Set("x-tenant-id", "portal_http")
	w = httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	if w.Code != 409 {
		t.Fatal("listing/guide Media reference not protected")
	}
	c.request("DELETE", "/platform-product/"+listing["id"].(string), "", 204)
}

func TestPortalCatalogTenantIsolationAndScopedPromos(t *testing.T) {
	f := newCatalogFixture(t)
	first := f.request("POST", "/platform-product", `{"platform":"portal","name":"PRIVATE_OWNER_ITEM","product_variant_id":"1","portal":{}}`, 201)
	firstID := first["id"].(string)
	promo := f.request("POST", "/promo", `{"code":"OWNER15","discount_type":"percent","discount_value":15,"platform_product_id":"`+firstID+`"}`, 201)["data"].(map[string]any)
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO master.tenant(id,secret) VALUES('portal_http_two','synthetic-two');CREATE SCHEMA portal_http_two`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.pool.Exec(context.Background(), `DELETE FROM master.tenant WHERE id='portal_http_two'`); err != nil {
			t.Error(err)
		}
		if _, err := f.pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS portal_http_two CASCADE`); err != nil {
			t.Error(err)
		}
	})
	if err := tenant.RunTenantMigrations(testenv.DatabaseURL(t), "portal_http_two"); err != nil {
		t.Fatal(err)
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"tenant_id": "portal_http_two", "role": "USER"}).SignedString([]byte("synthetic-two"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/platform-product/" + firstID, "", 404},
		{"GET", "/promo/" + promo["id"].(string), "", 404},
		{"DELETE", "/platform-product/" + firstID, "", 404},
		{"DELETE", "/promo/" + promo["id"].(string), "", 404},
		{"POST", "/platform-product", `{"platform":"portal","name":"Foreign variant","product_variant_id":"1","portal":{}}`, 422},
		{"POST", "/promo", `{"code":"FOREIGN","discount_type":"price","discount_value":1,"platform_product_id":"` + firstID + `"}`, 422},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "VC "+token)
		r.Header.Set("x-tenant-id", "portal_http_two")
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		if w.Code != tc.want || strings.Contains(w.Body.String(), "PRIVATE_OWNER_ITEM") {
			t.Fatalf("tenant isolation %s got%d want%d: %s", tc.path, w.Code, tc.want, w.Body.String())
		}
	}
	// Large new nested payloads must be bounded before generic legacy decoding.
	f.request("POST", "/platform-product", `{"platform":"portal","name":"Too large","product_variant_id":"1","portal":{"rules":["`+strings.Repeat("x", 40<<10)+`"]}}`, 400)
}

func TestPortalListingRedesignFieldsValidateAndRoundTrip(t *testing.T) {
	f := newCatalogFixture(t)
	old := f.request("POST", "/platform-product", `{"platform":"portal","name":"Legacy defaults","product_variant_id":"1","portal":{"active":true}}`, 201)
	legacy := old["portal"].(map[string]any)
	if legacy["access_window_minutes"] != float64(10) || len(legacy["tags"].([]any)) != 0 || len(legacy["product_metadata"].([]any)) != 0 {
		t.Fatalf("legacy payload defaults missing: %v", legacy)
	}
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO portal_http.product_variant(name,duration,interval,cooldown,base_price,product_id) VALUES('Second variant',7200000,7200000,0,9000,1)`); err != nil {
		t.Fatal(err)
	}
	created := f.request("POST", "/platform-product", `{"platform":"portal","name":"Configured","product_variant_id":"2","portal":{"active":true,"product_metadata":[{"title":" PIN ","metadata":" pin "},{"title":"Kunci","metadata":"key"}],"tags":[" Paket 1 bulan ","Lisensi tahunan","Berbagi 6 pengguna"],"access_window_minutes":30}}`, 201)
	portal := created["portal"].(map[string]any)
	if portal["access_window_minutes"] != float64(30) {
		t.Fatalf("duration not saved: %v", portal)
	}
	metadata := portal["product_metadata"].([]any)
	if len(metadata) != 2 || metadata[0].(map[string]any)["title"] != "PIN" || metadata[0].(map[string]any)["metadata"] != "pin" {
		t.Fatalf("metadata not normalized: %v", metadata)
	}
	tags := portal["tags"].([]any)
	if len(tags) != 3 || tags[0] != "Paket 1 bulan" || tags[2] != "Berbagi 6 pengguna" {
		t.Fatalf("tags not normalized: %v", tags)
	}
	// Re-save the response payload (new client) and verify bounds and round-trip.
	id := created["id"].(string)
	portal["revision"] = float64(1)
	encoded, _ := json.Marshal(map[string]any{"name": "Configured", "portal": portal})
	updated := f.request("PATCH", "/platform-product/"+id, string(encoded), 200)["portal"].(map[string]any)
	if updated["revision"] != float64(2) || updated["access_window_minutes"] != float64(30) {
		t.Fatalf("round-trip update lost fields: %v", updated)
	}
	for _, body := range []string{
		`{"platform":"portal","name":"Bad","product_variant_id":"2","portal":{"access_window_minutes":0}}`,
		`{"platform":"portal","name":"Bad","product_variant_id":"2","portal":{"access_window_minutes":1441}}`,
		`{"platform":"portal","name":"Bad","product_variant_id":"2","portal":{"access_window_minutes":-5}}`,
		`{"platform":"portal","name":"Bad","product_variant_id":"2","portal":{"access_window_minutes":30.5}}`,
		`{"platform":"portal","name":"Bad","product_variant_id":"2","portal":{"tags":["a","b","c","d"]}}`,
		`{"platform":"portal","name":"Bad","product_variant_id":"2","portal":{"tags":[""]}}`,
		`{"platform":"portal","name":"Bad","product_variant_id":"2","portal":{"tags":["1234567890123456789012345"]}}`,
		`{"platform":"portal","name":"Bad","product_variant_id":"2","portal":{"product_metadata":[{"title":"","metadata":"pin"}]}}`,
		`{"platform":"portal","name":"Bad","product_variant_id":"2","portal":{"product_metadata":[{"title":"PIN","metadata":"` + strings.Repeat("x", 501) + `"}]}}`,
	} {
		f.request("POST", "/platform-product", body, 422)
	}
	tooMany := make([]string, 16)
	for i := range tooMany {
		tooMany[i] = `{"title":"Judul","metadata":"key"}`
	}
	f.request("POST", "/platform-product", `{"platform":"portal","name":"Too many","product_variant_id":"2","portal":{"product_metadata":[`+strings.Join(tooMany, ",")+`]}}`, 422)
}

func TestPortalCatalogOrdersAvailableFirstAcrossPages(t *testing.T) {
	f := newCatalogFixture(t)
	if _, err := f.pool.Exec(context.Background(), `
		INSERT INTO portal_http.email(email,password) VALUES('one@example.test','synthetic-one'),('two@example.test','synthetic-two');
		INSERT INTO portal_http.product_variant(name,duration,interval,cooldown,base_price,product_id) VALUES('Two hours',7200000,7200000,0,9000,1);
		INSERT INTO portal_http.account(account_password,subscription_expiry,status,email_id,product_variant_id) VALUES('synthetic-one',NOW()+INTERVAL '1 day','active',1,1),('synthetic-two',NOW()+INTERVAL '1 day','active',2,2);
		INSERT INTO portal_http.account_profile(name,max_user,allow_generate,account_id) VALUES('Profile one',1,true,1),('Profile two',1,true,2)`); err != nil {
		t.Fatal(err)
	}
	f.tenantRequest("PUT", `{"slug":"order-shop","brand_name":"Synthetic","whatsapp":"+628123456789","api_key":"synthetic-api","webhook_secret":"synthetic-webhook","merchant_code":"fixture","sales_enabled":true,"revision":0}`, 200)
	first := f.request("POST", "/platform-product", `{"platform":"portal","name":"First out of stock","product_variant_id":"1","portal":{"active":true,"tags":["Paket 1 bulan"]}}`, 201)
	second := f.request("POST", "/platform-product", `{"platform":"portal","name":"Second available","product_variant_id":"2","portal":{"active":true,"tags":["Lisensi tahunan","Berbagi 6 pengguna"]}}`, 201)
	firstID, secondID := first["id"].(string), second["id"].(string)
	call := func(page, limit int) map[string]any {
		t.Helper()
		r := httptest.NewRequest("GET", "/_portal-api/v1/portals/order-shop/catalog?page="+strconv.Itoa(page)+"&limit="+strconv.Itoa(limit), nil)
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("catalog got %d: %s", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	before := call(1, 1)
	beforeItems := before["data"].([]any)
	if len(beforeItems) != 1 || beforeItems[0].(map[string]any)["id"] != firstID {
		t.Fatalf("available-first tie order failed: %v", before)
	}
	firstItem := beforeItems[0].(map[string]any)
	if firstItem["tags"].([]any)[0] != "Paket 1 bulan" {
		t.Fatalf("public tags missing: %v", firstItem)
	}
	for _, forbidden := range []string{"product_metadata", "access_window_minutes"} {
		if _, ok := firstItem[forbidden]; ok {
			t.Fatalf("public item leaked %s: %v", forbidden, firstItem)
		}
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.account_profile SET allow_generate=false WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	// second (id 2) is now the only available item and must move to page 1.
	body := call(1, 1)
	items := body["data"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != secondID {
		t.Fatalf("available item did not move first: %v", body)
	}
	if items[0].(map[string]any)["available"] != true {
		t.Fatalf("second should be available: %v", items[0])
	}
	meta := body["meta"].(map[string]any)
	if meta["totalPages"] != float64(2) {
		t.Fatalf("total pages wrong: %v", meta)
	}
	pageTwo := call(2, 1)["data"].([]any)
	if len(pageTwo) != 1 || pageTwo[0].(map[string]any)["id"] != firstID || pageTwo[0].(map[string]any)["available"] != false {
		t.Fatalf("out-of-stock item not on last page: %v", pageTwo)
	}
}

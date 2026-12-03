package portal_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/modules/transaction"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func signedNotipayRequest(t *testing.T, f *catalogFixture, portalID uuid.UUID, raw []byte, eventID, secret string, want int) {
	t.Helper()
	timestamp := fmt.Sprint(time.Now().Unix())
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(raw)
	r := httptest.NewRequest("POST", "/_portal-api/v1/webhooks/notipay/"+portalID.String(), strings.NewReader(string(raw)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "https://synthetic-provider.example.test")
	r.Header.Set("X-Atlas-Event-Id", eventID)
	r.Header.Set("X-Atlas-Timestamp", timestamp)
	r.Header.Set("X-Atlas-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	w := httptest.NewRecorder()
	f.routes.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("signed webhook got%d want%d: %s", w.Code, want, w.Body.String())
	}
}

func TestWebhookSuccessBeforeCreateResponseIsDurableAndMonotonic(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	var reference string
	if err := f.pool.QueryRow(ctx, `SELECT notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	payment := checkout.Payment{ID: "synthetic-early-event", Kind: "payment", MerchantCode: "fixture", MerchantName: "Synthetic merchant", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "synthetic-qr", Status: "success", StatusVersion: 2, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	eventID := uuid.New().String()
	body, err := json.Marshal(map[string]any{"id": eventID, "type": "payment.success", "contract_version": 1, "occurred_at": now.Add(-24 * time.Hour), "payment": payment})
	if err != nil {
		t.Fatal(err)
	}
	signedNotipayRequest(t, f, scope.PortalID, body, eventID, "synthetic", 204)
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "succeeded" || view.Total == nil || *view.Total != 7037 || view.APID != nil {
		t.Fatalf("early event binding/status unsafe: %+v %v", view, err)
	}
	signedNotipayRequest(t, f, scope.PortalID, body, eventID, "synthetic", 204)
	payment.Status = "pending"
	payment.StatusVersion = 1
	olderID := uuid.New().String()
	older, _ := json.Marshal(map[string]any{"id": olderID, "type": "payment.pending", "contract_version": 1, "occurred_at": now.Add(-48 * time.Hour), "payment": payment})
	signedNotipayRequest(t, f, scope.PortalID, older, olderID, "synthetic", 204)
	view, err = store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "succeeded" {
		t.Fatal("old event regressed terminal success")
	}
	var events int
	var due bool
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_webhook_event),next_action_at<=NOW() FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&events, &due); err != nil || events != 2 || !due {
		t.Fatalf("2xx before durable event/action: events%d due%v db%v", events, due, err)
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["reserved_count"] != float64(1) {
		t.Fatal("ingress fulfilled or released before worker")
	}
}

func TestWebhookInFlightCreateCannotUndoReadyOrRetryAtlasEffect(t *testing.T) {
	for _, response := range []string{"older_pending", "rejection", "transport_failure"} {
		t.Run(response, func(t *testing.T) {
			f := newCapacityFixture(t)
			store, scope, intent := prepareCheckout(t, f, checkoutRedis(t))
			ctx := context.Background()
			var reference string
			if err := f.pool.QueryRow(ctx, `SELECT notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&reference); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			payment := checkout.Payment{ID: "synthetic-inflight", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "success", StatusVersion: 2, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				close(started)
				<-release
				switch response {
				case "rejection":
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(401)
					io.WriteString(w, `{"error":{"code":"unauthenticated"}}`)
				case "transport_failure":
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
				default:
					older := payment
					older.Status = "pending"
					older.StatusVersion = 1
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"data": older})
				}
			}))
			defer server.Close()
			defer unblock()
			provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			processor := checkout.NewProcessor(f.pool, provider, func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic-api", nil })
			done := make(chan error, 1)
			go func() { done <- processor.Process(ctx, "portal_http", intent.ID) }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("provider create never started")
			}
			eventID := uuid.New().String()
			raw, _ := json.Marshal(map[string]any{"id": eventID, "type": "payment.success", "contract_version": 1, "occurred_at": now, "payment": payment})
			signedNotipayRequest(t, f, scope.PortalID, raw, eventID, "synthetic", 204)
			var calls atomic.Int32
			fulfiller := checkout.NewFulfiller(f.pool, func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
				calls.Add(1)
				return transaction.CreatePortalInTx(ctx, tx, tenant, input)
			})
			if err := fulfiller.Process(ctx, "portal_http", intent.ID); err != nil {
				t.Fatal(err)
			}
			before, err := store.Read(ctx, scope, intent.ID)
			if err != nil || before.APID == nil {
				t.Fatal("signed event couldn't fulfill while provider create response was blocked")
			}
			unblock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				signedNotipayRequest(t, f, scope.PortalID, raw, eventID, "synthetic", 204)
				if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
				if err := fulfiller.Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
			}
			after, err := store.Read(ctx, scope, intent.ID)
			if err != nil || after.PaymentState != "succeeded" || after.FulfillmentState != "ready" || after.APID == nil || *after.APID != *before.APID || calls.Load() != 1 || requests.Load() != 1 {
				t.Fatalf("late provider response changed ready result: calls%d requests%d err%v", calls.Load(), requests.Load(), err)
			}
		})
	}
}

func TestWebhookRejectsInvalidSignatureAndContractBeforeFinancialEffects(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	var reference string
	if err := f.pool.QueryRow(ctx, `SELECT notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	payment := checkout.Payment{ID: "synthetic-invalid", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "pending", StatusVersion: 1, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	base := map[string]any{"id": "synthetic-event", "type": "payment.pending", "contract_version": 1, "occurred_at": now, "payment": payment}
	raw, _ := json.Marshal(base)
	request := func(raw []byte, timestamp, secret, headerID string, mutate func(*http.Request), want int) {
		t.Helper()
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(timestamp + "."))
		mac.Write(raw)
		r := httptest.NewRequest("POST", "/_portal-api/v1/webhooks/notipay/"+scope.PortalID.String(), strings.NewReader(string(raw)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Atlas-Timestamp", timestamp)
		r.Header.Set("X-Atlas-Event-Id", headerID)
		r.Header.Set("X-Atlas-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
		if mutate != nil {
			mutate(r)
		}
		w := httptest.NewRecorder()
		f.routes.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("webhook got%d want%d %s", w.Code, want, w.Body.String())
		}
	}
	stamp := fmt.Sprint(time.Now().Unix())
	request(raw, stamp, "wrong-secret", "synthetic-event", nil, 401)
	request(raw, stamp, "synthetic", "synthetic-event", func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(string(raw) + " ")) }, 401)
	request(raw, stamp, "synthetic", "synthetic-event", func(r *http.Request) { r.Header.Add("X-Atlas-Signature", r.Header.Get("X-Atlas-Signature")) }, 401)
	request(raw, fmt.Sprint(time.Now().Unix()-301), "synthetic", "synthetic-event", nil, 401)
	request(raw, fmt.Sprint(time.Now().Unix()+600), "synthetic", "synthetic-event", nil, 401)
	request(raw, stamp, "synthetic", "other-event", nil, 400)
	request([]byte("{"), stamp, "synthetic", "synthetic-event", nil, 400)
	invalidUTF8 := []byte(string(raw[:len(raw)-1]) + `,"metadata":"` + string([]byte{255}) + `"}`)
	request(invalidUTF8, stamp, "synthetic", "synthetic-event", nil, 400)
	for _, field := range []string{"contract_version", "type", "unique_code"} {
		var data map[string]any
		json.Unmarshal(raw, &data)
		switch field {
		case "contract_version":
			data[field] = 2
		case "type":
			data[field] = "payment.success"
		case "unique_code":
			p := data["payment"].(map[string]any)
			delete(p, "unique_code")
			p["total"] = 7000
		}
		invalid, _ := json.Marshal(data)
		request(invalid, stamp, "synthetic", "synthetic-event", nil, 400)
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "creating" {
		t.Fatal("invalid event changed financial state")
	}
	var count int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_webhook_event`).Scan(&count); err != nil || count != 0 {
		t.Fatal("invalid event reached durable inbox")
	}
}

func TestWebhookRetiredIntegrationUsesItsOwnRotatedSecret(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	var reference string
	if err := f.pool.QueryRow(ctx, `SELECT notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	f.tenantRequest("PUT", `{"revision":2,"slug":"capacity-shop","sales_enabled":false,"webhook_secret":"synthetic-rotated-webhook"}`, 200)
	f.tenantRequest("PUT", `{"revision":3,"slug":"capacity-shop","sales_enabled":false,"api_key":"synthetic-other-api","webhook_secret":"synthetic-other-webhook","merchant_code":"other-merchant","new_integration":true}`, 200)
	now := time.Now().UTC()
	payment := checkout.Payment{ID: "synthetic-retired", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "success", StatusVersion: 2, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	eventID := uuid.New().String()
	raw, _ := json.Marshal(map[string]any{"id": eventID, "type": "payment.success", "contract_version": 1, "occurred_at": now, "payment": payment})
	// A valid signature from the new account must not authorize an old purchase.
	signedNotipayRequest(t, f, scope.PortalID, raw, eventID, "synthetic-other-webhook", 204)
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "creating" {
		t.Fatal("different integration signature bound old purchase")
	}
	signedNotipayRequest(t, f, scope.PortalID, raw, eventID, "synthetic-rotated-webhook", 204)
	view, err = store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "succeeded" {
		t.Fatal("own integration's rotated secret lost on current switch")
	}
}

func TestWebhookStorageFailureCannotAcknowledgeUncommittedPayment(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	var reference string
	if err := f.pool.QueryRow(ctx, `SELECT notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	payment := checkout.Payment{ID: "synthetic-storage", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "success", StatusVersion: 2, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	eventID := uuid.New().String()
	raw, _ := json.Marshal(map[string]any{"id": eventID, "type": "payment.success", "contract_version": 1, "occurred_at": now, "payment": payment})
	if _, err := f.pool.Exec(ctx, `CREATE FUNCTION portal_http.synthetic_event_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic event storage failure'; END; $$;
		CREATE TRIGGER synthetic_event_failure BEFORE INSERT ON portal_http.portal_webhook_event FOR EACH ROW EXECUTE FUNCTION portal_http.synthetic_event_failure()`); err != nil {
		t.Fatal(err)
	}
	signedNotipayRequest(t, f, scope.PortalID, raw, eventID, "synthetic", 503)
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "creating" || view.Total != nil {
		t.Fatal("inbox insert failure committed partial financial binding")
	}
	if _, err := f.pool.Exec(ctx, `DROP TRIGGER synthetic_event_failure ON portal_http.portal_webhook_event`); err != nil {
		t.Fatal(err)
	}
	signedNotipayRequest(t, f, scope.PortalID, raw, eventID, "synthetic", 204)
	view, err = store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "succeeded" {
		t.Fatal("provider retry could not recover after failed ack")
	}
}

func TestWebhookMismatchesUnknownAndPurgedDoNotCreateFinancialEffects(t *testing.T) {
	f := newCapacityFixture(t)
	client := checkoutRedis(t)
	store, scope, intent := prepareCheckout(t, f, client)
	ctx := context.Background()
	var reference string
	if err := f.pool.QueryRow(ctx, `SELECT notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	base := checkout.Payment{ID: "synthetic-mismatch", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "success", StatusVersion: 2, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	for _, field := range []string{"merchant", "reference", "amount"} {
		payment := base
		switch field {
		case "merchant":
			payment.MerchantCode = "foreign-merchant"
		case "reference":
			payment.Reference = "portal:unknown"
		case "amount":
			payment.Amount = 8000
			payment.Total = 8037
		}
		id := uuid.New().String()
		raw, _ := json.Marshal(map[string]any{"id": id, "type": "payment.success", "contract_version": 1, "occurred_at": now, "payment": payment})
		signedNotipayRequest(t, f, scope.PortalID, raw, id, "synthetic", 204)
		view, err := store.Read(ctx, scope, intent.ID)
		if err != nil || view.PaymentState != "creating" || view.Total != nil {
			t.Fatalf("%s mismatch changed intent", field)
		}
	}
	// Private metadata may be present in provider JSON, but is not part of the
	// normalized inbox, nor echoed back to the buyer status projection.
	encoded, _ := json.Marshal(base)
	var withMetadata map[string]any
	json.Unmarshal(encoded, &withMetadata)
	withMetadata["metadata"] = map[string]any{"private": "SYNTHETIC_PRIVATE_METADATA_CANARY"}
	id := uuid.New().String()
	raw, _ := json.Marshal(map[string]any{"id": id, "type": "payment.success", "contract_version": 1, "occurred_at": now, "payment": withMetadata})
	signedNotipayRequest(t, f, scope.PortalID, raw, id, "synthetic", 204)
	var private bool
	if err := f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM portal_http.portal_webhook_event WHERE normalized_payload::text LIKE '%SYNTHETIC_PRIVATE_METADATA_CANARY%')`).Scan(&private); err != nil || private {
		t.Fatal("private provider metadata retained")
	}
	changed := base
	changed.ID = "foreign-payment"
	changed.StatusVersion = 3
	changedID := uuid.New().String()
	changedRaw, _ := json.Marshal(map[string]any{"id": changedID, "type": "payment.success", "contract_version": 1, "occurred_at": now, "payment": changed})
	signedNotipayRequest(t, f, scope.PortalID, changedRaw, changedID, "synthetic", 204)
	var bound string
	if err := f.pool.QueryRow(ctx, `SELECT notipay_id FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&bound); err != nil || bound != "synthetic-mismatch" {
		t.Fatal("conflicting payment ID replaced binding")
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM portal_http.portal_checkout WHERE id=$1`, intent.ID); err != nil {
		t.Fatal(err)
	}
	signedNotipayRequest(t, f, scope.PortalID, raw, id, "synthetic", 204)
	var count int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_checkout)+(SELECT count(*) FROM portal_http.portal_webhook_event)`).Scan(&count); err != nil || count != 0 {
		t.Fatal("signed event recreated purged order")
	}
}

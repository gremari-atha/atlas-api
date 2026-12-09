package portal_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/testnotipay"
	"github.com/google/uuid"
)

func TestV2ConflictFencesCreateAndRecoversOnlyExactOrderWithDurableBackoff(t *testing.T) {
	for _, code := range []string{"idempotency_conflict", "order_id_conflict"} {
		t.Run(code, func(t *testing.T) {
			f := newCapacityFixture(t)
			store, scope, intent := prepareCheckout(t, f, checkoutRedis(t))
			ctx := context.Background()
			var order, reference string
			if err := f.pool.QueryRow(ctx, `SELECT notipay_order_id,notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&order, &reference); err != nil {
				t.Fatal(err)
			}
			posts, gets := 0, 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == "POST" {
					posts++
					w.WriteHeader(409)
					fmt.Fprintf(w, `{"status_code":"409","atlas":{"error_code":%q}}`, code)
					return
				}
				gets++
				if r.URL.Path != "/api/v1/orders/"+order+"/status" {
					t.Error("recovery did not use exact order")
				}
				if gets <= 6 {
					w.WriteHeader(404)
					fmt.Fprint(w, `{"status_code":"404","atlas":{"error_code":"not_found"}}`)
					return
				}
				now := time.Now().UTC()
				json.NewEncoder(w).Encode(testnotipay.Representation(checkout.Payment{ID: "synthetic-order-recovered", OrderID: order, Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "pending", StatusVersion: 1, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}))
			}))
			defer server.Close()
			provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			credentials := func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic", nil }
			for i, seconds := range []float64{10, 20, 40, 80, 160, 300, 300} {
				// A fresh processor each time can use only persisted fences/counters.
				p := checkout.NewProcessor(f.pool, provider, credentials)
				if err := p.Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
				var wait float64
				if err := f.pool.QueryRow(ctx, `SELECT extract(epoch FROM next_action_at-clock_timestamp())::float8 FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&wait); err != nil || wait < seconds-2 || wait > seconds {
					t.Fatalf("backoff step%d got%f want%f err%v", i, wait, seconds, err)
				}
				view, err := store.Read(ctx, scope, intent.ID)
				if err != nil || view.PaymentState != "creation_unknown" {
					t.Fatal("conflict/404 claimed absence")
				}
				if err := p.Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				} // not due: no request
				if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET next_action_at=NOW() WHERE id=$1`, intent.ID); err != nil {
					t.Fatal(err)
				}
			}
			if posts != 1 || gets != 6 {
				t.Fatalf("conflict repeated mutation: posts%d gets%d", posts, gets)
			}
			if err := checkout.NewProcessor(f.pool, provider, credentials).Process(ctx, "portal_http", intent.ID); err != nil {
				t.Fatal(err)
			}
			view, err := store.Read(ctx, scope, intent.ID)
			if err != nil || view.PaymentState != "pending" || view.Total == nil || *view.Total != 7037 {
				t.Fatal("order status failed to recover payment")
			}
			var count int
			if err := f.pool.QueryRow(ctx, `SELECT provider_error_count FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&count); err != nil || count != 0 {
				t.Fatal("success did not reset persistent backoff")
			}
			profile := f.request("GET", "/account-profile/1", "", 200)
			if profile["reserved_count"] != float64(1) || posts != 1 {
				t.Fatal("recovery released capacity or duplicated payment")
			}
		})
	}
}

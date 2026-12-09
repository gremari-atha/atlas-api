package checkout_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"atlas-api/internal/modules/checkout"
)

// Wire literal from Notipay's integration representation, not encoded from the
// consumer Payment model. Operation201 is not proof of payment settlement.
const pendingV2 = `{"status_code":"201","status_message":"QRIS transaction is created","transaction_id":"synthetic-v2","order_id":"atlas-portal-11111111111141118111111111111111","gross_amount":"5937.00","currency":"IDR","payment_type":"qris","transaction_status":"pending","qr_string":"SYNTHETIC-V2-NOT-PAYABLE","atlas":{"kind":"payment","merchant_code":"fixture","merchant_name":"Synthetic merchant","mode":"qris_payload","reference_id":"synthetic-reference","principal_amount":5900,"unique_code":37,"service_fee":30,"rate_percent":"0.500000","status":"pending","status_version":1,"created_at":"2026-12-08T00:00:00Z","expires_at":"2026-12-08T00:15:00Z","checking_ends_at":"2026-12-08T00:17:00Z"}}`
const intentV2 = `{"order_id":"atlas-portal-11111111111141118111111111111111","merchant_code":"fixture","amount":5900,"mode":"qris_payload","reference_id":"synthetic-reference"}`

func TestNotipayV2FlatCreateHasExactIntegerTotalAndOriginalIntent(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/api/v1/transactions" || r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("Idempotency-Key") != "synthetic-intent" || string(raw) != intentV2 {
			t.Error("saved server intent changed")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		io.WriteString(w, pendingV2)
	}))
	defer server.Close()
	client, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	payment, err := client.Create(context.Background(), "synthetic", "synthetic-intent", []byte(intentV2))
	if err != nil {
		t.Fatalf("valid flat v2 payment rejected: %v", err)
	}
	if payment.Total != 5937 || payment.Amount != 5900 || payment.UniqueCode != 37 || payment.Status != "pending" || payment.QRISPayload != "SYNTHETIC-V2-NOT-PAYABLE" {
		t.Fatal("wrong normalized money/status/QR")
	}
}

func TestNotipayV2EventOnlyFlatVersionTwo(t *testing.T) {
	raw := strings.TrimSuffix(pendingV2, "}") + `,"id":"synthetic-event","type":"payment.pending","contract_version":2,"occurred_at":"2026-12-08T00:00:00Z"}`
	var event checkout.Event
	if err := json.Unmarshal([]byte(raw), &event); err != nil || !event.Valid() || event.Payment.ID != "synthetic-v2" {
		t.Fatalf("valid v2 event rejected: %v", err)
	}
	for _, bad := range []string{strings.Replace(raw, `"contract_version":2`, `"contract_version":1`, 1), strings.TrimSuffix(raw, "}") + `,"payment":{}}`, strings.Replace(raw, `"order_id":`, `"missing_order":`, 1)} {
		if err := json.Unmarshal([]byte(bad), &event); err == nil && event.Valid() {
			t.Fatal("old/mixed/missing-order event accepted")
		}
	}
}

func TestNotipayV2RejectsOldEnvelopeAndContradictoryWire(t *testing.T) {
	for _, body := range []string{
		`{"data":{"id":"old-payment"}}`,
		strings.Replace(pendingV2, `"gross_amount":"5937.00"`, `"gross_amount":"5937.01"`, 1),
		strings.Replace(pendingV2, `"gross_amount":"5937.00"`, `"gross_amount":5937`, 1),
		strings.Replace(pendingV2, `"transaction_status":"pending"`, `"transaction_status":"settlement"`, 1),
		strings.Replace(pendingV2, `"currency":"IDR"`, `"currency":"USD"`, 1),
		strings.Replace(pendingV2, `"order_id":"atlas-portal-11111111111141118111111111111111",`, "", 1),
		strings.Replace(pendingV2, `"order_id":"atlas-portal-11111111111141118111111111111111"`, `"order_id":"foreign-order"`, 1),
		strings.Replace(pendingV2, `"unique_code":37,`, "", 1),
		strings.Replace(pendingV2, `"unique_code":37`, `"unique_code":null`, 1),
		strings.Replace(pendingV2, `"unique_code":37`, `"unique_code":-1`, 1),
		strings.Replace(pendingV2, `"principal_amount":5900`, `"principal_amount":5900.1`, 1),
		strings.Replace(pendingV2, `"gross_amount":"5937.00"`, `"gross_amount":"5938.00"`, 1),
		strings.Replace(pendingV2, `"gross_amount":"5937.00"`, `"gross_amount":"9223372036854775808.00"`, 1),
		strings.Replace(pendingV2, `"gross_amount":"5937.00"`, `"gross_amount":"5.937e3"`, 1),
		strings.Replace(pendingV2, `"kind":"payment"`, `"kind":"credit_purchase"`, 1),
		strings.Replace(pendingV2, `"mode":"qris_payload"`, `"mode":"payment_page"`, 1),
		strings.Replace(pendingV2, `"created_at":"2026-12-08T00:00:00Z"`, `"created_at":"2026-12-08 07:00:00"`, 1),
		strings.Replace(pendingV2, `"checking_ends_at":"2026-12-08T00:17:00Z"`, `"checking_ends_at":"2026-12-08T00:14:00Z"`, 1),
		strings.Replace(pendingV2, `"expires_at":"2026-12-08T00:15:00Z",`, "", 1),
	} {
		t.Run(body[:min(50, len(body))], func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(201)
				io.WriteString(w, body)
			}))
			defer server.Close()
			client, _ := checkout.NewNotipay(server.URL, server.Client().Transport)
			if _, err := client.Create(context.Background(), "synthetic", "synthetic-intent", []byte(intentV2)); err == nil {
				t.Fatal("invalid/old wire accepted")
			}
		})
	}
}

func TestNotipayV2StatusPairsAndZeroUniqueCode(t *testing.T) {
	for _, status := range []struct{ internal, external string }{{"pending", "pending"}, {"verifying", "pending"}, {"success", "settlement"}, {"expired", "expire"}} {
		t.Run(status.internal, func(t *testing.T) {
			raw := strings.Replace(pendingV2, `"transaction_status":"pending"`, `"transaction_status":"`+status.external+`"`, 1)
			raw = strings.Replace(raw, `"status":"pending"`, `"status":"`+status.internal+`"`, 1)
			raw = strings.Replace(raw, `"unique_code":37`, `"unique_code":0`, 1)
			raw = strings.Replace(raw, `"gross_amount":"5937.00"`, `"gross_amount":"5900.00"`, 1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, raw)
			}))
			defer server.Close()
			client, _ := checkout.NewNotipay(server.URL, server.Client().Transport)
			p, err := client.Create(context.Background(), "synthetic", "same-intent", []byte(intentV2))
			if err != nil || p.Status != status.internal || p.Total != 5900 || p.UniqueCode != 0 || p.CreatedAt.Format("2006-01-02T15:04:05Z07:00") != "2026-12-08T00:00:00Z" {
				t.Fatalf("valid pair/zero-unique/UTC normalization failed: %v", err)
			}
		})
	}
}

package checkout_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas-api/internal/modules/checkout"
)

func TestNotipayAdapterRetriesOriginalIntentWithoutSecondPayment(t *testing.T) {
	var mu sync.Mutex
	var savedKey, savedBody string
	creates := 0
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		if r.Method != "POST" || r.URL.Path != "/api/v1/transactions" || r.Header.Get("Authorization") != "Bearer synthetic-api" {
			t.Error("wrong server-only provider contract")
			w.WriteHeader(400)
			return
		}
		var raw json.RawMessage
		if json.NewDecoder(r.Body).Decode(&raw) != nil {
			t.Error("invalid saved intent")
			return
		}
		key := r.Header.Get("Idempotency-Key")
		if savedKey == "" {
			savedKey = key
			savedBody = string(raw)
			creates++
		} else if savedKey != key || savedBody != string(raw) {
			t.Error("lost response retried with different intent")
			w.WriteHeader(409)
			return
		}
		if requests == 1 {
			w.WriteHeader(503)
			return
		} // commit occurred; response lost.
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"data": checkout.Payment{ID: "synthetic-payment", Kind: "payment", MerchantCode: "fixture", MerchantName: "Synthetic merchant", Mode: "qris_payload", Reference: "portal:synthetic", Amount: 5900, UniqueCode: 37, Total: 5937, QRISPayload: "synthetic-qr", Status: "pending", StatusVersion: 1, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Minute), CheckingEndsAt: time.Now().UTC().Add(2 * time.Minute)}})
	}))
	defer server.Close()
	client, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"merchant_code":"fixture","amount":5900,"mode":"qris_payload","reference_id":"portal:synthetic"}`)
	if _, err := client.Create(context.Background(), "synthetic-api", "stable-synthetic-key", body); err == nil {
		t.Fatal("lost response reported as successful or definitely absent")
	}
	payment, err := client.Create(context.Background(), "synthetic-api", "stable-synthetic-key", body)
	if err != nil || payment.Total != 5937 || payment.StatusVersion != 1 || creates != 1 || requests != 2 {
		t.Fatalf("same-intent recovery incorrect: %v creates%d requests%d", err, creates, requests)
	}
}

func TestNotipayAdapterFailsClosedOnRedirectAndUntrustedSuccess(t *testing.T) {
	leaked := false
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer target.Close()
	for _, test := range []struct {
		name, body string
		status     int
	}{
		{"redirect", "", 307},
		{"negative unique", `{"data":{"id":"p","kind":"payment","merchant_code":"fixture","mode":"qris_payload","reference_id":"ref","amount":5900,"unique_code":-1,"total":5899,"qris_payload":"qr","status":"pending","status_version":1,"created_at":"2026-12-03T00:00:00Z","expires_at":"2026-12-03T00:15:00Z","checking_ends_at":"2026-12-03T00:17:00Z"}}`, 201},
		{"foreign amount", `{"data":{"id":"p","kind":"payment","merchant_code":"fixture","mode":"qris_payload","reference_id":"ref","amount":6000,"unique_code":37,"total":6037,"qris_payload":"qr","status":"pending","status_version":1,"created_at":"2026-12-03T00:00:00Z","expires_at":"2026-12-03T00:15:00Z","checking_ends_at":"2026-12-03T00:17:00Z"}}`, 201},
		{"missing deadlines", `{"data":{"id":"p"}}`, 201},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Location", target.URL)
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			}))
			defer server.Close()
			client, err := checkout.NewNotipay(server.URL, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Create(context.Background(), "SYNTHETIC_API_CANARY", "stable-key", []byte(`{"merchant_code":"fixture","amount":5900,"mode":"qris_payload","reference_id":"ref"}`))
			if !errors.Is(err, checkout.ErrProviderUnknown) {
				t.Fatalf("untrusted provider result accepted: %v", err)
			}
		})
	}
	if leaked {
		t.Fatal("provider credentials sent to redirect host")
	}
}

func TestNotipayAdapterDistinguishesExplicitRejectionFromUnknownOutcome(t *testing.T) {
	for _, test := range []struct {
		status   int
		code     string
		rejected bool
	}{
		{400, "validation_error", true}, {401, "unauthenticated", true}, {409, "insufficient_credit", true},
		{409, "idempotency_conflict", false}, {503, "database_unavailable", false}, {502, "proxy_failure", false},
	} {
		t.Run(fmt.Sprint(test.status, test.code), func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": test.code, "message": "SYNTHETIC_PRIVATE_MESSAGE"}})
			}))
			defer server.Close()
			client, err := checkout.NewNotipay(server.URL, server.Client().Transport)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Create(context.Background(), "SYNTHETIC_PRIVATE_API", "stable-key", []byte(`{"merchant_code":"fixture","amount":5900,"mode":"qris_payload","reference_id":"ref"}`))
			var rejection *checkout.ProviderRejection
			if errors.As(err, &rejection) != test.rejected {
				t.Fatalf("rejection classification: %v", err)
			}
			if err == nil || strings.Contains(err.Error(), "SYNTHETIC_PRIVATE") {
				t.Fatal("provider error leaked private data or was lost")
			}
		})
	}
}

func TestNotipayAdapterOriginRejectsURLComponentsAndInvalidHosts(t *testing.T) {
	for _, origin := range []string{"http://provider.example", "https://provider.example/", "https://provider.example?", "https://provider.example#", "https://:443", "https://provider.example:70000", "https://user:password@provider.example", "https://provider.example/path"} {
		if _, err := checkout.NewNotipay(origin, nil); err == nil {
			t.Errorf("accepted non-origin %q", origin)
		}
	}
}

func TestNotipayAdapterNeverHidesPossibleCommitBehindImplicitRetry(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		requests++
		call := requests
		mu.Unlock()
		if call == 2 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		} // committed; response socket lost.
		w.Header().Set("Content-Type", "application/json")
		if call > 2 {
			w.WriteHeader(401)
			w.Write([]byte(`{"error":{"code":"unauthenticated"}}`))
			return
		}
		now := time.Now().UTC()
		json.NewEncoder(w).Encode(map[string]any{"data": checkout.Payment{ID: "synthetic-warm", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: "ref", Amount: 5900, UniqueCode: 37, Total: 5937, QRISPayload: "qr", Status: "pending", StatusVersion: 1, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}})
	}))
	defer server.Close()
	client, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"merchant_code":"fixture","amount":5900,"mode":"qris_payload","reference_id":"ref"}`)
	if _, err := client.Create(context.Background(), "synthetic", "warm-connection", body); err != nil {
		t.Fatal(err)
	}
	_, err = client.Create(context.Background(), "synthetic", "possibly-committed", body)
	mu.Lock()
	defer mu.Unlock()
	if !errors.Is(err, checkout.ErrProviderUnknown) || requests != 2 {
		t.Fatalf("implicit retry hid ambiguous commit: requests%d error%v", requests, err)
	}
}

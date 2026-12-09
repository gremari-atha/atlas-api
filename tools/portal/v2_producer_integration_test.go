package portal_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"atlas-api/internal/modules/checkout"
	"github.com/google/uuid"
)

func TestV2ActualNotipayHTTPAndStoredEventsFulfillAtlasOnce(t *testing.T) {
	f := newCapacityFixture(t)
	store, scope, intent := prepareCheckout(t, f, checkoutRedis(t))
	ctx := context.Background()
	var body []byte
	if err := f.pool.QueryRow(ctx, `SELECT notipay_request FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "intent.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, "python3", filepath.Join(portalTestDirectory(t), "producer_contract.py"), dir)
	if output, err := command.CombinedOutput(); err != nil {
		log, _ := os.ReadFile(filepath.Join(dir, "producer.log"))
		t.Fatalf("isolated actual producer failed: %v %s %s", err, output, log)
	}
	read := func(name string) []byte {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	created, settled := read("created"), read("settled")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" {
			w.WriteHeader(201)
			w.Write(created)
		} else {
			w.Write(settled)
		}
	}))
	defer server.Close()
	provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	credential := func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic", nil }
	processor := checkout.NewProcessor(f.pool, provider, credential)
	if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "pending" || view.Total == nil || *view.Total != 7000 || view.QRISPayload == nil {
		t.Fatalf("actual producer create not bound: %v", err)
	}
	for _, name := range []string{"success-event", "success-event", "pending-event"} {
		raw := read(name)
		var header struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &header) != nil || header.ID == "" {
			t.Fatal("producer event missing ID")
		}
		signedNotipayRequest(t, f, scope.PortalID, raw, header.ID, "synthetic", 204)
		if err := checkout.NewFulfiller(f.pool, nil).Process(ctx, "portal_http", intent.ID); err != nil {
			t.Fatal(err)
		}
	}
	view, err = store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "succeeded" || view.FulfillmentState != "ready" || view.APID == nil {
		t.Fatalf("actual producer event failed fulfillment: %v", err)
	}
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), "order_id") || strings.Contains(string(raw), "transaction_id") || strings.Contains(string(raw), "provider_evidence") {
		t.Fatal("external private fields leaked to browser")
	}
	var users int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.account_user`).Scan(&users); err != nil || users != 1 {
		t.Fatal("producer replay created another user")
	}
	// Verify real detail/retry/order response bytes independently of fixture mapper.
	for _, name := range []string{"retry", "order", "settled"} {
		raw := read(name)
		tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write(raw)
		}))
		client, _ := checkout.NewNotipay(tls.URL, tls.Client().Transport)
		p, err := client.Create(ctx, "synthetic", "saved-intent", body)
		tls.Close()
		if err != nil || p.Total != 7000 {
			t.Fatalf("actual %s representation rejected: %v", name, err)
		}
	}
	conflict := read("conflict")
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(409)
		w.Write(conflict)
	}))
	client, _ := checkout.NewNotipay(tls.URL, tls.Client().Transport)
	_, err = client.Create(ctx, "synthetic", "saved-intent", body)
	tls.Close()
	var fenced *checkout.ProviderConflict
	if !errors.As(err, &fenced) || fenced.Code != "order_id_conflict" {
		t.Fatal("actual producer conflict was not fenced")
	}
	if artifacts := os.Getenv("PORTAL_TEST_ARTIFACT_DIR"); artifacts != "" {
		target := filepath.Join(artifacts, "notipay-producer")
		if err := os.MkdirAll(target, 0700); err != nil {
			t.Fatal(err)
		}
		files, _ := os.ReadDir(dir)
		for _, file := range files {
			input, err := os.Open(filepath.Join(dir, file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			output, err := os.Create(filepath.Join(target, file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.Copy(output, input)
			input.Close()
			output.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

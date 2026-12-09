package portal_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atlas-api/internal/modules/catalog"
	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/modules/portal"
	"atlas-api/internal/modules/tenant"
	"atlas-api/internal/modules/transaction"
	"atlas-api/internal/scheduler"
	"atlas-api/internal/testenv"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
)

func TestPortalWorkerStartupFulfillsDurablePaidCheckoutWithoutBrowser(t *testing.T) {
	f := newCapacityFixture(t)
	store, scope, intent := paidCheckout(t, f)
	ctx := context.Background()
	var calls atomic.Int32
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, AtlasCreate: func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
		calls.Add(1)
		return transaction.CreatePortalInTx(ctx, tx, tenant, input)
	}})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := scheduler.NewWorkerServer(os.Getenv("TEST_REDIS_URL"), f.pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var once sync.Once
	worker.SetPortalTick(func(ctx context.Context) error { err := h.ProcessDue(ctx); once.Do(func() { done <- err }); return err })
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer worker.Shutdown()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker startup didn't recover persisted due checkout")
	}
	for i := 0; i < 5; i++ {
		if err := worker.HandlePortalTick(ctx, asynq.NewTask(scheduler.TypePortalTick, nil)); err != nil {
			t.Fatal(err)
		}
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.FulfillmentState != "ready" || view.APID == nil || calls.Load() != 1 {
		t.Fatalf("worker didn't fulfill once without browser: state%s calls%d err%v", view.FulfillmentState, calls.Load(), err)
	}
}

func TestPortalDueReadOnlyProviderCannotStarvePaidFulfillment(t *testing.T) {
	f := newCapacityFixture(t)
	store, scope, intent := paidCheckout(t, f)
	ctx := context.Background()
	client := checkoutRedis(t)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=60`); err != nil {
		t.Fatal(err)
	}
	quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		other := scope
		other.BrowserID = uuid.New()
		if _, _, err := checkout.NewStore(f.pool, checkout.NewLimiter(client, 5, 100)).Prepare(ctx, other, checkout.Input{ListingID: 1, CustomerName: "Synthetic waiting", QuoteHash: quote.Hash}, uuid.New().String(), "192.0.2.1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET next_action_at=NOW()-INTERVAL '1 day' WHERE payment_state='creating'`); err != nil {
		t.Fatal(err)
	}
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ProcessDue(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.FulfillmentState != "ready" {
		t.Fatal("unavailable-provider create backlog starved an already-paid purchase")
	}
}

func TestPortalDueBusyTenantCannotStarveAnotherPaidTenant(t *testing.T) {
	f := newCapacityFixture(t)
	_, scope, _ := prepareCheckout(t, f, checkoutRedis(t))
	ctx := context.Background()
	client := checkoutRedis(t)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=60;INSERT INTO master.tenant(id,secret) VALUES('portal_worker_two','synthetic-only');CREATE SCHEMA portal_worker_two`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM master.tenant WHERE id='portal_worker_two';DROP SCHEMA IF EXISTS portal_worker_two CASCADE`)
	})
	if err := tenant.RunTenantMigrations(testenv.DatabaseURL(t), "portal_worker_two"); err != nil {
		t.Fatal(err)
	}
	secondPortal := uuid.New()
	// Seed the second migrated tenant's synthetic business/config data. Only its
	// already-confirmed fulfillment path runs: no foreign credential is decrypted.
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_worker_two.product SELECT * FROM portal_http.product;
		INSERT INTO portal_worker_two.product_variant SELECT * FROM portal_http.product_variant;
		INSERT INTO portal_worker_two.email SELECT * FROM portal_http.email;
		INSERT INTO portal_worker_two.account SELECT * FROM portal_http.account;
		INSERT INTO portal_worker_two.account_profile SELECT * FROM portal_http.account_profile;
		INSERT INTO portal_worker_two.platform_product SELECT * FROM portal_http.platform_product;
		INSERT INTO portal_worker_two.platform_product_portal SELECT * FROM portal_http.platform_product_portal;
		INSERT INTO portal_worker_two.portal_payment_config SELECT * FROM portal_http.portal_payment_config`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO master.portal_registry(id,tenant_id,slug) VALUES($1,'portal_worker_two','worker-second');
		INSERT INTO portal_worker_two.portal_config(singleton,portal_id,sales_enabled,brand_name,whatsapp,theme,current_payment_config_id) SELECT true,$1,true,brand_name,whatsapp,theme,current_payment_config_id FROM portal_http.portal_config`, pgx.QueryExecModeSimpleProtocol, secondPortal); err != nil {
		t.Fatal(err)
	}
	secondScope := checkout.Scope{Tenant: "portal_worker_two", PortalID: secondPortal, BrowserID: uuid.New()}
	secondQuote, err := catalog.NewStore(f.pool).Quote(ctx, secondScope.Tenant, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	secondStore := checkout.NewStore(f.pool, checkout.NewLimiter(client, 5, 100))
	paid, _, err := secondStore.Prepare(ctx, secondScope, checkout.Input{ListingID: 1, CustomerName: "Synthetic second buyer", QuoteHash: secondQuote.Hash}, uuid.New().String(), "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_worker_two.portal_checkout SET payment_state='succeeded',payment_version=2,notipay_id='synthetic-confirmed-second',unique_code=37,total=7037 WHERE id=$1`, paid.ID); err != nil {
		t.Fatal(err)
	}
	quote, err := catalog.NewStore(f.pool).Quote(ctx, "portal_http", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 49; i++ {
		other := scope
		other.BrowserID = uuid.New()
		if _, _, err := checkout.NewStore(f.pool, checkout.NewLimiter(client, 5, 100)).Prepare(ctx, other, checkout.Input{ListingID: 1, CustomerName: "Synthetic waiting", QuoteHash: quote.Hash}, uuid.New().String(), "192.0.2.1"); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		w.Write([]byte(`{"status_code":"503","atlas":{"error_code":"database_unavailable"}}`))
	}))
	defer server.Close()
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, NotipayOrigin: server.URL, NotipayTransport: server.Client().Transport})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET next_action_at=NOW()-INTERVAL '1 day'`); err != nil {
			t.Fatal(err)
		}
		if err := h.ProcessDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	view, err := secondStore.Read(ctx, secondScope, paid.ID)
	if err != nil || view.FulfillmentState != "ready" {
		t.Fatal("busy first tenant monopolized every bounded tick")
	}
}

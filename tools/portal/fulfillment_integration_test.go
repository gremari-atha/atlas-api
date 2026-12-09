package portal_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/modules/transaction"
	"atlas-api/internal/testnotipay"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func paidCheckout(t *testing.T, f *catalogFixture) (*checkout.Store, checkout.Scope, checkout.Intent) {
	t.Helper()
	store, scope, intent := prepareCheckout(t, f, checkoutRedis(t))
	ctx := context.Background()
	var reference string
	if err := f.pool.QueryRow(ctx, `SELECT notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	payment := checkout.Payment{OrderID: testnotipay.Order(reference), ID: uuid.New().String(), Kind: "payment", MerchantCode: "fixture", MerchantName: "Synthetic", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "success", StatusVersion: 2, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	eventID := uuid.New().String()
	raw, _ := json.Marshal(testnotipay.Event(eventID, "payment.success", now, payment))
	signedNotipayRequest(t, f, scope.PortalID, raw, eventID, "synthetic", 204)
	return store, scope, intent
}

func TestFulfillmentPaidCheckoutAttemptsAtlasCreateOnceAndFinalizesAtomically(t *testing.T) {
	f := newCapacityFixture(t)
	store, scope, intent := paidCheckout(t, f)
	ctx := context.Background()
	var calls atomic.Int32
	fulfiller := checkout.NewFulfiller(f.pool, func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
		calls.Add(1)
		return transaction.CreatePortalInTx(ctx, tx, tenant, input)
	})
	for i := 0; i < 10; i++ {
		if err := fulfiller.Process(ctx, "portal_http", intent.ID); err != nil {
			t.Fatal(err)
		}
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "succeeded" || view.FulfillmentState != "ready" || view.APID == nil || !strings.HasPrefix(*view.APID, "AP") || len(*view.APID) != 28 || calls.Load() != 1 {
		t.Fatalf("paid checkout not fulfilled exactly one attempted create: state%s calls%d err%v", view.FulfillmentState, calls.Load(), err)
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["active_user_count"] != float64(1) || profile["reserved_count"] != float64(0) {
		t.Fatal("ready didn't atomically replace hold with actual user")
	}
	var total, itemPrice int64
	var grants int
	var unopened bool
	if err := f.pool.QueryRow(ctx, `SELECT t.total_price,i.price,(SELECT count(*) FROM portal_http.portal_access WHERE checkout_id=c.id),a.opened_at IS NULL
		FROM portal_http.portal_checkout c JOIN portal_http.transaction_ts t ON t.id=c.ap_id AND t.created_at=c.transaction_created_at JOIN portal_http.transaction_item_ts i ON i.transaction_id=t.id JOIN portal_http.portal_access a ON a.checkout_id=c.id WHERE c.id=$1`, intent.ID).Scan(&total, &itemPrice, &grants, &unopened); err != nil || total != 7037 || itemPrice != 7037 || grants != 1 || !unopened {
		t.Fatalf("ready partial effects or wrong final Notipay total: total%d item%d grants%d db%v", total, itemPrice, grants, err)
	}
	active, err := store.Active(ctx, scope)
	if err != nil || active.ID != intent.ID || active.FulfillmentState != "ready" {
		t.Fatalf("buyer cannot resume ready result after held flag cleared: %v", err)
	}
}

func TestFulfillmentConcurrentReplicasAttemptAtlasCreateOnce(t *testing.T) {
	f := newCapacityFixture(t)
	store, scope, intent := paidCheckout(t, f)
	ctx := context.Background()
	var calls atomic.Int32
	effect := func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
		calls.Add(1)
		return transaction.CreatePortalInTx(ctx, tx, tenant, input)
	}
	start := make(chan struct{})
	results := make(chan error, 8)
	var group sync.WaitGroup
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			results <- checkout.NewFulfiller(f.pool, effect).Process(ctx, "portal_http", intent.ID)
		}()
	}
	close(start)
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.FulfillmentState != "ready" || calls.Load() != 1 {
		t.Fatalf("replica duplicate invoked effect %d times, state%s err%v", calls.Load(), view.FulfillmentState, err)
	}
}

func TestFulfillmentKnownRollbackNeverRetriesAtlasEffect(t *testing.T) {
	for _, stage := range []string{"effect", "user", "ready", "access", "commit"} {
		t.Run(stage, func(t *testing.T) {
			f := newCapacityFixture(t)
			store, scope, intent := paidCheckout(t, f)
			ctx := context.Background()
			var calls atomic.Int32
			statements := map[string]string{
				"user":   `CREATE FUNCTION portal_http.synthetic_fulfill_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic user write'; END; $$; CREATE TRIGGER synthetic_fulfill_failure BEFORE INSERT ON portal_http.account_user FOR EACH ROW EXECUTE FUNCTION portal_http.synthetic_fulfill_failure()`,
				"ready":  `CREATE FUNCTION portal_http.synthetic_fulfill_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.fulfillment_state='ready' THEN RAISE EXCEPTION 'synthetic ready write'; END IF; RETURN NEW; END; $$; CREATE TRIGGER synthetic_fulfill_failure BEFORE UPDATE ON portal_http.portal_checkout FOR EACH ROW EXECUTE FUNCTION portal_http.synthetic_fulfill_failure()`,
				"access": `CREATE FUNCTION portal_http.synthetic_fulfill_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic access write'; END; $$; CREATE TRIGGER synthetic_fulfill_failure BEFORE INSERT ON portal_http.portal_access FOR EACH ROW EXECUTE FUNCTION portal_http.synthetic_fulfill_failure()`,
				"commit": `CREATE FUNCTION portal_http.synthetic_fulfill_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic commit rollback'; END; $$; CREATE CONSTRAINT TRIGGER synthetic_fulfill_failure AFTER INSERT ON portal_http.portal_access DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION portal_http.synthetic_fulfill_failure()`,
			}
			if sql := statements[stage]; sql != "" {
				if _, err := f.pool.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			fulfiller := checkout.NewFulfiller(f.pool, func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
				calls.Add(1)
				if stage == "effect" {
					return transaction.CreateResult{}, errors.New("synthetic definite effect failure")
				}
				return transaction.CreatePortalInTx(ctx, tx, tenant, input)
			})
			for i := 0; i < 10; i++ {
				if err := fulfiller.Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
			}
			view, err := store.Read(ctx, scope, intent.ID)
			if err != nil || view.PaymentState != "succeeded" || view.FulfillmentState != "failed" || view.APID != nil || calls.Load() != 1 || view.SupportReference == "" || view.Whatsapp == "" {
				t.Fatalf("paid+failed retried effect or lost receipt: state%s calls%d err%v", view.FulfillmentState, calls.Load(), err)
			}
			profile := f.request("GET", "/account-profile/1", "", 200)
			if profile["active_user_count"] != float64(0) || profile["reserved_count"] != float64(0) {
				t.Fatal("confirmed failure left user/held capacity")
			}
			var effects int
			if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.account_user)+(SELECT count(*) FROM portal_http.transaction_ts)+(SELECT count(*) FROM portal_http.transaction_item_ts)+(SELECT count(*) FROM portal_http.portal_access)`).Scan(&effects); err != nil || effects != 0 {
				t.Fatalf("partial effect after rollback: %d %v", effects, err)
			}
		})
	}
}

func TestFulfillmentStaleMarkerFencesWithoutAnotherCreateAttempt(t *testing.T) {
	f := newCapacityFixture(t)
	store, scope, intent := paidCheckout(t, f)
	ctx := context.Background()
	var calls atomic.Int32
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET fulfillment_state='attempting',attempt_token=$2,attempt_started_at=NOW()-INTERVAL '2 minutes',generation=1 WHERE id=$1`, intent.ID, uuid.New()); err != nil {
		t.Fatal(err)
	}
	fulfiller := checkout.NewFulfiller(f.pool, func(context.Context, pgx.Tx, string, transaction.PortalCreate) (transaction.CreateResult, error) {
		calls.Add(1)
		return transaction.CreateResult{}, nil
	})
	for i := 0; i < 10; i++ {
		if err := fulfiller.Process(ctx, "portal_http", intent.ID); err != nil {
			t.Fatal(err)
		}
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.FulfillmentState != "failed" || view.PaymentState != "succeeded" || calls.Load() != 0 {
		t.Fatal("stale persisted marker retried business effect")
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["reserved_count"] != float64(0) {
		t.Fatal("fenced no-result attempt didn't release")
	}
}

func TestFulfillmentConflictingAtlasOutcomeStaysUnknownAndHeldWithoutRetry(t *testing.T) {
	f := newCapacityFixture(t)
	store, scope, intent := paidCheckout(t, f)
	ctx := context.Background()
	var calls atomic.Int32
	// An operator/imported conflicting Atlas row is not enough evidence to
	// release a paid checkout, nor permission to attempt creation again.
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.transaction_ts(id,customer,platform,total_price) SELECT ap_id,'Synthetic conflict','portal',7037 FROM portal_http.portal_checkout WHERE id=$1;
		UPDATE portal_http.portal_checkout SET fulfillment_state='attempting',attempt_token=$2,attempt_started_at=NOW()-INTERVAL '2 minutes',generation=1 WHERE id=$1`, pgx.QueryExecModeSimpleProtocol, intent.ID, uuid.New()); err != nil {
		t.Fatal(err)
	}
	fulfiller := checkout.NewFulfiller(f.pool, func(context.Context, pgx.Tx, string, transaction.PortalCreate) (transaction.CreateResult, error) {
		calls.Add(1)
		return transaction.CreateResult{}, nil
	})
	for i := 0; i < 10; i++ {
		if err := fulfiller.Process(ctx, "portal_http", intent.ID); err != nil {
			t.Fatal(err)
		}
	}
	view, err := store.Read(ctx, scope, intent.ID)
	if err != nil || view.PaymentState != "succeeded" || view.FulfillmentState != "unknown" || view.APID != nil || calls.Load() != 0 || view.SupportReference == "" || view.Whatsapp == "" {
		t.Fatal("unknown outcome retried effect, exposed credentials/code or lost paid support")
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["reserved_count"] != float64(1) || profile["active_user_count"] != float64(0) {
		t.Fatal("unknown result released held capacity")
	}
}

func TestFulfillmentCannotCommitAfterRetentionCutoffCrossesDuringEffect(t *testing.T) {
	f := newCapacityFixture(t)
	_, _, intent := paidCheckout(t, f)
	ctx := context.Background()
	var calls atomic.Int32
	fulfiller := checkout.NewFulfiller(f.pool, func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
		calls.Add(1)
		result, err := transaction.CreatePortalInTx(ctx, tx, tenant, input)
		if err != nil {
			return result, err
		}
		// Pin the clock predicate to the elapsed side of its boundary inside B;
		// tests the late-finalization authorization, not cleanup's lock order.
		_, err = tx.Exec(ctx, `UPDATE portal_http.portal_checkout SET purge_after=clock_timestamp()-INTERVAL '1 second' WHERE id=$1`, intent.ID)
		return result, err
	})
	if err := fulfiller.Process(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	var effects int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.account_user)+(SELECT count(*) FROM portal_http.transaction_ts)+(SELECT count(*) FROM portal_http.portal_access)`).Scan(&effects); err != nil || effects != 0 {
		t.Fatalf("late finalization renewed expired entitlement: effects%d err%v", effects, err)
	}
}

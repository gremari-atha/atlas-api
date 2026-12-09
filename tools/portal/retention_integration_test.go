package portal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/modules/portal"
	"atlas-api/internal/modules/transaction"
	"atlas-api/internal/scheduler"
	"atlas-api/internal/testenv"
	"atlas-api/internal/testnotipay"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPortalCleanupWorkerStartupPurgesOldUnknownAndNeverReconstructsIt(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.account_user(name,status,account_id,account_profile_id) VALUES('Synthetic existing user','active',1,1)`); err != nil {
		t.Fatal(err)
	}
	f.request("POST", "/promo", `{"code":"KEEP10","discount_type":"percent","discount_value":10}`, 201)
	_, scope, intent := prepareCheckout(t, f, checkoutRedis(t))
	var reference string
	if err := f.pool.QueryRow(ctx, `UPDATE portal_http.portal_checkout SET payment_state='creation_unknown',purge_after=clock_timestamp()-INTERVAL '1 second' WHERE id=$1 RETURNING notipay_reference`, intent.ID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := scheduler.NewWorkerServer(os.Getenv("TEST_REDIS_URL"), f.pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var once sync.Once
	worker.SetPortalCleanup(func(ctx context.Context) error { err := h.Cleanup(ctx); once.Do(func() { done <- err }); return err })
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
		t.Fatal("startup didn't catch up overdue portal retention")
	}
	for i := 0; i < 3; i++ {
		if err := worker.HandlePortalCleanup(ctx, asynq.NewTask(scheduler.TypePortalCleanup, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkout.NewFulfiller(f.pool, nil).Process(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.ProcessDue(ctx); err != nil {
		t.Fatal(err)
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["active_user_count"] != float64(1) || profile["reserved_count"] != float64(0) {
		t.Fatal("administrative retention changed actual users or left old hold")
	}
	var operations, users, configs, promos int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_checkout)+(SELECT count(*) FROM portal_http.portal_reservation)+(SELECT count(*) FROM portal_http.portal_browser_link)+(SELECT count(*) FROM portal_http.portal_access)+(SELECT count(*) FROM portal_http.portal_webhook_event),
		(SELECT count(*) FROM portal_http.account_user),(SELECT count(*) FROM portal_http.portal_config),(SELECT count(*) FROM portal_http.portal_promo)`).Scan(&operations, &users, &configs, &promos); err != nil || operations != 0 || users != 1 || configs != 1 || promos != 1 {
		t.Fatalf("purge scope wrong ops%d users%d configs%d promos%d err%v", operations, users, configs, promos, err)
	}
	now := time.Now().UTC()
	payment := checkout.Payment{OrderID: testnotipay.Order(reference), ID: "synthetic-old-payment", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "success", StatusVersion: 2, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	eventID := uuid.New().String()
	raw, _ := json.Marshal(testnotipay.Event(eventID, "payment.success", now, payment))
	signedNotipayRequest(t, f, scope.PortalID, raw, eventID, "synthetic", 204)
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_checkout`).Scan(&operations); err != nil || operations != 0 {
		t.Fatal("old signed success recreated purged purchase")
	}
}

func TestPortalRetentionCalendarUTCYearIncludesLeapAndDSTBoundaries(t *testing.T) {
	f := newCapacityFixture(t)
	_, _, intent := prepareCheckout(t, f, checkoutRedis(t))
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL TIME ZONE 'America/New_York'`); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"2024-02-29T12:34:56Z", "2025-02-28T12:34:56Z"}, {"2023-03-01T12:34:56Z", "2024-03-01T12:34:56Z"}, {"2025-03-08T12:34:56Z", "2026-03-08T12:34:56Z"}} {
		at, err := time.Parse(time.RFC3339, pair[0])
		if err != nil {
			t.Fatal(err)
		}
		want, err := time.Parse(time.RFC3339, pair[1])
		if err != nil {
			t.Fatal(err)
		}
		var got time.Time
		if err := tx.QueryRow(ctx, `UPDATE portal_http.portal_checkout SET created_at=$1 WHERE id=$2 RETURNING purge_after`, at, intent.ID).Scan(&got); err != nil || !got.Equal(want) {
			t.Fatalf("calendarUTCyear %s got%s want%s err%v", pair[0], got, want, err)
		}
	}
	var ready time.Time
	if err := tx.QueryRow(ctx, `UPDATE portal_http.portal_checkout SET transaction_created_at='2024-02-29T12:34:56Z' WHERE id=$1 RETURNING purge_after`, intent.ID).Scan(&ready); err != nil || ready.UTC().Format(time.RFC3339) != "2025-02-28T12:34:56Z" {
		t.Fatalf("Atlas transaction anchor ignored %s err%v", ready, err)
	}
	if err := tx.QueryRow(ctx, `UPDATE portal_http.portal_checkout SET created_at='2020-01-01T00:00:00Z' WHERE id=$1 RETURNING purge_after`, intent.ID).Scan(&ready); err != nil || ready.UTC().Format(time.RFC3339) != "2025-02-28T12:34:56Z" {
		t.Fatal("ready retention moved back to original checkout anchor")
	}
}

func TestPortalCleanupAuthorizesSavedCutoffNotQueueDelivery(t *testing.T) {
	f := newCapacityFixture(t)
	store, _, intent := prepareCheckout(t, f, checkoutRedis(t))
	ctx := context.Background()
	if err := store.PurgeExpired(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("early delivery deleted live purchase")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET purge_after=clock_timestamp() WHERE id=$1`, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.PurgeExpired(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("elapsed saved cutoff not purged")
	}
}

func TestPortalCleanupExpiresShortLivedSecretsWithoutBreakingReplayOrRotatedIntegration(t *testing.T) {
	f := newCapacityFixture(t)
	crypto, id, ap := hotpAccess(t, f)
	ctx := context.Background()
	browser := otpAccessBrowser(t, f, f.pool, crypto, id, ap)
	body := `{"operation_id":"` + uuid.New().String() + `"}`
	browser.call("POST", "/checkouts/"+id+"/otp/copy", body, 200)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_hotp_operation SET expires_at=clock_timestamp()`); err != nil {
		t.Fatal(err)
	}
	// Keep the original direct FK and latest rotated credential of its own
	// retained integration, even after switching the current Notipay account.
	f.tenantRequest("PUT", `{"revision":2,"api_key":"rotated-original","webhook_secret":"rotated-original"}`, 200)
	f.tenantRequest("PUT", `{"revision":3,"merchant_code":"second","api_key":"synthetic-second","webhook_secret":"synthetic-second","new_integration":true}`, 200)
	f.tenantRequest("PUT", `{"revision":4,"api_key":"rotated-second","webhook_secret":"rotated-second"}`, 200)
	oldBrowser, recentBrowser := uuid.New(), uuid.New()
	if _, err := f.pool.Exec(ctx, `INSERT INTO master.portal_browser(id,token_hash,expires_at) VALUES($1,$2,clock_timestamp()-INTERVAL '1 hour'),($3,$4,clock_timestamp()+INTERVAL '1 hour')`, oldBrowser, bytes.Repeat([]byte{21}, 32), recentBrowser, bytes.Repeat([]byte{22}, 32)); err != nil {
		t.Fatal(err)
	}
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	var secret string
	if err := f.pool.QueryRow(ctx, `SELECT code_encrypted FROM portal_http.portal_hotp_operation WHERE checkout_id=$1`, id).Scan(&secret); err != nil || secret != "" {
		t.Fatal("expired encrypted HOTP code retained instead of safe tombstone")
	}
	browser.call("POST", "/checkouts/"+id+"/otp/copy", body, 410)
	var versions int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_payment_config`).Scan(&versions); err != nil || versions != 3 {
		t.Fatalf("retained integration rotation dependency lost/orphan kept: versions%d err%v", versions, err)
	}
	var portalID uuid.UUID
	var reference string
	if err := f.pool.QueryRow(ctx, `SELECT portal_id,notipay_reference FROM portal_http.portal_checkout WHERE id=$1`, id).Scan(&portalID, &reference); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	payment := checkout.Payment{OrderID: testnotipay.Order(reference), ID: "synthetic-post-cleanup", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "success", StatusVersion: 3, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}
	eventID := uuid.New().String()
	raw, _ := json.Marshal(testnotipay.Event(eventID, "payment.success", now, payment))
	signedNotipayRequest(t, f, portalID, raw, eventID, "rotated-original", 204)
	var accepted bool
	if err := f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM portal_http.portal_webhook_event WHERE event_id=$1)`, eventID).Scan(&accepted); err != nil || !accepted {
		t.Fatal("cleanup lost actual signature authorization of latest own-integration key")
	}
	var oldExists, currentExists bool
	if err := f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM master.portal_browser WHERE id=$1),EXISTS(SELECT 1 FROM master.portal_browser WHERE id=$2)`, oldBrowser, recentBrowser).Scan(&oldExists, &currentExists); err != nil || oldExists || !currentExists {
		t.Fatal("browser cleanup deleted live identity or kept expired orphan")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_access SET access_expires_at=clock_timestamp()-INTERVAL '1 second' WHERE checkout_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err := h.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	var operations int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_hotp_operation WHERE checkout_id=$1`, id).Scan(&operations); err != nil || operations != 0 {
		t.Fatal("elapsed HOTP tombstone not cleaned")
	}
}

func TestPortalCleanupBoundedBatchContinuesOnExistingTick(t *testing.T) {
	f := newCapacityFixture(t)
	_, _, intent := prepareCheckout(t, f, checkoutRedis(t))
	ctx := context.Background()
	// Clone only immutable control data in the disposable fixture. The batch
	// regression is about retained purchase cleanup, not fake account users.
	if _, err := f.pool.Exec(ctx, `CREATE TEMP TABLE synthetic_checkout (LIKE portal_http.portal_checkout INCLUDING DEFAULTS);
		INSERT INTO synthetic_checkout SELECT * FROM portal_http.portal_checkout WHERE id=$1;
		INSERT INTO portal_http.portal_checkout SELECT (jsonb_populate_record(NULL::portal_http.portal_checkout,to_jsonb(s)||jsonb_build_object(
		'id',gen_random_uuid(),'browser_id',gen_random_uuid(),'client_intent_key',gen_random_uuid()::text,'support_reference','AT-'||gen_random_uuid()::text,
		'ap_id','AP'||translate(upper(substr(md5(i::text),1,26)),'0189','GHIJ'),'notipay_reference','synthetic-batch-'||i,'notipay_idempotency_key','synthetic-key-'||i,
		'notipay_order_id','atlas-portal-'||md5(i::text),'notipay_request',jsonb_build_object('order_id','atlas-portal-'||md5(i::text)),
		'created_at',clock_timestamp()-INTERVAL '2 years'))).* FROM synthetic_checkout s CROSS JOIN generate_series(1,204) i;
		UPDATE portal_http.portal_checkout SET purge_after=clock_timestamp()-INTERVAL '1 second'`, pgx.QueryExecModeSimpleProtocol, intent.ID); err != nil {
		t.Fatal(err)
	}
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_checkout`).Scan(&remaining); err != nil || remaining != 5 {
		t.Fatalf("cleanup wasn't bounded200: remaining%d err%v", remaining, err)
	}
	if err := h.ProcessDue(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_checkout`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("backlog after bounded cleanup waits another full day instead of continuing")
	}
}

func TestPortalCleanupFencesPausedAttemptAndWaitsForLiveAtomicEffect(t *testing.T) {
	for _, stage := range []string{"after-marker", "before-effect-commit"} {
		t.Run(stage, func(t *testing.T) {
			f := newCapacityFixture(t)
			store, _, intent := paidCheckout(t, f)
			ctx := context.Background()
			reached, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			config, err := pgxpool.ParseConfig(testenv.DatabaseURL(t))
			if err != nil {
				t.Fatal(err)
			}
			config.ConnConfig.Tracer = &commitBarrier{stage: stage, reached: reached, release: release}
			pool, err := pgxpool.NewWithConfig(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { unblock(); pool.Close() }()
			var calls atomic.Int32
			effect := func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
				calls.Add(1)
				return transaction.CreatePortalInTx(ctx, tx, tenant, input)
			}
			done := make(chan error, 1)
			go func() { done <- checkout.NewFulfiller(pool, effect).Process(ctx, "portal_http", intent.ID) }()
			select {
			case <-reached:
			case <-time.After(5 * time.Second):
				t.Fatal("executor missed cleanup barrier")
			}
			if stage == "after-marker" {
				if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET purge_after=clock_timestamp()-INTERVAL '1 second' WHERE id=$1`, intent.ID); err != nil {
					t.Fatal(err)
				}
				if err := store.PurgeExpired(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
				defer cancel()
				if err := store.PurgeExpired(short, "portal_http", intent.ID); err == nil {
					t.Fatal("cleanup bypassed live B tenant lock")
				}
			}
			unblock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				if err := store.PurgeExpired(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
				if err := checkout.NewFulfiller(f.pool, effect).Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
			}
			var rows, users int
			if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_checkout),(SELECT count(*) FROM portal_http.account_user)`).Scan(&rows, &users); err != nil {
				t.Fatal(err)
			}
			want := 0
			if stage == "before-effect-commit" {
				want = 1
			}
			if rows != want || users != want || calls.Load() != int32(want) {
				t.Fatalf("purge fence %s rows%d users%d actual effect calls%d", stage, rows, users, calls.Load())
			}
		})
	}
}

func TestPortalRetentionDoesNotBlockActualTimescalePolicyOrDeleteLiveUser(t *testing.T) {
	f := newCapacityFixture(t)
	id, _ := readyAccessCheckout(t, f)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.transaction_ts(id,customer,platform,total_price,created_at) SELECT id,customer,platform,total_price,clock_timestamp()-INTERVAL '2 years' FROM portal_http.transaction_ts;
		INSERT INTO portal_http.transaction_item_ts(transaction_id,price,account_id,account_user_id,product_id,product_variant_id,created_at) SELECT transaction_id,price,account_id,account_user_id,product_id,product_variant_id,clock_timestamp()-INTERVAL '2 years' FROM portal_http.transaction_item_ts;
		DELETE FROM portal_http.transaction_ts WHERE created_at>clock_timestamp()-INTERVAL '1 year';
		DELETE FROM portal_http.transaction_item_ts WHERE created_at>clock_timestamp()-INTERVAL '1 year'`); err != nil {
		t.Fatal(err)
	}
	rows, err := f.pool.Query(ctx, `SELECT job_id FROM timescaledb_information.jobs WHERE hypertable_schema='portal_http' AND hypertable_name IN ('transaction_ts','transaction_item_ts') AND proc_name='policy_retention' ORDER BY job_id`)
	if err != nil {
		t.Fatal(err)
	}
	var jobs []int
	for rows.Next() {
		var job int
		if err := rows.Scan(&job); err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(jobs) != 2 {
		t.Fatalf("expected two actual native retention jobs: %v", err)
	}
	for _, job := range jobs {
		if _, err := f.pool.Exec(ctx, `CALL run_job($1)`, job); err != nil {
			t.Fatal(err)
		}
	}
	var history, users, controls int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.transaction_ts)+(SELECT count(*) FROM portal_http.transaction_item_ts),(SELECT count(*) FROM portal_http.account_user),(SELECT count(*) FROM portal_http.portal_checkout WHERE id=$1)+(SELECT count(*) FROM portal_http.portal_access WHERE checkout_id=$1)`, id).Scan(&history, &users, &controls); err != nil || history != 0 || users != 1 || controls != 2 {
		t.Fatalf("native policy blocked or wrong cascade history%d users%d controls%d err%v", history, users, controls, err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET transaction_created_at=clock_timestamp()-INTERVAL '2 years' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	store := checkout.NewStore(f.pool, nil)
	if err := store.PurgeExpired(ctx, "portal_http", uuid.MustParse(id)); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.account_user`).Scan(&users); err != nil || users != 1 {
		t.Fatal("purging old portal control deleted native user")
	}
}

func TestPortalCleanupConcurrentReplicasAndDeleteFaultAreAtomic(t *testing.T) {
	f := newCapacityFixture(t)
	_, _, intent := prepareCheckout(t, f, checkoutRedis(t))
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET purge_after=clock_timestamp()-INTERVAL '1 second' WHERE id=$1;
		CREATE FUNCTION portal_http.synthetic_purge_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic delete rollback'; END; $$;
		CREATE TRIGGER synthetic_purge_failure BEFORE DELETE ON portal_http.portal_browser_link FOR EACH ROW EXECUTE FUNCTION portal_http.synthetic_purge_failure()`, pgx.QueryExecModeSimpleProtocol, intent.ID); err != nil {
		t.Fatal(err)
	}
	store := checkout.NewStore(f.pool, nil)
	if err := store.PurgeExpired(ctx, "portal_http", intent.ID); err == nil {
		t.Fatal("injected child delete failure lost")
	}
	var generation int
	var holds bool
	if err := f.pool.QueryRow(ctx, `SELECT generation,holds_capacity FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&generation, &holds); err != nil || generation != 0 || !holds {
		t.Fatal("partial cleanup fence/hold after failed cascading delete")
	}
	if _, err := f.pool.Exec(ctx, `DROP TRIGGER synthetic_purge_failure ON portal_http.portal_browser_link`); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}})
			if err == nil {
				err = h.Cleanup(ctx)
			}
			results <- err
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	var controls int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_checkout)+(SELECT count(*) FROM portal_http.portal_reservation)+(SELECT count(*) FROM portal_http.portal_browser_link)`).Scan(&controls); err != nil || controls != 0 {
		t.Fatal("replica purge left partial controls")
	}
}

func TestPortalRetentionElapsedWhileWaitingCannotStartAtlasAttempt(t *testing.T) {
	f := newCapacityFixture(t)
	_, _, intent := paidCheckout(t, f)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET purge_after=clock_timestamp()+INTERVAL '1 second' WHERE id=$1`, intent.ID); err != nil {
		t.Fatal(err)
	}
	lock, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx)
	if _, err := lock.Exec(ctx, `SELECT id FROM master.tenant WHERE id='portal_http' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- checkout.NewFulfiller(f.pool, func(ctx context.Context, tx pgx.Tx, tenant string, input transaction.PortalCreate) (transaction.CreateResult, error) {
			calls.Add(1)
			return transaction.CreatePortalInTx(ctx, tx, tenant, input)
		}).Process(ctx, "portal_http", intent.ID)
	}()
	// Observe the actual blocked backend before crossing the saved deadline.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var waiting bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE 'SELECT id FROM master.tenant%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fulfiller didn't block on tenant")
		}
		time.Sleep(5 * time.Millisecond)
	}
	var cutoff time.Time
	if err := f.pool.QueryRow(ctx, `SELECT purge_after FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&cutoff); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(cutoff) + 20*time.Millisecond)
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var marker *uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT attempt_token FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&marker); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 || marker != nil {
		t.Fatal("expired purchase started Atlas attempt after tenant lock wait")
	}
}

func TestPortalCleanupWhileNotipayInFlightCannotRecreatePurgedControl(t *testing.T) {
	f := newCapacityFixture(t)
	store, _, intent := prepareCheckout(t, f, checkoutRedis(t))
	ctx := context.Background()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var providerCalls, effectCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		var request struct {
			Reference string `json:"reference_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(400)
			return
		}
		close(entered)
		<-release
		now := time.Now().UTC()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(testnotipay.Representation(checkout.Payment{OrderID: testnotipay.Order(request.Reference), ID: "synthetic-late-purged", Kind: "payment", MerchantCode: "fixture", Mode: "qris_payload", Reference: request.Reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "qr", Status: "success", StatusVersion: 2, CreatedAt: now, ExpiresAt: now.Add(time.Minute), CheckingEndsAt: now.Add(2 * time.Minute)}))
	}))
	defer server.Close()
	defer unblock()
	provider, err := checkout.NewNotipay(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	processor := checkout.NewProcessor(f.pool, provider, func(context.Context, string, uuid.UUID, uuid.UUID) (string, error) { return "synthetic", nil })
	done := make(chan error, 1)
	go func() { done <- processor.Process(ctx, "portal_http", intent.ID) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider call didn't reach barrier")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET purge_after=clock_timestamp() WHERE id=$1`, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.PurgeExpired(ctx, "portal_http", intent.ID); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := processor.Process(ctx, "portal_http", intent.ID); err != nil {
			t.Fatal(err)
		}
		if err := checkout.NewFulfiller(f.pool, func(context.Context, pgx.Tx, string, transaction.PortalCreate) (transaction.CreateResult, error) {
			effectCalls.Add(1)
			return transaction.CreateResult{}, nil
		}).Process(ctx, "portal_http", intent.ID); err != nil {
			t.Fatal(err)
		}
	}
	var operations int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_checkout)+(SELECT count(*) FROM portal_http.portal_reservation)+(SELECT count(*) FROM portal_http.account_user)`).Scan(&operations); err != nil || operations != 0 || providerCalls.Load() != 1 || effectCalls.Load() != 0 {
		t.Fatalf("late payment reconstructed control/effect ops%d providerCalls%d effectCalls%d err%v", operations, providerCalls.Load(), effectCalls.Load(), err)
	}
}

func TestPortalCleanupRechecksBrowserExpiryAfterConcurrentRenewal(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	id := uuid.New()
	if _, err := f.pool.Exec(ctx, `INSERT INTO master.portal_browser(id,token_hash,expires_at) VALUES($1,$2,clock_timestamp()-INTERVAL '1 second')`, id, bytes.Repeat([]byte{23}, 32)); err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE master.portal_browser SET expires_at=clock_timestamp()+INTERVAL '1 hour' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: "https://portal.example.test", CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h.Cleanup(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var waiting bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE 'DELETE FROM master.portal_browser%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cleanup didn't wait for browser renewal")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err := f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM master.portal_browser WHERE id=$1 AND expires_at>clock_timestamp())`, id).Scan(&exists); err != nil || !exists {
		t.Fatal("cleanup deleted renewed browser after row lock wait")
	}
}

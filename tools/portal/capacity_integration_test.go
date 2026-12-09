package portal_test

import (
	"context"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/account"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/modules/email"
	"atlas-api/internal/modules/transaction"
	"atlas-api/internal/scheduler"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
)

func newCapacityFixture(t *testing.T) *catalogFixture {
	f := newTransactionFixture(t)
	account.NewAccountHandler(f.pool, nil).RegisterRoutes(f.routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	email.NewEmailHandler(f.pool, nil, nil).RegisterRoutes(f.routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	f.tenantRequest("PUT", `{"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","api_key":"synthetic","webhook_secret":"synthetic","merchant_code":"fixture","revision":0}`, 200)
	f.request("POST", "/platform-product", `{"platform":"portal","name":"Synthetic listing","product_variant_id":"1","portal":{"active":true}}`, 201)
	return f
}

func TestCapacityAdminCannotInvalidateHeldProfileOrAncestors(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=1`); err != nil {
		t.Fatal(err)
	}
	checkout := capacityCheckout(t, f)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []struct{ method, path, body string }{
		{"PATCH", "/account-profile/1", `{"max_user":0}`},
		{"PATCH", "/account-profile/1", `{"allow_generate":false}`},
		{"PATCH", "/account/1", `{"status":"disable"}`},
		{"PATCH", "/account/1", `{"account_password":"changed"}`},
		{"PATCH", "/account/1", `{"status":"ready","account_password":"early-reset"}`},
		{"PATCH", "/account/1", `{"email_id":"999"}`},
		{"PATCH", "/account/1", `{"product_variant_id":"999"}`},
		{"PATCH", "/account/1", `{"batch_end_date":"2027-01-01T00:00:00Z"}`},
		{"PATCH", "/account/1/freeze", `{"duration":60000}`},
		{"PATCH", "/account/1/modifier", `{"modifier":[{"modifier_id":"netflixResetPassword","action":"ADD"}]}`},
		{"PATCH", "/product-variant/1", `{"cooldown":3600000}`},
		{"PATCH", "/product-variant/1", `{"interval":7200000}`},
		{"PATCH", "/email/1", `{"email":"changed@example.test"}`},
		{"DELETE", "/account-profile/1", ""},
		{"DELETE", "/account/1", ""},
		{"DELETE", "/product-variant/1", ""},
		{"DELETE", "/product/1", ""},
		{"DELETE", "/email/1", ""},
	} {
		t.Run(operation.path+operation.body, func(t *testing.T) {
			previous := f.t
			f.t = t
			defer func() { f.t = previous }()
			f.request(operation.method, operation.path, operation.body, 409)
		})
	}
	f.request("PATCH", "/account-profile/1", `{"name":"Safe renamed","max_user":2}`, 200)
	f.request("PATCH", "/account/1", `{"pinned":true}`, 200)
	f.request("PATCH", "/product-variant/1", `{"base_price":9000,"duration":7200000}`, 200)
}

// Seed an immutable synthetic payment intent, never contact a payment provider.
func capacityCheckout(t *testing.T, f *catalogFixture) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := f.pool.Exec(context.Background(), `INSERT INTO portal_http.portal_checkout(id,portal_id,browser_id,client_intent_key,intent_hash,support_reference,ap_id,listing_id,product_variant_id,customer_name,snapshot,quote_hash,payment_config_id,notipay_scope_id,notipay_reference,notipay_idempotency_key,notipay_request,principal,payment_state,purge_after,notipay_order_id)
		SELECT $1::uuid,portal_id,$1::uuid,($1::uuid)::text,'x',($1::uuid)::text,$2,1,1,'Synthetic','{}','x',current_payment_config_id,$1::uuid,($1::uuid)::text,($1::uuid)::text,jsonb_build_object('order_id',$3::text),7000,'creating',NOW()+INTERVAL '1 year',$3 FROM portal_http.portal_config`, id, "AP"+base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(id[:]), "atlas-portal-"+strings.ReplaceAll(id.String(), "-", ""))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestCapacityHeldSlotConstrainsNormalManualWriter(t *testing.T) {
	f := newCapacityFixture(t)
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.account_profile SET max_user=3;
		INSERT INTO portal_http.account_user(name,status,account_id,account_profile_id,created_at) VALUES('Existing','active',1,1,NOW()-INTERVAL '1 hour')`); err != nil {
		t.Fatal(err)
	}
	checkout := capacityCheckout(t, f)
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO portal_http.portal_reservation(id,checkout_id,profile_id,account_id,variant_id,historical_profile_id,historical_account_id,historical_variant_id,state) VALUES($1,$1,1,1,1,1,1,1,'held')`, checkout); err != nil {
		t.Fatal(err)
	}
	before := f.request("GET", "/account-profile/1", "", 200)
	if before["active_user_count"] != float64(1) || before["reserved_count"] != float64(1) || before["physical_free_count"] != float64(1) || before["normal_add_allowed"] != true {
		t.Fatal("cap3 actual1held1 should allow one normal addition")
	}
	f.request("POST", "/account-user", `{"name":"Normal allowed","product_variant_id":"1","account_profile_id":"1"}`, 201)
	f.request("POST", "/account-user", `{"name":"Must not steal held slot","product_variant_id":"1","account_profile_id":"1"}`, 409)
	after := f.request("GET", "/account-profile/1", "", 200)
	if after["normal_add_allowed"] != false || after["physical_free_count"] != float64(0) {
		t.Fatal("Reserved full profile still offered add")
	}
	var actual, held int
	if err := f.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM portal_http.account_user WHERE status='active'),(SELECT count(*) FROM portal_http.portal_reservation WHERE state='held')`).Scan(&actual, &held); err != nil || actual != 2 || held != 1 {
		t.Fatalf("capacity invariant actual%d held%d err%v", actual, held, err)
	}
}

func TestCapacityReserveConcreteProfileAndReleaseExplicitly(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=3;UPDATE portal_http.product_variant SET cooldown=3600000`); err != nil {
		t.Fatal(err)
	}
	first, second := capacityCheckout(t, f), capacityCheckout(t, f)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	held, err := accountselection.Reserve(ctx, tx, "portal_http", first, 1)
	if err != nil || held.ProfileID != 1 || held.AccountID != 1 {
		t.Fatalf("concrete reserve %v %v", held, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	f.request("POST", "/account-user", `{"name":"Cooldown hold cannot be bypassed","product_variant_id":"1","account_profile_id":"1"}`, 409)
	tx, err = f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	_, err = accountselection.Reserve(ctx, tx, "portal_http", second, 1)
	if !errors.Is(err, accountselection.ErrReservedCapacity) {
		t.Fatalf("positive cooldown allowed second checkout: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err = f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := accountselection.EndReservation(ctx, tx, "portal_http", first, "released", "synthetic_no_payment"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	f.request("POST", "/account-user", `{"name":"Released slot available","product_variant_id":"1","account_profile_id":"1"}`, 201)
	var terminal bool
	if err := f.pool.QueryRow(ctx, `SELECT state='released' AND profile_id IS NULL AND account_id IS NULL AND variant_id IS NULL AND historical_profile_id=1 AND ended_at IS NOT NULL FROM portal_http.portal_reservation WHERE checkout_id=$1`, first).Scan(&terminal); err != nil || !terminal {
		t.Fatal("terminal history retained live FK")
	}
}

func TestCapacityHeldSlotAlsoProtectsLegacyTransactionAndReactivation(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=1;INSERT INTO portal_http.account_user(name,status,account_id,account_profile_id) VALUES('Inactive','expired',1,1)`); err != nil {
		t.Fatal(err)
	}
	checkout := capacityCheckout(t, f)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	manual := f.request("POST", "/transaction", `{"id":"normal-held","customer":"Synthetic","platform":"Shopee","items":[{"product_variant_id":"1","account_profile_id":"1"}]}`, 200)
	if manual["transaction"] != nil || manual["account_user"].([]any)[0].(map[string]any)["availability_status"] != "NOT_AVAILABLE" {
		t.Fatal("manual reserved selection must retain typed legacy business failure")
	}
	f.request("PATCH", "/account-user/1", `{"status":"active"}`, 409)
	result := f.request("POST", "/transaction", `{"id":"auto-held","customer":"Synthetic","platform":"Shopee","items":[{"product_variant_id":"1"}]}`, 200)
	if result["transaction"] != nil || result["account_user"].([]any)[0].(map[string]any)["availability_status"] != "NOT_AVAILABLE" {
		t.Fatal("automatic legacy business failure contract lost")
	}
}

func TestCapacityProfileProjectionShowsActualHeldAndCooldownReason(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=3;UPDATE portal_http.product_variant SET cooldown=3600000`); err != nil {
		t.Fatal(err)
	}
	checkout := capacityCheckout(t, f)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []map[string]any{f.request("GET", "/account-profile/1", "", 200), f.request("GET", "/account-profile?account_id=1", "", 200)["data"].([]any)[0].(map[string]any), f.request("GET", "/account/1", "", 200)["profile"].([]any)[0].(map[string]any)} {
		if profile["active_user_count"] != float64(0) || profile["reserved_count"] != float64(1) || profile["physical_free_count"] != float64(2) || profile["normal_add_allowed"] != false || profile["block_reason"] != "reservation_cooldown" {
			t.Fatalf("incorrect held projection: %v", profile)
		}
		reservations := profile["reservations"].([]any)
		if len(reservations) != 1 || reservations[0].(map[string]any)["support_reference"] != checkout.String() {
			t.Fatal("Reserved slot missing actual safe support reference")
		}
		encoded, _ := json.Marshal(profile)
		if strings.Contains(string(encoded), `"ap_id"`) {
			t.Fatal("profile reservation exposed claim secret")
		}
	}
}

func TestCapacityNaturalDisableWaitsForTenantLockButDoesNotWaitForHold(t *testing.T) {
	f := newCapacityFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	checkout := capacityCheckout(t, f)
	tx, err := accountselection.Begin(ctx, f.pool, "portal_http")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err = accountselection.Begin(ctx, f.pool, "portal_http")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// Constructor parses options only; do not Start any Redis consumer/bot.
	worker, err := scheduler.NewWorkerServer("redis://127.0.0.1:16379", f.pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"tenant_id":"portal_http","data":{"accountId":"1"}}`)
	done := make(chan error, 1)
	go func() { done <- worker.HandleSubsEndDisable(ctx, asynq.NewTask(scheduler.TypeSubsEndDisable, body)) }()
	select {
	case err := <-done:
		t.Fatalf("natural writer skipped capacity lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("natural lifecycle blocked indefinitely by held reservation")
	}
	var disabled bool
	if err := f.pool.QueryRow(ctx, `SELECT status='disable' AND EXISTS(SELECT 1 FROM portal_http.portal_reservation WHERE state='held') FROM portal_http.account WHERE id=1`).Scan(&disabled); err != nil || !disabled {
		t.Fatal("natural disable extended eligibility or released ambiguous hold")
	}
	failedTx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer failedTx.Rollback(ctx)
	_, err = transaction.CreatePortalInTx(ctx, failedTx, "portal_http", transaction.PortalCreate{CheckoutID: checkout, ID: "AP" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(checkout[:]), Customer: "Synthetic", VariantID: 1, ProfileID: 1, Total: 7037, DurationMillis: 3600000})
	if !errors.Is(err, transaction.ErrUnavailable) {
		t.Fatal("naturally disabled held account was fulfilled")
	}
}

func TestCapacityConcurrentLastSlotHasOneWinner(t *testing.T) {
	for _, normal := range []bool{false, true} {
		t.Run(fmt.Sprint("normal=", normal), func(t *testing.T) {
			f := newCapacityFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=1`); err != nil {
				t.Fatal(err)
			}
			first, second := capacityCheckout(t, f), capacityCheckout(t, f)
			start := make(chan struct{})
			results := make(chan bool, 2)
			for i, checkout := range []uuid.UUID{first, second} {
				go func() {
					<-start
					if normal && i == 1 {
						r := httptest.NewRequest("POST", "/account-user", strings.NewReader(`{"name":"Race normal","product_variant_id":"1","account_profile_id":"1"}`))
						r.Header.Set("Authorization", "VC "+f.token)
						r.Header.Set("x-tenant-id", "portal_http")
						w := httptest.NewRecorder()
						f.router.ServeHTTP(w, r)
						results <- w.Code == 201
						return
					}
					tx, err := f.pool.Begin(ctx)
					if err != nil {
						results <- false
						return
					}
					defer tx.Rollback(ctx)
					_, err = accountselection.Reserve(ctx, tx, "portal_http", checkout, 1)
					if err == nil {
						err = tx.Commit(ctx)
					}
					results <- err == nil
				}()
			}
			close(start)
			wins := 0
			for range 2 {
				select {
				case won := <-results:
					if won {
						wins++
					}
				case <-ctx.Done():
					t.Fatal("last-slot race deadlocked")
				}
			}
			if wins != 1 {
				t.Fatalf("last slot winners%d want1", wins)
			}
			var occupancy int
			if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.account_user WHERE status='active')+(SELECT count(*) FROM portal_http.portal_reservation WHERE state='held')`).Scan(&occupancy); err != nil || occupancy != 1 {
				t.Fatal("last-slot invariant violated")
			}
		})
	}
}

func TestCapacityTrustedCreateConsumesOnlyItsOwnHeldUnitAtomically(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=2`); err != nil {
		t.Fatal(err)
	}
	first, second := capacityCheckout(t, f), capacityCheckout(t, f)
	for _, checkout := range []uuid.UUID{first, second} {
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	input := transaction.PortalCreate{CheckoutID: first, ID: "AP" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(first[:]), Customer: "Synthetic", VariantID: 1, ProfileID: 1, Total: 7037, DurationMillis: 3600000}
	wrong := input
	wrong.CheckoutID = second
	wrongTx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer wrongTx.Rollback(ctx)
	if _, err := transaction.CreatePortalInTx(ctx, wrongTx, "portal_http", wrong); err == nil {
		t.Fatal("trusted create used another checkout's held unit")
	}
	if err := wrongTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for _, commit := range []bool{false, true} {
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		result, err := transaction.CreatePortalInTx(ctx, tx, "portal_http", input)
		if err != nil || len(result.Users) != 1 {
			t.Fatalf("held creation %v", err)
		}
		if commit {
			err = tx.Commit(ctx)
		} else {
			err = tx.Rollback(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		var held, active int
		if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.portal_reservation WHERE state='held'),(SELECT count(*) FROM portal_http.account_user WHERE status='active')`).Scan(&held, &active); err != nil {
			t.Fatal(err)
		}
		if (!commit && (held != 2 || active != 0)) || (commit && (held != 1 || active != 1)) {
			t.Fatalf("atomic consume held%d active%d commit%v", held, active, commit)
		}
	}
	f.request("POST", "/account-user", `{"name":"Other reservation protected","product_variant_id":"1","account_profile_id":"1"}`, 409)
}

func TestCapacityNaturalBatchResetDoesNotExtendAccountForHold(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	checkout := capacityCheckout(t, f)
	tx, err := accountselection.Begin(ctx, f.pool, "portal_http")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE portal_http.account SET batch_end_date=NOW()-INTERVAL '1 second' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// The existing Netflix bot reports a completed natural reset using this
	// authenticated PATCH shape. Do not extend a completed batch for a hold.
	f.request("PATCH", "/account/1", `{"status":"ready","account_password":"synthetic-natural-reset"}`, 200)
	var held int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.portal_reservation WHERE state='held'`).Scan(&held); err != nil || held != 1 {
		t.Fatal("natural reset decided payment outcome")
	}
}

func TestCapacitySelectionDistributionIncludesHeldOccupancy(t *testing.T) {
	for _, method := range []string{"fill-first", "round-robin"} {
		t.Run(method, func(t *testing.T) {
			f := newCapacityFixture(t)
			ctx := context.Background()
			if _, err := f.pool.Exec(ctx, `UPDATE portal_http.product_variant SET account_fill_method=$1`, method); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.email(email,password) VALUES('second@example.test','synthetic');
			INSERT INTO portal_http.account(account_password,subscription_expiry,status,billing,email_id,product_variant_id) VALUES('synthetic',NOW()+INTERVAL '1 year','ready','manual',2,1);
			INSERT INTO portal_http.account_profile(name,max_user,allow_generate,account_id) VALUES('Second',5,true,2)`); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				checkout := capacityCheckout(t, f)
				tx, err := f.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				held, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1)
				if err != nil {
					t.Fatal(err)
				}
				want := int64(1)
				if i == 1 && method == "round-robin" {
					want = 2
				}
				if held.AccountID != want {
					t.Fatalf("%s hold%d account%d want%d", method, i, held.AccountID, want)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCapacityPastPaymentDeadlineStaysHeldAndPublicCountsRemainPrivate(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	checkout := capacityCheckout(t, f)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=1`); err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_checkout SET payment_state='verifying',expires_at=NOW()-INTERVAL '1 hour',checking_ends_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, checkout); err != nil {
		t.Fatal(err)
	}
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
	r := httptest.NewRequest("GET", "/_portal-api/v1/portals/capacity-shop/listings/1", nil)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"available":false`) {
		t.Fatal("public stock ignored held after checking deadline")
	}
	for _, secret := range []string{"reserved_count", "active_user_count", "profile_id", "support_reference", "ap_id"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("public stock leaked tenant reservation counts/references")
		}
	}
	f.request("POST", "/account-user", `{"name":"Past deadline cannot steal","product_variant_id":"1","account_profile_id":"1"}`, 409)
	tx, err = f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := accountselection.EndReservation(ctx, tx, "portal_http", checkout, "released", "synthetic_final"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	f.request("DELETE", "/account-profile/1", "", 204)
	var terminal bool
	if err := f.pool.QueryRow(ctx, `SELECT historical_profile_id=1 AND profile_id IS NULL FROM portal_http.portal_reservation WHERE checkout_id=$1`, checkout).Scan(&terminal); err != nil || !terminal {
		t.Fatal("terminal history blocked operational profile deletion")
	}
}

func TestCapacityAdminRacesCannotInvalidateNewHold(t *testing.T) {
	for _, operation := range []struct{ method, path, body string }{
		{"PATCH", "/account-profile/1", `{"max_user":0}`}, {"PATCH", "/account/1/freeze", `{"duration":60000}`},
		{"PATCH", "/account/1", `{"email_id":"999"}`}, {"PATCH", "/product-variant/1", `{"cooldown":3600000}`}, {"PATCH", "/email/1", `{"email":"changed@example.test"}`},
		{"DELETE", "/account-profile/1", ""}, {"DELETE", "/account/1", ""}, {"DELETE", "/product-variant/1", ""}, {"DELETE", "/product/1", ""}, {"DELETE", "/email/1", ""},
	} {
		t.Run(operation.path, func(t *testing.T) {
			f := newCapacityFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			checkout := capacityCheckout(t, f)
			tx, err := accountselection.Begin(ctx, f.pool, "portal_http")
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			done := make(chan int, 1)
			go func() {
				r := httptest.NewRequest(operation.method, operation.path, strings.NewReader(operation.body)).WithContext(ctx)
				r.Header.Set("Authorization", "VC "+f.token)
				r.Header.Set("x-tenant-id", "portal_http")
				w := httptest.NewRecorder()
				f.router.ServeHTTP(w, r)
				done <- w.Code
			}()
			select {
			case code := <-done:
				t.Fatalf("admin skipped lock code%d", code)
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case code := <-done:
				if code != 409 {
					t.Fatalf("admin invalidated raced hold code%d", code)
				}
			case <-ctx.Done():
				t.Fatal("admin race deadlocked")
			}
		})
	}
}

func TestCapacityCatalogReadDoesNotTakeMutationLockAfterSnapshot(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true}`, 200)
	tx, err := accountselection.Begin(ctx, f.pool, "portal_http")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	requestCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	r := httptest.NewRequest("GET", "/_portal-api/v1/portals/capacity-shop/catalog", nil).WithContext(requestCtx)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("observation blocked by mutation lock: code%d body%s", w.Code, w.Body.String())
	}
}

func TestCapacityReservedBusinessFailurePreservesLegacyPartialMultiItem(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET max_user=1;INSERT INTO portal_http.account_profile(name,max_user,allow_generate,account_id) VALUES('Other normal profile',1,true,1)`); err != nil {
		t.Fatal(err)
	}
	checkout := capacityCheckout(t, f)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	created := f.request("POST", "/transaction", `{"id":"partial-held","customer":"Synthetic","platform":"Shopee","items":[{"product_variant_id":"1","account_profile_id":"2"},{"product_variant_id":"1","account_profile_id":"1"}]}`, 201)
	if created["transaction"].(map[string]any)["total_price"] != float64(7000) || len(created["account_user"].([]any)) != 2 || created["account_user"].([]any)[1].(map[string]any)["availability_status"] != "NOT_AVAILABLE" {
		t.Fatal("held selection changed legacy partial result")
	}
}

func TestCapacityNoHeldManualReadModelPreservesExplicitPlacementPolicy(t *testing.T) {
	f := newCapacityFixture(t)
	if _, err := f.pool.Exec(context.Background(), `UPDATE portal_http.account_profile SET allow_generate=false;UPDATE portal_http.product_variant SET cooldown=3600000`); err != nil {
		t.Fatal(err)
	}
	profile := f.request("GET", "/account-profile/1", "", 200)
	if profile["normal_add_allowed"] != true {
		t.Fatal("read model disabled legacy explicit manual placement without a hold")
	}
	f.request("POST", "/account-user", `{"name":"Legacy manual","product_variant_id":"1","account_profile_id":"1"}`, 201)
}

func TestCapacityOtherNormalWritersSerializeBeforeMutation(t *testing.T) {
	for _, operation := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/account-profile", `{"name":"New profile","max_user":1,"allow_generate":true,"account_id":"1"}`, 201},
		{"POST", "/account", `{"account_password":"synthetic","subscription_expiry":"2027-12-03T00:00:00Z","status":"ready","billing":"manual","email_id":"2","product_variant_id":"1","profile":[]}`, 201},
		{"DELETE", "/account-user/1", "", 204},
		{"PATCH", "/account/1/unfreeze", "", 204},
	} {
		t.Run(operation.path, func(t *testing.T) {
			f := newCapacityFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.email(email,password) VALUES('new-account@example.test','synthetic');INSERT INTO portal_http.account_user(name,status,account_id,account_profile_id) VALUES('Expired','expired',1,1)`); err != nil {
				t.Fatal(err)
			}
			tx, err := accountselection.Begin(ctx, f.pool, "portal_http")
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			done := make(chan int, 1)
			go func() {
				r := httptest.NewRequest(operation.method, operation.path, strings.NewReader(operation.body)).WithContext(ctx)
				r.Header.Set("Authorization", "VC "+f.token)
				r.Header.Set("x-tenant-id", "portal_http")
				w := httptest.NewRecorder()
				f.router.ServeHTTP(w, r)
				done <- w.Code
			}()
			select {
			case code := <-done:
				t.Fatalf("writer skipped lock code%d", code)
			case <-time.After(100 * time.Millisecond):
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case code := <-done:
				if code != operation.want {
					t.Fatalf("writer after lock code%d want%d", code, operation.want)
				}
			case <-ctx.Done():
				t.Fatal("writer remained blocked")
			}
		})
	}
}

func TestCapacityReservationTerminalTransitionsDoNotReopen(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	checkout := capacityCheckout(t, f)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for i := 0; i < 2; i++ {
		held, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1)
		if err != nil || held.ProfileID != 1 {
			t.Fatal("idempotent reserve changed binding")
		}
	}
	for i := 0; i < 2; i++ {
		if err := accountselection.EndReservation(ctx, tx, "portal_http", checkout, "released", "synthetic_final"); err != nil {
			t.Fatal(err)
		}
	}
	if err := accountselection.EndReservation(ctx, tx, "portal_http", checkout, "consumed", "wrong_outcome"); err == nil {
		t.Fatal("terminal reservation changed outcome")
	}
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err == nil {
		t.Fatal("terminal reservation reopened")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCapacityConsumeWriteFailureRollsBackUserTransactionAndHeldUnit(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	checkout := capacityCheckout(t, f)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", checkout, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `CREATE FUNCTION portal_http.synthetic_consume_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic consume failure'; END; $$;
		CREATE TRIGGER synthetic_consume_failure BEFORE UPDATE ON portal_http.portal_reservation FOR EACH ROW EXECUTE FUNCTION portal_http.synthetic_consume_failure()`); err != nil {
		t.Fatal(err)
	}
	tx, err = f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	_, err = transaction.CreatePortalInTx(ctx, tx, "portal_http", transaction.PortalCreate{CheckoutID: checkout, ID: "AP" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(checkout[:]), Customer: "Synthetic", VariantID: 1, ProfileID: 1, Total: 7037, DurationMillis: 3600000})
	if err == nil {
		t.Fatal("failed consume write was ignored")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var effects, held int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.account_user)+(SELECT count(*) FROM portal_http.transaction_ts)+(SELECT count(*) FROM portal_http.transaction_item_ts),(SELECT count(*) FROM portal_http.portal_reservation WHERE state='held')`).Scan(&effects, &held); err != nil || effects != 0 || held != 1 {
		t.Fatalf("consume fault effects%d held%d err%v", effects, held, err)
	}
}

func TestCapacityGuardDatabaseFailureIsNotReportedAsReserved(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE portal_http.portal_reservation IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []struct{ method, path, body string }{{"PATCH", "/account-profile/1", `{"max_user":4}`}, {"POST", "/account-user", `{"name":"Synthetic","product_variant_id":"1","account_profile_id":"1"}`}} {
		requestCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		r := httptest.NewRequest(operation.method, operation.path, strings.NewReader(operation.body)).WithContext(requestCtx)
		r.Header.Set("Authorization", "VC "+f.token)
		r.Header.Set("x-tenant-id", "portal_http")
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r)
		cancel()
		if w.Code != 503 {
			t.Fatalf("guard DB failure got%d want503: %s", w.Code, w.Body.String())
		}
	}
}

package portal_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/modules/transaction"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func newTransactionFixture(t *testing.T) *catalogFixture {
	f := newCatalogFixture(t)
	transaction.NewTransactionHandler(f.pool, nil).RegisterRoutes(f.routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO portal_http.email(email,password) VALUES('transaction@example.test','synthetic-only');
		INSERT INTO portal_http.account(account_password,subscription_expiry,status,billing,email_id,product_variant_id) VALUES('synthetic-only',NOW()+INTERVAL '1 year','ready','manual',1,1);
		INSERT INTO portal_http.account_profile(name,max_user,allow_generate,account_id) VALUES('Synthetic profile',5,true,1)`); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestTransactionLegacyPartialPriceAndIdempotentReadContract(t *testing.T) {
	f := newTransactionFixture(t)
	body := `{"id":"legacy-fixed-id","customer":"Synthetic buyer","platform":"Shopee","items":[{"product_variant_id":"1"},{"product_variant_id":"1","account_profile_id":"1","price":1234},{"product_variant_id":"999999"}]}`
	created := f.request("POST", "/transaction", body, 201)
	sale := created["transaction"].(map[string]any)
	if sale["total_price"] != float64(8234) || len(sale["items"].([]any)) != 2 || len(created["account_user"].([]any)) != 3 {
		t.Fatalf("legacy partial/override contract changed: %v", created)
	}
	users := created["account_user"].([]any)
	if users[0].(map[string]any)["account"] == nil || users[2].(map[string]any)["availability_status"] != "NOT_AVAILABLE" {
		t.Fatal("legacy response nested account or business failure missing")
	}
	resumed := f.request("POST", "/transaction", body, 200)
	if resumed["transaction"].(map[string]any)["total_price"] != float64(8234) || len(resumed["account_user"].([]any)) != 2 {
		t.Fatal("legacy idempotent read recreated or changed transaction")
	}
	var count int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM portal_http.account_user`).Scan(&count); err != nil || count != 2 {
		t.Fatal("idempotent read created another user")
	}
	read := f.request("GET", "/transaction/legacy-fixed-id", "", 200)
	encoded, _ := json.Marshal(read)
	if len(encoded) == 0 || read["id"] != "legacy-fixed-id" {
		t.Fatal("legacy GET shape changed")
	}
}

func TestTransactionAllSelectionFailuresRemainLegacy200WithoutEffects(t *testing.T) {
	f := newTransactionFixture(t)
	result := f.request("POST", "/transaction", `{"id":"no-capacity","customer":"Synthetic","platform":"Shopee","items":[{"product_variant_id":"99999"}]}`, 200)
	if result["transaction"] != nil || len(result["account_user"].([]any)) != 1 || result["account_user"].([]any)[0].(map[string]any)["availability_status"] != "NOT_AVAILABLE" {
		t.Fatal("all-failure legacy200 contract changed")
	}
	var count int
	if err := f.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM portal_http.account_user)+(SELECT count(*) FROM portal_http.transaction_ts)+(SELECT count(*) FROM portal_http.transaction_item_ts)`).Scan(&count); err != nil || count != 0 {
		t.Fatal("selection failure committed effects")
	}
}

func TestTransactionTenantCannotCreatePortalNamespace(t *testing.T) {
	f := newTransactionFixture(t)
	for _, body := range []string{
		`{"id":"APAAAAAAAAAAAAAAAAAAAAAAAAAA","customer":"Synthetic","platform":"Shopee","items":[{"product_variant_id":"1"}]}`,
		`{"id":"ordinary-id","customer":"Synthetic","platform":"portal","items":[{"product_variant_id":"1"}]}`,
	} {
		f.request("POST", "/transaction", body, 422)
	}
	f.request("POST", "/transaction", `{"id":"normal-id","customer":"Synthetic","platform":"Shopee","items":[{"product_variant_id":"1"}]}`, 201)
	f.request("PATCH", "/transaction/normal-id", `{"platform":"portal"}`, 422)
}

func TestTransactionTrustedPortalEffectsParticipateInCallerTransaction(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	checkout := capacityCheckout(t, f)
	reserveTx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reserveTx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, reserveTx, "portal_http", checkout, 1); err != nil {
		t.Fatal(err)
	}
	if err := reserveTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var ap string
	if err := f.pool.QueryRow(ctx, `SELECT ap_id FROM portal_http.portal_checkout WHERE id=$1`, checkout).Scan(&ap); err != nil {
		t.Fatal(err)
	}
	request := transaction.PortalCreate{CheckoutID: checkout, ID: ap, Customer: "Synthetic portal buyer", VariantID: 1, ProfileID: 1, Total: 7037, DurationMillis: 7200000}
	for _, commit := range []bool{false, true} {
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		result, err := transaction.CreatePortalInTx(ctx, tx, "portal_http", request)
		if err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		if result.Transaction == nil || result.Transaction.Platform != "portal" || result.Transaction.TotalPrice != 7037 || len(result.Users) != 1 || result.Users[0].AccountProfileID != 1 {
			t.Fatal("trusted snapshot result incorrect")
		}
		expiry := result.Users[0].ExpiredAt
		if expiry == nil || expiry.Sub(result.Users[0].CreatedAt) < 119*time.Minute || expiry.Sub(result.Users[0].CreatedAt) > 121*time.Minute {
			t.Fatal("trusted duration snapshot ignored")
		}
		if commit {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
		var count int
		if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.account_user)+(SELECT count(*) FROM portal_http.transaction_ts)+(SELECT count(*) FROM portal_http.transaction_item_ts)`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		want := 0
		if commit {
			want = 3
		}
		if count != want {
			t.Fatalf("caller atomicity got%d want%d", count, want)
		}
	}
}

func TestTransactionSQLFailuresRollBackAllRequiredEffects(t *testing.T) {
	for _, point := range []struct{ table, action string }{{"account_user", "INSERT"}, {"account", "UPDATE"}, {"transaction_ts", "INSERT"}, {"transaction_item_ts", "INSERT"}} {
		t.Run(point.table, func(t *testing.T) {
			f := newTransactionFixture(t)
			if _, err := f.pool.Exec(context.Background(), fmt.Sprintf(`CREATE FUNCTION portal_http.synthetic_fail_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic required write failure'; END; $$;
				CREATE TRIGGER synthetic_fail_write BEFORE %s ON portal_http.%s FOR EACH ROW EXECUTE FUNCTION portal_http.synthetic_fail_write()`, point.action, point.table)); err != nil {
				t.Fatal(err)
			}
			f.request("POST", "/transaction", `{"id":"faulted-create","customer":"Synthetic","platform":"Shopee","items":[{"product_variant_id":"1","account_profile_id":"1"}]}`, 500)
			var count int
			if err := f.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM portal_http.account_user)+(SELECT count(*) FROM portal_http.transaction_ts)+(SELECT count(*) FROM portal_http.transaction_item_ts)`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("partial required effects after%s: count%d err%v", point.table, count, err)
			}
		})
	}
}

func TestTransactionProjectionFailureNeverRepeatsCommittedEffects(t *testing.T) {
	f := newTransactionFixture(t)
	ctx := context.Background()
	const role = "portal_projection_test"
	if _, err := f.pool.Exec(ctx, `CREATE ROLE portal_projection_test NOLOGIN;
		GRANT USAGE ON SCHEMA master,portal_http TO portal_projection_test;
		GRANT SELECT,UPDATE ON master.tenant TO portal_projection_test;
		GRANT SELECT,INSERT,UPDATE ON ALL TABLES IN SCHEMA portal_http TO portal_projection_test;
		GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA portal_http TO portal_projection_test;
		REVOKE SELECT ON portal_http.account FROM portal_projection_test;
		GRANT SELECT(id,subscription_expiry,status,billing,batch_start_date,batch_end_date,email_id,product_variant_id,label,freeze_until,pinned,created_at,updated_at) ON portal_http.account TO portal_projection_test`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.pool.Exec(ctx, `DROP OWNED BY portal_projection_test;DROP ROLE portal_projection_test`); err != nil {
			t.Error(err)
		}
	})
	config := f.pool.Config().Copy()
	config.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, err := c.Exec(ctx, `SET ROLE `+role); return err }
	limited, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer limited.Close()
	router := chi.NewRouter()
	transaction.NewTransactionHandler(limited, nil).RegisterRoutes(router, middleware.NewAuthMiddleware(limited, "synthetic-superadmin"))
	f.router = router
	body := `{"id":"committed-despite-read-failure","customer":"Synthetic","platform":"Shopee","items":[{"product_variant_id":"1","account_profile_id":"1"}]}`
	created := f.request("POST", "/transaction", body, 201)
	if created["projection_incomplete"] != true || created["transaction"].(map[string]any)["id"] != "committed-despite-read-failure" {
		t.Fatal("committed write concealed by projection failure")
	}
	resumed := f.request("POST", "/transaction", body, 503)
	if resumed["committed"] != true {
		t.Fatal("read failure was not distinguished from failed create")
	}
	var count int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM portal_http.account_user`).Scan(&count); err != nil || count != 1 {
		t.Fatal("projection retry recreated user")
	}
}

package accountselection_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/account"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/modules/product"
	"atlas-api/internal/modules/transaction"
	"atlas-api/internal/testenv"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Run with ATLAS_TEST_DATABASE_URL pointing to a disposable PostgreSQL database.
// Each fixture owns a unique tenant schema; no application data is used.
type fixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	schema string
	router http.Handler
	token  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	url := testenv.DatabaseURL(t)
	f := &fixture{t: t, schema: fmt.Sprintf("fill_test_%d", time.Now().UnixNano())}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = f.schema + ",public"
	f.pool, err = pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM master.tenant WHERE id = $1`, f.schema)
		_, _ = f.pool.Exec(context.Background(), `DROP SCHEMA `+pgx.Identifier{f.schema}.Sanitize()+` CASCADE`)
		f.pool.Close()
	})
	f.exec(`CREATE SCHEMA ` + pgx.Identifier{f.schema}.Sanitize())
	f.exec(`CREATE SCHEMA IF NOT EXISTS master;
		CREATE TABLE IF NOT EXISTS master.tenant (id TEXT PRIMARY KEY, secret TEXT NOT NULL, api_key TEXT)`)
	f.exec(`INSERT INTO master.tenant (id, secret) VALUES ($1, 'fill-test-secret')`, f.schema)
	for _, name := range []string{"000001_init_functions", "000002_email", "000003_product", "000004_account", "000005_transaction"} {
		sql := f.migration(name + ".up.sql")
		// Hypertable storage/retention does not affect selection. Keep the real
		// table definitions while allowing these tests on plain PostgreSQL too.
		var lines []string
		for _, line := range strings.Split(sql, "\n") {
			if !strings.HasPrefix(line, "SELECT create_hypertable") && !strings.HasPrefix(line, "SELECT add_retention_policy") {
				lines = append(lines, line)
			}
		}
		f.exec(strings.Join(lines, "\n"))
	}
	// Create an old variant before migrating to test the backfill as well.
	f.exec(`INSERT INTO product (name) VALUES ('Product');
		INSERT INTO product_variant (name, duration, interval, cooldown, base_price, product_id)
		VALUES ('Variant', 3600000, 3600000, 0, 10000, 1)`)
	f.exec(f.migration("000015_account_fill_method.up.sql"))
	// The selector now observes real held reservations. Use the actual control
	// schema even in no-held legacy fixtures, not a stub reservation table.
	for _, name := range []string{"000007_email_forward", "000016_portal", "000017_media_ready_references"} {
		var lines []string
		for _, line := range strings.Split(f.migration(name+".up.sql"), "\n") {
			if !strings.HasPrefix(line, "SELECT create_hypertable") && !strings.HasPrefix(line, "SELECT add_retention_policy") {
				lines = append(lines, line)
			}
		}
		f.exec(strings.Join(lines, "\n"))
	}
	f.exec(`INSERT INTO email (email, password) VALUES ('a@test.invalid', 'secret'), ('b@test.invalid', 'secret');
		INSERT INTO account (account_password, subscription_expiry, status, email_id, product_variant_id)
		VALUES ('secret', NOW() + INTERVAL '1 year', 'ready', 1, 1), ('secret', NOW() + INTERVAL '1 year', 'ready', 2, 1);
		INSERT INTO account_profile (name, max_user, account_id) VALUES ('A', 5, 1), ('B', 5, 2)`)
	f.exec(`UPDATE account SET billing = 'manual'`)
	r := chi.NewRouter()
	auth := middleware.NewAuthMiddleware(f.pool, "unused")
	product.NewProductHandler(f.pool).RegisterRoutes(r, auth)
	account.NewAccountHandler(f.pool, nil).RegisterRoutes(r, auth)
	transaction.NewTransactionHandler(f.pool, nil).RegisterRoutes(r, auth)
	f.router = r
	f.token, err = jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"tenant_id": f.schema, "role": "TENANT",
	}).SignedString([]byte("fill-test-secret"))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) migration(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", "tenant", name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) users(profileID, count int) {
	f.t.Helper()
	f.exec(`INSERT INTO account_user (name, status, account_profile_id, account_id, created_at)
		SELECT 'Existing', 'active', ap.id, ap.account_id, NOW() - INTERVAL '1 day'
		FROM account_profile ap, generate_series(1, $2::int) WHERE ap.id = $1`, profileID, count)
}

func (f *fixture) request(method, path, body string, wantStatus int) map[string]any {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "VC "+f.token)
	req.Header.Set("x-tenant-id", f.schema)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	if w.Code != wantStatus {
		f.t.Fatalf("%s %s: status %d, want %d: %s", method, path, w.Code, wantStatus, w.Body.String())
	}
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		f.t.Fatal(err)
	}
	return result
}

func TestSelectionPolicies(t *testing.T) {
	cases := []struct {
		name, method string
		setup        func(*fixture)
		wantAccount  int64
		wantStatus   string
	}{
		{"fill-first keeps occupied account", "fill-first", func(f *fixture) { f.users(2, 2) }, 2, "available"},
		{"fill-first chooses most occupied account", "fill-first", func(f *fixture) { f.users(1, 1); f.users(2, 3) }, 2, "available"},
		{"fill-first prefers occupied profile over empty profile", "fill-first", func(f *fixture) {
			f.exec(`UPDATE account_profile SET max_user = 1 WHERE id = 1;
				INSERT INTO account_profile (name, max_user, account_id) VALUES ('Empty', 5, 1)`)
			f.users(1, 1)
			f.users(2, 1)
		}, 2, "available"},
		{"fill-first chooses tighter profile when account counts tie", "fill-first", func(f *fixture) {
			f.exec(`UPDATE account_profile SET max_user = 2 WHERE id = 2`)
			f.users(1, 1)
			f.users(2, 1)
		}, 2, "available"},
		{"round-robin chooses empty account", "round-robin", func(f *fixture) { f.users(2, 2) }, 1, "available"},
		{"round-robin chooses fewest users", "round-robin", func(f *fixture) { f.users(1, 3); f.users(2, 1) }, 2, "available"},
		{"round-robin counts all profiles", "round-robin", func(f *fixture) {
			f.exec(`INSERT INTO account_profile (name, max_user, allow_generate, account_id) VALUES ('Manual', 5, false, 1)`)
			f.users(3, 3)
			f.users(2, 1)
		}, 2, "available"},
		{"round-robin counts full profiles", "round-robin", func(f *fixture) {
			f.exec(`INSERT INTO account_profile (name, max_user, account_id) VALUES ('Full', 3, 1)`)
			f.users(3, 3)
			f.users(2, 1)
		}, 2, "available"},
		{"round-robin ignores inactive users", "round-robin", func(f *fixture) {
			f.users(1, 4)
			f.exec(`UPDATE account_user SET status = 'expired'`)
			f.users(2, 1)
		}, 1, "available"},
		{"round-robin compares count not percentage", "round-robin", func(f *fixture) {
			f.exec(`UPDATE account_profile SET max_user = 100 WHERE id = 2`)
			f.users(1, 1)
			f.users(2, 2)
		}, 1, "available"},
		{"skip disabled account", "round-robin", func(f *fixture) { f.exec(`UPDATE account SET status = 'disable' WHERE id = 1`) }, 2, "available"},
		{"skip frozen account", "round-robin", func(f *fixture) { f.exec(`UPDATE account SET freeze_until = NOW() + INTERVAL '1 day' WHERE id = 1`) }, 2, "available"},
		{"skip disallowed profile", "round-robin", func(f *fixture) { f.exec(`UPDATE account_profile SET allow_generate = false WHERE id = 1`) }, 2, "available"},
		{"skip full account", "round-robin", func(f *fixture) { f.users(1, 5) }, 2, "available"},
		{"skip cooldown despite lower occupancy", "round-robin", func(f *fixture) {
			f.users(1, 1)
			f.users(2, 2)
			f.exec(`UPDATE product_variant SET cooldown = 3600000;
				UPDATE account_user SET created_at = NOW() WHERE account_id = 1`)
		}, 2, "available"},
		{"report all cooldown", "round-robin", func(f *fixture) {
			f.users(1, 1)
			f.users(2, 1)
			f.exec(`UPDATE product_variant SET cooldown = 3600000;
				UPDATE account_user SET created_at = NOW()`)
		}, 1, "cooldown"},
		{"deterministic tie", "round-robin", func(f *fixture) {}, 1, "available"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.exec(`UPDATE product_variant SET account_fill_method = $1`, tt.method)
			tt.setup(f)
			tx, err := f.pool.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			got, err := accountselection.Select(context.Background(), tx, f.schema, 1)
			if err != nil {
				t.Fatal(err)
			}
			if got.AccountID != tt.wantAccount || got.Status != tt.wantStatus {
				t.Fatalf("got %+v, want account %d, status %s", got, tt.wantAccount, tt.wantStatus)
			}
		})
	}
}

func TestVariantFillMethodCRUD(t *testing.T) {
	f := newFixture(t)
	if got := f.request("GET", "/product-variant/1", "", 200); got["account_fill_method"] != "fill-first" {
		t.Fatalf("old variant was not backfilled: %v", got)
	}
	f.request("PATCH", "/product-variant/1", `{"account_fill_method":"round-robin"}`, 200)
	if got := f.request("PATCH", "/product-variant/1", `{"name":"Renamed"}`, 200); got["account_fill_method"] != "round-robin" {
		t.Fatalf("omitted method changed stored policy: %v", got)
	}
	for _, path := range []string{"/product-variant/1", "/product/1", "/product", "/product-variant"} {
		got := f.request("GET", path, "", 200)
		data, _ := json.Marshal(got)
		if !strings.Contains(string(data), `"account_fill_method":"round-robin"`) {
			t.Fatalf("%s did not return method: %s", path, data)
		}
	}
	f.request("POST", "/platform-product", `{"name":"Mapped","platform":"manual","product_variant_id":"1"}`, 201)
	for _, call := range []struct{ method, path, body string }{
		{"GET", "/platform-product", ""},
		{"GET", "/platform-product/1", ""},
		{"PATCH", "/platform-product/1", `{"name":"Mapped edit"}`},
	} {
		got := f.request(call.method, call.path, call.body, 200)
		data, _ := json.Marshal(got)
		if !strings.Contains(string(data), `"account_fill_method":"round-robin"`) {
			t.Fatalf("%s did not return nested method: %s", call.path, data)
		}
	}
	for _, method := range []string{"fill-first", "round-robin", ""} {
		body := fmt.Sprintf(`{"name":"New-%s","duration":1000,"interval":1000,"cooldown":1000,"product_id":"1"`, method)
		if method != "" {
			body += fmt.Sprintf(`,"account_fill_method":%q`, method)
		}
		got := f.request("POST", "/product-variant", body+`}`, 201)
		if got["account_fill_method"] != accountselection.DefaultMethod(method) {
			t.Fatalf("unexpected create method: %v", got)
		}
	}
	got := f.request("POST", "/product/with-variant", `{"name":"Nested","variants":[
		{"name":"Default","duration":1000,"interval":1000,"cooldown":1000},
		{"name":"Balanced","duration":1000,"interval":1000,"cooldown":1000,"account_fill_method":"round-robin"}]}`, 201)
	variants := got["variants"].([]any)
	if variants[0].(map[string]any)["account_fill_method"] != "fill-first" || variants[1].(map[string]any)["account_fill_method"] != "round-robin" {
		t.Fatalf("nested methods not persisted: %v", got)
	}
	f.request("PATCH", "/product-variant/1", `{"account_fill_method":"random"}`, 400)
	f.request("PATCH", "/product-variant/1", `{"account_fill_method":""}`, 400)
	f.request("POST", "/product-variant", `{"name":"Invalid","duration":1000,"interval":1000,"cooldown":1000,"product_id":"1","account_fill_method":"random"}`, 400)
	f.request("POST", "/product/with-variant", `{"name":"Invalid","variants":[{"name":"Invalid","duration":1000,"interval":1000,"cooldown":1000,"account_fill_method":"random"}]}`, 400)
	if _, err := f.pool.Exec(context.Background(), `UPDATE product_variant SET account_fill_method = 'random' WHERE id = 1`); err == nil {
		t.Fatal("database accepted an invalid fill method")
	}
}

func TestGenerateUserUsesVariantPolicy(t *testing.T) {
	for _, method := range []string{"fill-first", "round-robin"} {
		for _, path := range []string{"/account-user", "/transaction"} {
			t.Run(method+path, func(t *testing.T) {
				f := newFixture(t)
				f.exec(`UPDATE product_variant SET account_fill_method = $1`, method)
				f.users(2, 1)
				f.exec(`INSERT INTO account_profile (name, max_user, account_id) VALUES ('A2', 5, 1), ('B2', 5, 2)`)
				body := `{"name":"Customer","product_variant_id":"1"}`
				if path == "/transaction" {
					body = `{"customer":"Customer","platform":"manual","items":[{"product_variant_id":"1","price":10000},{"product_variant_id":"1","price":10000}]}`
				}
				f.request("POST", path, body, 201)
				var first, second int
				if err := f.pool.QueryRow(context.Background(), `SELECT COUNT(*) FILTER (WHERE account_id = 1), COUNT(*) FILTER (WHERE account_id = 2) FROM account_user WHERE name = 'Customer'`).Scan(&first, &second); err != nil {
					t.Fatal(err)
				}
				want := 1
				if path == "/transaction" {
					want = 2
				}
				if method == "fill-first" && (first != 0 || second != want) || method == "round-robin" && (first != want || second != 0) {
					t.Fatalf("generated counts: account A=%d B=%d for %s", first, second, method)
				}
			})
		}
	}
}

func TestRoundRobinBalancesRepeatedSelections(t *testing.T) {
	f := newFixture(t)
	f.exec(`UPDATE product_variant SET account_fill_method = 'round-robin'`)
	f.exec(`INSERT INTO account_profile (name, max_user, account_id) VALUES ('A2', 5, 1), ('B2', 5, 2)`)
	f.request("POST", "/transaction", `{"customer":"Customer","platform":"manual","items":[
		{"product_variant_id":"1"},{"product_variant_id":"1"},{"product_variant_id":"1"},{"product_variant_id":"1"}]}`, 201)
	var balanced bool
	if err := f.pool.QueryRow(context.Background(), `SELECT COUNT(*) = 2 AND MIN(n) = 2 AND MAX(n) = 2
		FROM (SELECT COUNT(*) n FROM account_user GROUP BY account_id) counts`).Scan(&balanced); err != nil || !balanced {
		t.Fatalf("batch generation did not balance: %v", err)
	}
}

func TestConcurrentAutomaticPlacements(t *testing.T) {
	f := newFixture(t)
	f.exec(`UPDATE product_variant SET account_fill_method = 'round-robin'; UPDATE account_profile SET max_user = 1`)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer tx.Rollback(context.Background())
			candidate, err := accountselection.Select(ctx, tx, f.schema, 1)
			if err == nil {
				_, err = tx.Exec(ctx, `INSERT INTO account_user (name, status, account_id, account_profile_id) VALUES ('Concurrent', 'active', $1, $2)`, candidate.AccountID, candidate.ProfileID)
			}
			if err == nil {
				err = tx.Commit(ctx)
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var accounts int
	if err := f.pool.QueryRow(context.Background(), `SELECT COUNT(DISTINCT account_id) FROM account_user`).Scan(&accounts); err != nil || accounts != 2 {
		t.Fatalf("concurrent placements did not use separate accounts: %d, %v", accounts, err)
	}
}

func TestNoCandidateAndManualPlacement(t *testing.T) {
	f := newFixture(t)
	f.exec(`UPDATE product_variant SET account_fill_method = 'round-robin';
		UPDATE account_profile SET allow_generate = false`)
	f.request("POST", "/account-user", `{"name":"Automatic","product_variant_id":"1"}`, 400)
	// The configured automatic policy must not override an explicit profile.
	f.request("POST", "/account-user", `{"name":"Manual","product_variant_id":"1","account_profile_id":"2"}`, 201)
	var accountID int64
	if err := f.pool.QueryRow(context.Background(), `SELECT account_id FROM account_user WHERE name = 'Manual'`).Scan(&accountID); err != nil || accountID != 2 {
		t.Fatalf("manual placement changed: %d, %v", accountID, err)
	}
}

func TestSelectionIsScopedToVariant(t *testing.T) {
	f := newFixture(t)
	f.exec(`INSERT INTO product_variant (name, duration, interval, cooldown, product_id, account_fill_method)
		VALUES ('Other', 1000, 1000, 0, 1, 'round-robin');
		UPDATE account SET product_variant_id = 2 WHERE id = 1;
		UPDATE product_variant SET account_fill_method = 'round-robin' WHERE id = 1`)
	f.users(2, 2)
	f.request("POST", "/account-user", `{"name":"Scoped","product_variant_id":"1"}`, 201)
	var accountID int64
	if err := f.pool.QueryRow(context.Background(), `SELECT account_id FROM account_user WHERE name = 'Scoped'`).Scan(&accountID); err != nil || accountID != 2 {
		t.Fatalf("selected another variant's account: %d, %v", accountID, err)
	}
}

func TestFillMethodMigrationRollback(t *testing.T) {
	f := newFixture(t)
	f.exec(f.migration("000015_account_fill_method.down.sql"))
	var exists bool
	if err := f.pool.QueryRow(context.Background(), `SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = 'product_variant' AND column_name = 'account_fill_method'
	)`, f.schema).Scan(&exists); err != nil || exists {
		t.Fatalf("method column remains after rollback: %v", err)
	}
	f.exec(f.migration("000015_account_fill_method.up.sql"))
	var method string
	if err := f.pool.QueryRow(context.Background(), `SELECT account_fill_method FROM product_variant WHERE id = 1`).Scan(&method); err != nil || method != "fill-first" {
		t.Fatalf("migration did not restore the default: %s, %v", method, err)
	}
}

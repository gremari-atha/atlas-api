package portal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/product"
	"atlas-api/internal/modules/tenant"
	"atlas-api/internal/testenv"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// This is a baseline characterization at production HTTP/migration seams,
// not a new portal implementation or a mock of tenant provisioning.
func TestHarnessSchemaAndShopeeContract(t *testing.T) {
	dbURL := testenv.DatabaseURL(t)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	sandbox := t.TempDir()
	if err := os.Symlink(filepath.Join(root, "migrations"), filepath.Join(sandbox, "migrations")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sandbox) // Tenant provisioning requires migrations/; no .env here.
	t.Setenv("DATABASE_URL", dbURL)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal("cannot open disposable database")
	}
	defer pool.Close()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM master.tenant WHERE id='portal_baseline'; DROP SCHEMA IF EXISTS portal_baseline CASCADE`)
	}()
	var database, extension, postgres string
	if err := pool.QueryRow(ctx, `SELECT current_database(), extversion, current_setting('server_version') FROM pg_extension WHERE extname='timescaledb'`).Scan(&database, &extension, &postgres); err != nil {
		t.Fatal("real TimescaleDB extension is required", err)
	}
	if database != "atlas_portal_test" || extension == "" {
		t.Fatal("not the required disposable TimescaleDB")
	}
	t.Logf("PostgreSQL %s; TimescaleDB %s; database isolation verified", postgres, extension)
	router := chi.NewRouter()
	auth := middleware.NewAuthMiddleware(pool, "synthetic-superadmin-only")
	tenant.NewTenantHandler(pool).RegisterRoutes(router, auth)
	product.NewProductHandler(pool).RegisterRoutes(router, auth)
	sign := func(role, tenantID, secret string) string {
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"role": role, "tenant_id": tenantID}).SignedString([]byte(secret))
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	request := func(path string, body []byte, token string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "VC "+token)
		req.Header.Set("x-tenant-id", "portal_baseline")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s status %d, want %d: %s", path, response.Code, want, response.Body.String())
		}
		return response.Body.Bytes()
	}
	request("/tenant", []byte(`{"id":"portal_baseline","secret":"synthetic-tenant-only"}`),
		sign("SUPERADMIN", "", "synthetic-superadmin-only"), http.StatusCreated)
	var version int
	var dirty bool
	if err := pool.QueryRow(ctx, `SELECT version,dirty FROM portal_baseline.schema_migrations`).Scan(&version, &dirty); err != nil || dirty || version < 15 {
		t.Fatalf("new tenant migration incomplete: version=%d dirty=%v err=%v", version, dirty, err)
	}
	var hypertables int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM timescaledb_information.hypertables WHERE hypertable_schema='portal_baseline'`).Scan(&hypertables); err != nil || hypertables < 2 {
		t.Fatalf("real tenant hypertables missing: %d, %v", hypertables, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO portal_baseline.product(name) VALUES ('Synthetic');
		INSERT INTO portal_baseline.product_variant(name,duration,interval,cooldown,product_id) VALUES ('One hour',3600000,3600000,0,1);
		INSERT INTO portal_baseline.platform_product(platform,name,variant,product_variant_id) VALUES ('Shopee','Example item','30 days',1),('Shopee','No variant',NULL,1)`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"resolve", "by-names"} {
		data, err := os.ReadFile(filepath.Join(root, "tools", "portal", "testdata", "shopee-"+name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var golden struct {
			Request  json.RawMessage `json:"request"`
			Response json.RawMessage `json:"response"`
		}
		if err := json.Unmarshal(data, &golden); err != nil {
			t.Fatal(err)
		}
		actual := request("/platform-product/"+name, golden.Request,
			sign("USER", "portal_baseline", "synthetic-tenant-only"), http.StatusOK)
		var got, want any
		if json.Unmarshal(actual, &got) != nil || json.Unmarshal(golden.Response, &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s golden mismatch: got %s, want %s", name, actual, golden.Response)
		}
	}
	// Exercise the actual tenant CLI too; no-op replay must preserve Shopee data.
	binary := filepath.Join(sandbox, "migrate")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, "./cmd/migrate")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("migrator build: %v: %s", err, output)
	}
	command := exec.CommandContext(ctx, binary, "tenant", "up")
	command.Dir = sandbox
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("tenant migration CLI: %v: %s", err, output)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM portal_baseline.platform_product WHERE platform='Shopee'`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("tenant CLI changed Shopee fixture: %d %v", count, err)
	}
}

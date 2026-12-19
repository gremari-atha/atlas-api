package portal_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"atlas-api/internal/modules/tenant"
	"atlas-api/internal/testenv"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPortalSchemaUpgradePreservesShopee(t *testing.T) {
	dbURL := testenv.DatabaseURL(t)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal("cannot open test database")
	}
	defer pool.Close()
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM master.tenant WHERE id='portal_upgrade'; DROP SCHEMA IF EXISTS portal_upgrade CASCADE`)
	}()
	sandbox := t.TempDir()
	old := filepath.Join(sandbox, "migrations", "tenant")
	if err := os.MkdirAll(old, 0700); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(filepath.Join(root, "migrations", "tenant"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.Compare(file.Name()[:6], "000015") <= 0 {
			if err := os.Symlink(filepath.Join(root, "migrations", "tenant", file.Name()), filepath.Join(old, file.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Chdir(sandbox)
	if _, err := pool.Exec(ctx, `INSERT INTO master.tenant(id,secret) VALUES('portal_upgrade','synthetic'); CREATE SCHEMA portal_upgrade`); err != nil {
		t.Fatal(err)
	}
	if err := tenant.RunTenantMigrations(dbURL, "portal_upgrade"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO portal_upgrade.product(name) VALUES ('Legacy');
		INSERT INTO portal_upgrade.product_variant(name,duration,interval,cooldown,product_id) VALUES ('Legacy variant',3600000,3600000,0,1);
		INSERT INTO portal_upgrade.platform_product(platform,name,variant,product_variant_id) VALUES ('Shopee','Legacy Shopee',NULL,1)`); err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.Compare(file.Name()[:6], "000015") > 0 {
			if err := os.Symlink(filepath.Join(root, "migrations", "tenant", file.Name()), filepath.Join(old, file.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	binary := filepath.Join(sandbox, "migrate")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, "./cmd/migrate")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("migrator build failed: %v %s", err, output)
	}
	command := exec.CommandContext(ctx, binary, "tenant", "up")
	command.Dir = sandbox
	command.Env = append(os.Environ(), "DATABASE_URL="+dbURL)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("all-tenant CLI upgrade failed: %v %s", err, output)
	}
	for _, table := range []string{"master.portal_registry", "master.portal_browser", "portal_upgrade.portal_config",
		"portal_upgrade.portal_checkout", "portal_upgrade.portal_reservation", "portal_upgrade.portal_access"} {
		var present bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&present); err != nil || !present {
			t.Fatalf("required portal table %s missing: %v", table, err)
		}
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM portal_upgrade.platform_product WHERE platform='Shopee' AND name='Legacy Shopee' AND variant IS NULL`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("legacy Shopee row changed: %d %v", count, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM portal_upgrade.platform_product WHERE platform='portal'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("migration must not backfill portal listings: %d %v", count, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO portal_upgrade.platform_product(platform,name,product_variant_id) VALUES('portal','Portal listing',1);
		INSERT INTO portal_upgrade.platform_product_portal(platform_product_id) VALUES(2)`); err != nil {
		t.Fatalf("valid portal extension rejected outside tenant search_path: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO portal_upgrade.platform_product_portal(platform_product_id) VALUES(1)`); err == nil {
		t.Fatal("Shopee row accepted a portal extension")
	}
	if _, err := pool.Exec(ctx, `UPDATE portal_upgrade.platform_product SET platform='other' WHERE id=1`); err == nil {
		t.Fatal("platform identity changed")
	}
	// Prove additive rollback/reapply on disposable data; never production down.
	if _, err := pool.Exec(ctx, `DELETE FROM portal_upgrade.platform_product_portal;DELETE FROM portal_upgrade.platform_product WHERE platform='portal'`); err != nil {
		t.Fatal(err)
	}
	for _, migration := range []string{"000020_portal_redesign_features.down", "000019_portal_notipay_v2.down", "000018_portal_retention.down", "000017_media_ready_references.down", "000016_portal.down", "000016_portal.up", "000017_media_ready_references.up", "000018_portal_retention.up", "000019_portal_notipay_v2.up", "000020_portal_redesign_features.up"} {
		data, err := os.ReadFile(filepath.Join(root, "migrations", "tenant", migration+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SET LOCAL search_path TO portal_upgrade, public`); err == nil {
			_, err = tx.Exec(ctx, string(data))
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal("portal down/reapply failed", err)
		}
		if tx.Commit(ctx) != nil {
			t.Fatal("portal down/reapply commit failed")
		}
	}
	var badForeignKeys, controlHypertables int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint c JOIN pg_class child ON child.oid=c.conrelid JOIN pg_namespace n ON n.oid=child.relnamespace JOIN pg_class parent ON parent.oid=c.confrelid WHERE c.contype='f' AND n.nspname='portal_upgrade' AND child.relname LIKE 'portal_%' AND parent.relname IN ('transaction_ts','transaction_item_ts')`).Scan(&badForeignKeys); err != nil || badForeignKeys != 0 {
		t.Fatal("portal control foreign keys can block transaction retention")
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM timescaledb_information.hypertables WHERE hypertable_schema='portal_upgrade' AND hypertable_name LIKE 'portal_%'`).Scan(&controlHypertables); err != nil || controlHypertables != 0 {
		t.Fatal("portal control data must use ordinary tables")
	}
	// Exercise master down/up in a dedicated scratch schema so existing tenant
	// references and global synthetic browser records are not discarded.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `CREATE SCHEMA portal_master_rollback;SET LOCAL search_path TO portal_master_rollback,public;CREATE TABLE tenant(id VARCHAR PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	for _, direction := range []string{"up", "down", "up"} {
		data, err := os.ReadFile(filepath.Join(root, "migrations", "master", "000009_portal_registry."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, string(data)); err != nil {
			t.Fatalf("master migration %s failed: %v", direction, err)
		}
	}
	for _, direction := range []string{"up", "down", "up"} {
		data, err := os.ReadFile(filepath.Join(root, "migrations", "master", "000010_media_locator."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, string(data)); err != nil {
			t.Fatalf("media master %s failed: %v", direction, err)
		}
	}
}

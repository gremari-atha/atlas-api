package portal_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestV2MigrationRefusesExistingPreV2CheckoutWithoutBackfillOrDeletion(t *testing.T) {
	f := newCapacityFixture(t)
	_, _, intent := prepareCheckout(t, f, checkoutRedis(t))
	ctx := context.Background()
	conn, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL search_path TO portal_http,public`); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(portalTestDirectory(t), "../..", "migrations", "tenant")
	down, err := os.ReadFile(filepath.Join(root, "000019_portal_notipay_v2.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	up, err := os.ReadFile(filepath.Join(root, "000019_portal_notipay_v2.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, string(down)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE portal_checkout SET notipay_request=notipay_request-'order_id' WHERE id=$1`, intent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SAVEPOINT migration_attempt`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, string(up)); err == nil {
		t.Fatal("populated pre-v2 checkout silently converted")
	}
	if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT migration_attempt`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM portal_checkout WHERE id=$1 AND NOT (notipay_request ? 'order_id')`, intent.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("migration deleted or fabricated old payment identity")
	}
}

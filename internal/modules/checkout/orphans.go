package checkout

import (
	"context"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
)

// CleanOrphans preserves replay tombstones until access can no longer authorize
// the operation, and preserves latest rotated keys needed by retained purchases.
func (s *Store) CleanOrphans(ctx context.Context, tenant string) error {
	tx, err := accountselection.Begin(ctx, s.db, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout='10s'`); err != nil {
		return err
	}
	operations := database.TenantTable(tenant, "portal_hotp_operation")
	access := database.TenantTable(tenant, "portal_access")
	if _, err := tx.Exec(ctx, `UPDATE `+operations+` op SET code_encrypted='' WHERE (checkout_id,operation_id) IN
		(SELECT checkout_id,operation_id FROM `+operations+` WHERE expires_at<=clock_timestamp() AND code_encrypted<>'' ORDER BY expires_at LIMIT 200)`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+operations+` op WHERE (checkout_id,operation_id) IN
		(SELECT o.checkout_id,o.operation_id FROM `+operations+` o JOIN `+access+` a ON a.checkout_id=o.checkout_id
		WHERE a.access_expires_at<=clock_timestamp() OR a.retention_deadline<=clock_timestamp() ORDER BY o.expires_at LIMIT 200)`); err != nil {
		return err
	}
	configs := database.TenantTable(tenant, "portal_payment_config")
	checkouts := database.TenantTable(tenant, "portal_checkout")
	if _, err := tx.Exec(ctx, `DELETE FROM `+configs+` p WHERE p.id IN
		(SELECT retired.id FROM `+configs+` retired WHERE retired.retired_at IS NOT NULL
		AND NOT EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "portal_config")+` c WHERE c.current_payment_config_id=retired.id)
		AND NOT EXISTS(SELECT 1 FROM `+checkouts+` x WHERE x.payment_config_id=retired.id)
		AND retired.id NOT IN (SELECT DISTINCT ON (candidate.integration_identity,candidate.merchant_code) candidate.id FROM `+configs+` candidate
		JOIN `+checkouts+` x ON x.notipay_scope_id=candidate.integration_identity
		JOIN `+configs+` original ON original.id=x.payment_config_id AND original.merchant_code=candidate.merchant_code
		ORDER BY candidate.integration_identity,candidate.merchant_code,candidate.created_at DESC,candidate.id DESC)
		ORDER BY retired.created_at,retired.id LIMIT 200)`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

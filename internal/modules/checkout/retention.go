package checkout

import (
	"context"
	"errors"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PurgeExpired fences under the same tenant→checkout locks used by fulfillment.
// Deleting the purchase cascades operational children, never Atlas users/history.
// Unknown-at-cutoff is administrative retention, not financial confirmation.
func (s *Store) PurgeExpired(ctx context.Context, tenant string, id uuid.UUID) error {
	tx, err := accountselection.Begin(ctx, s.db, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var due bool
	err = tx.QueryRow(ctx, `SELECT purge_after<=clock_timestamp() FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1 FOR UPDATE`, id).Scan(&due)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !due {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET generation=generation+1,lease_owner=NULL,lease_until=NULL,next_action_at=NULL WHERE id=$1`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1 AND purge_after<=clock_timestamp()`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

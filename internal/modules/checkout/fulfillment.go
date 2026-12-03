package checkout

import (
	"context"
	"errors"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/modules/catalog"
	"atlas-api/internal/modules/transaction"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type AtlasCreate func(context.Context, pgx.Tx, string, transaction.PortalCreate) (transaction.CreateResult, error)
type Fulfiller struct {
	db     *pgxpool.Pool
	create AtlasCreate
}

// NewFulfiller accepts the caller-owned Atlas effect adapter. Nil uses the
// existing trusted transaction operation, never a tenant/self-HTTP endpoint.
func NewFulfiller(db *pgxpool.Pool, create AtlasCreate) *Fulfiller {
	if create == nil {
		create = transaction.CreatePortalInTx
	}
	return &Fulfiller{db, create}
}

type attempt struct {
	id, token  uuid.UUID
	generation int64
}

// Process persists one attempted-business-create marker before invoking the
// Atlas effect. Once marked, every later delivery only observes/reconciles; it
// can never re-enter create, even after rollback, crash or uncertain commit.
func (f *Fulfiller) Process(ctx context.Context, tenant string, id uuid.UUID) error {
	tx, err := accountselection.Begin(ctx, f.db, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var payment, state string
	var live, stale bool
	var task attempt
	var started *time.Time
	var previous *uuid.UUID
	err = tx.QueryRow(ctx, `SELECT payment_state,fulfillment_state,purge_after>clock_timestamp(),attempt_token,generation,attempt_started_at,COALESCE(attempt_started_at<=NOW()-INTERVAL '60 seconds',false)
		FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1 FOR UPDATE`, id).Scan(&payment, &state, &live, &previous, &task.generation, &started, &stale)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !live || payment != "succeeded" || state == "ready" || state == "failed" {
		return nil
	}
	task.id = id
	if previous != nil {
		task.token = *previous
	}
	if state != "not_started" {
		if !stale {
			return nil
		}
		if err := tx.Rollback(ctx); err != nil {
			return err
		}
		return f.reconcile(ctx, tenant, task, "fulfillment_interrupted")
	}
	if previous != nil {
		return nil
	}
	task.token = uuid.New()
	task.generation++
	if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET fulfillment_state='attempting',attempt_token=$2,attempt_started_at=NOW(),generation=$3,lease_owner=NULL,lease_until=NULL,next_action_at=NOW()+INTERVAL '60 seconds',updated_at=NOW() WHERE id=$1`, id, task.token, task.generation); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return f.execute(ctx, tenant, task)
}

func (f *Fulfiller) execute(ctx context.Context, tenant string, task attempt) error {
	bounded, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	tx, err := accountselection.Begin(bounded, f.db, tenant)
	if err != nil {
		return err
	}
	defer func() {
		rollbackCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		_ = tx.Rollback(rollbackCtx)
	}()
	if _, err := tx.Exec(bounded, `SET LOCAL statement_timeout='40s'`); err != nil {
		return err
	}
	var token *uuid.UUID
	var generation int64
	var payment, state string
	var live bool
	var input transaction.PortalCreate
	var snapshot catalog.SaleSnapshot
	var profile *int64
	err = tx.QueryRow(bounded, `SELECT c.attempt_token,c.generation,c.payment_state,c.fulfillment_state,c.purge_after>clock_timestamp(),c.ap_id,c.customer_name,c.product_variant_id,c.total,c.snapshot,r.profile_id
		FROM `+database.TenantTable(tenant, "portal_checkout")+` c LEFT JOIN `+database.TenantTable(tenant, "portal_reservation")+` r ON r.checkout_id=c.id AND r.state='held' WHERE c.id=$1 FOR UPDATE OF c`, task.id).Scan(&token, &generation, &payment, &state, &live, &input.ID, &input.Customer, &input.VariantID, &input.Total, &snapshot, &profile)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if token == nil || *token != task.token || generation != task.generation || payment != "succeeded" || state != "attempting" || !live {
		return nil
	}
	input.CheckoutID = task.id
	input.DurationMillis = snapshot.Duration
	if profile != nil {
		input.ProfileID = *profile
	}
	result, createErr := f.create(bounded, tx, tenant, input)
	if createErr == nil && (result.Transaction == nil || len(result.Users) != 1) {
		createErr = errors.New("incomplete fulfillment effect")
	}
	if createErr != nil {
		rollbackCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		if err := tx.Rollback(rollbackCtx); err != nil {
			return err
		}
		return f.reconcile(ctx, tenant, task, "fulfillment_failed")
	}
	user := result.Users[0]
	completed, err := tx.Exec(bounded, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET fulfillment_state='ready',transaction_created_at=$2,account_user_id=$3,account_id=$4,profile_id=$5,completed_at=NOW(),
		purge_after=(($2::timestamptz AT TIME ZONE 'UTC')+INTERVAL '1 year') AT TIME ZONE 'UTC',next_action_at=NULL,last_error_code=NULL,updated_at=NOW() WHERE id=$1 AND purge_after>clock_timestamp()`, task.id, result.Transaction.CreatedAt, user.ID, user.AccountID, user.AccountProfileID)
	if err == nil && completed.RowsAffected() != 1 {
		err = errors.New("fulfillment cutoff elapsed")
	}
	if err == nil {
		_, err = tx.Exec(bounded, `INSERT INTO `+database.TenantTable(tenant, "portal_access")+` (checkout_id,retention_deadline) SELECT id,purge_after FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1`, task.id)
	}
	if err == nil {
		_, err = tx.Exec(bounded, `UPDATE `+database.TenantTable(tenant, "portal_browser_link")+` SET expires_at=(SELECT purge_after FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1) WHERE checkout_id=$1`, task.id)
	}
	if err != nil {
		rollbackCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		if err := tx.Rollback(rollbackCtx); err != nil {
			return err
		}
		return f.reconcile(ctx, tenant, task, "fulfillment_failed")
	}
	if err := tx.Commit(bounded); err != nil {
		return f.reconcile(ctx, tenant, task, "fulfillment_commit_unknown")
	}
	return nil
}

// reconcile waits for the tenant/checkout lock before inspecting the atomic
// result and fencing an executor. It does not call the Atlas effect adapter.
func (f *Fulfiller) reconcile(ctx context.Context, tenant string, task attempt, reason string) error {
	tx, err := accountselection.Begin(ctx, f.db, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var token *uuid.UUID
	var generation int64
	var state string
	var live, exists bool
	err = tx.QueryRow(ctx, `SELECT attempt_token,generation,fulfillment_state,purge_after>clock_timestamp(),EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "transaction_ts")+` t WHERE t.id=c.ap_id)
		FROM `+database.TenantTable(tenant, "portal_checkout")+` c WHERE id=$1 FOR UPDATE`, task.id).Scan(&token, &generation, &state, &live, &exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !live || state == "ready" || state == "failed" || token == nil || *token != task.token || generation != task.generation {
		return nil
	}
	if exists {
		_, err = tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET fulfillment_state='unknown',generation=generation+1,last_error_code='fulfillment_unknown',next_action_at=NOW()+INTERVAL '60 seconds',updated_at=NOW() WHERE id=$1`, task.id)
	} else {
		_, err = tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET fulfillment_state='failed',generation=generation+1,last_error_code=$2,completed_at=NOW(),next_action_at=NULL,updated_at=NOW() WHERE id=$1`, task.id, reason)
		if err == nil {
			err = accountselection.EndReservation(ctx, tx, tenant, task.id, "released", "fulfillment_failed")
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

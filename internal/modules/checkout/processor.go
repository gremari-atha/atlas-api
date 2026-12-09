package checkout

import (
	"context"
	"errors"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Provider interface {
	Create(context.Context, string, string, []byte) (Payment, error)
	Read(context.Context, string, string) (Payment, error)
	ReadOrder(context.Context, string, string) (Payment, error)
}
type CredentialReader func(context.Context, string, uuid.UUID, uuid.UUID) (string, error)
type Processor struct {
	db          *pgxpool.Pool
	provider    Provider
	credentials CredentialReader
}

func NewProcessor(db *pgxpool.Pool, provider Provider, credentials CredentialReader) *Processor {
	return &Processor{db, provider, credentials}
}

type work struct {
	id, portalID, config, lease     uuid.UUID
	providerID                      *string
	key, reference, state, merchant string
	body                            []byte
	principal, generation           int64
	first                           bool
	order                           string
	fenced                          bool
}

// Process performs at most one provider request, outside the capacity lock.
// Its short durable lease/generation tolerates lost responses and replicas.
// This retries Notipay's saved intent only, never an Atlas fulfillment effect.
func (p *Processor) Process(ctx context.Context, tenant string, id uuid.UUID) error {
	if p == nil || p.provider == nil || p.credentials == nil {
		return errors.New("payment integration unavailable")
	}
	tx, err := accountselection.Begin(ctx, p.db, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var task work
	var due, unleased bool
	err = tx.QueryRow(ctx, `SELECT c.portal_id,c.payment_config_id,c.notipay_id,c.notipay_idempotency_key,c.notipay_reference,c.notipay_request,c.principal,c.payment_state,c.generation,p.merchant_code,c.notipay_order_id,c.provider_create_fenced,
		(c.next_action_at IS NOT NULL AND c.next_action_at<=NOW() AND c.purge_after>clock_timestamp()),(c.lease_until IS NULL OR c.lease_until<=NOW())
		FROM `+database.TenantTable(tenant, "portal_checkout")+` c JOIN `+database.TenantTable(tenant, "portal_payment_config")+` p ON p.id=c.payment_config_id WHERE c.id=$1 FOR UPDATE OF c`, id).Scan(&task.portalID, &task.config, &task.providerID, &task.key, &task.reference, &task.body, &task.principal, &task.state, &task.generation, &task.merchant, &task.order, &task.fenced, &due, &unleased)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !due || !unleased || (task.state != "creating" && task.state != "creation_unknown" && task.state != "pending" && task.state != "verifying") {
		return nil
	}
	task.id = id
	task.lease = uuid.New()
	task.first = task.generation == 0 && task.state == "creating"
	task.generation++
	if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET generation=$2,lease_owner=$3,lease_until=NOW()+INTERVAL '20 seconds',next_action_at=NOW()+INTERVAL '20 seconds',updated_at=NOW() WHERE id=$1`, id, task.generation, task.lease); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	key, requestErr := p.credentials(ctx, tenant, task.portalID, task.config)
	var payment Payment
	if requestErr == nil {
		if task.providerID == nil && task.fenced {
			payment, requestErr = p.provider.ReadOrder(ctx, key, task.order)
		} else if task.providerID == nil {
			payment, requestErr = p.provider.Create(ctx, key, task.key, task.body)
		} else {
			payment, requestErr = p.provider.Read(ctx, key, *task.providerID)
		}
	}
	return p.finish(ctx, tenant, task, payment, requestErr)
}

func (p *Processor) finish(ctx context.Context, tenant string, task work, payment Payment, requestErr error) error {
	tx, err := accountselection.Begin(ctx, p.db, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var current, state string
	var generation int64
	var owner *uuid.UUID
	var providerID *string
	var version int64
	err = tx.QueryRow(ctx, `SELECT payment_state,fulfillment_state,generation,lease_owner,notipay_id,payment_version FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1 AND purge_after>clock_timestamp() FOR UPDATE`, task.id).Scan(&current, &state, &generation, &owner, &providerID, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if owner == nil || *owner != task.lease || generation != task.generation {
		return nil
	}
	// Event ingress can confirm a terminal status while provider I/O is in
	// flight. Never replace its diagnostics/due fulfillment action on return.
	if current == "succeeded" || current == "expired" || current == "creation_failed" {
		if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET lease_owner=NULL,lease_until=NULL WHERE id=$1`, task.id); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if requestErr != nil {
		var rejection *ProviderRejection
		if providerID == nil && current == "creating" && task.first && errors.As(requestErr, &rejection) {
			if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET payment_state='creation_failed',last_error_code=$2,next_action_at=NULL,lease_owner=NULL,lease_until=NULL,updated_at=NOW() WHERE id=$1`, task.id, rejection.Code); err != nil {
				return err
			}
			if err := accountselection.EndReservation(ctx, tx, tenant, task.id, "released", "creation_rejected"); err != nil {
				return err
			}
		} else {
			code := "payment_unavailable"
			var conflict *ProviderConflict
			if errors.As(requestErr, &conflict) {
				code = conflict.Code
			}
			return p.unknownResult(ctx, tx, tenant, task.id, code)
		}
		return tx.Commit(ctx)
	}
	changed, err := applyPayment(ctx, tx, tenant, task.id, payment)
	if errors.Is(err, ErrPaymentMismatch) || errors.Is(err, ErrPaymentVersionConflict) {
		return p.unknownResult(ctx, tx, tenant, task.id, err.Error())
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET provider_error_count=0,lease_owner=NULL,lease_until=NULL,next_action_at=CASE WHEN NOT $2 AND payment_state IN ('pending','verifying') THEN NOW()+INTERVAL '10 seconds' ELSE next_action_at END WHERE id=$1`, task.id, changed); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (p *Processor) unknownResult(ctx context.Context, tx pgx.Tx, tenant string, id uuid.UUID, code string) error {
	_, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET payment_state=CASE WHEN payment_state='creating' THEN 'creation_unknown' ELSE payment_state END,
		provider_create_fenced=provider_create_fenced OR $2 IN ('idempotency_conflict','order_id_conflict'),
		next_action_at=NOW()+make_interval(secs=>LEAST(300,10*(1<<provider_error_count))),provider_error_count=LEAST(6,provider_error_count+1),
		last_error_code=CASE WHEN provider_create_fenced AND $2='payment_unavailable' THEN last_error_code ELSE $2 END,lease_owner=NULL,lease_until=NULL,updated_at=NOW() WHERE id=$1`, id, code)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

package checkout

import (
	"context"
	"errors"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Provider interface {
	Create(context.Context, string, string, []byte) (Payment, error)
	Read(context.Context, string, string) (Payment, error)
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
	err = tx.QueryRow(ctx, `SELECT c.portal_id,c.payment_config_id,c.notipay_id,c.notipay_idempotency_key,c.notipay_reference,c.notipay_request,c.principal,c.payment_state,c.generation,p.merchant_code,
		(c.next_action_at IS NOT NULL AND c.next_action_at<=NOW() AND c.purge_after>NOW()),(c.lease_until IS NULL OR c.lease_until<=NOW())
		FROM `+database.TenantTable(tenant, "portal_checkout")+` c JOIN `+database.TenantTable(tenant, "portal_payment_config")+` p ON p.id=c.payment_config_id WHERE c.id=$1 FOR UPDATE OF c`, id).Scan(&task.portalID, &task.config, &task.providerID, &task.key, &task.reference, &task.body, &task.principal, &task.state, &task.generation, &task.merchant, &due, &unleased)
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
		if task.providerID == nil {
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
	err = tx.QueryRow(ctx, `SELECT payment_state,fulfillment_state,generation,lease_owner,notipay_id,payment_version FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1 AND purge_after>NOW() FOR UPDATE`, task.id).Scan(&current, &state, &generation, &owner, &providerID, &version)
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
			if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET payment_state=CASE WHEN payment_state='creating' THEN 'creation_unknown' ELSE payment_state END,last_error_code='payment_unavailable',next_action_at=NOW()+INTERVAL '5 seconds',lease_owner=NULL,lease_until=NULL,updated_at=NOW() WHERE id=$1`, task.id); err != nil {
				return err
			}
		}
		return tx.Commit(ctx)
	}
	if !validPayment(payment) || payment.MerchantCode != task.merchant || payment.Amount != task.principal || payment.Reference != task.reference || (providerID != nil && *providerID != payment.ID) {
		return p.unknownResult(ctx, tx, tenant, task.id, "payment_mismatch")
	}
	if providerID != nil {
		var matches bool
		if err := tx.QueryRow(ctx, `SELECT total=$2 AND unique_code=$3 AND expires_at=$4 AND checking_ends_at=$5 AND qris_payload=$6 FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1`, task.id, payment.Total, payment.UniqueCode, payment.ExpiresAt, payment.CheckingEndsAt, payment.QRISPayload).Scan(&matches); err != nil {
			return err
		}
		if !matches {
			return p.unknownResult(ctx, tx, tenant, task.id, "payment_mismatch")
		}
	}
	if payment.StatusVersion <= version || current == "succeeded" || current == "expired" {
		if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET lease_owner=NULL,lease_until=NULL,next_action_at=CASE WHEN payment_state IN ('pending','verifying') THEN NOW()+INTERVAL '5 seconds' ELSE next_action_at END WHERE id=$1`, task.id); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	nextState := payment.Status
	if nextState == "success" {
		nextState = "succeeded"
	}
	if current == "verifying" && nextState == "pending" {
		return p.unknownResult(ctx, tx, tenant, task.id, "payment_version_conflict")
	}
	next := time.Now().UTC().Add(5 * time.Second)
	var nextAction *time.Time = &next
	if nextState == "succeeded" {
		now := time.Now().UTC()
		nextAction = &now
	}
	if nextState == "expired" {
		nextAction = nil
	}
	_, err = tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET notipay_id=$2,unique_code=$3,total=$4,qris_payload=$5,merchant_name=$6,expires_at=$7,checking_ends_at=$8,payment_state=$9,payment_version=$10,next_action_at=$11,lease_owner=NULL,lease_until=NULL,last_error_code=NULL,updated_at=NOW() WHERE id=$1`, task.id, payment.ID, payment.UniqueCode, payment.Total, payment.QRISPayload, payment.MerchantName, payment.ExpiresAt, payment.CheckingEndsAt, nextState, payment.StatusVersion, nextAction)
	if err != nil {
		return err
	}
	if nextState == "expired" {
		if err := accountselection.EndReservation(ctx, tx, tenant, task.id, "released", "payment_expired"); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (p *Processor) unknownResult(ctx context.Context, tx pgx.Tx, tenant string, id uuid.UUID, code string) error {
	_, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET payment_state=CASE WHEN payment_state='creating' THEN 'creation_unknown' ELSE payment_state END,last_error_code=$2,lease_owner=NULL,lease_until=NULL,next_action_at=NOW()+INTERVAL '5 seconds',updated_at=NOW() WHERE id=$1`, id, code)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

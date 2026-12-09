package checkout

import (
	"context"
	"errors"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrPaymentMismatch = errors.New("payment_mismatch")
var ErrPaymentVersionConflict = errors.New("payment_version_conflict")

// applyPayment is the single immutable binding/status path for authenticated
// private reads and verified events. Caller owns tenant→checkout locks and commit.
// It never attempts Atlas fulfillment or clears another executor's lease.
func applyPayment(ctx context.Context, tx pgx.Tx, tenant string, id uuid.UUID, p Payment) (bool, error) {
	if !validPayment(p) {
		return false, ErrPaymentMismatch
	}
	var merchant, reference, order, state string
	var principal, version int64
	var providerID *string
	err := tx.QueryRow(ctx, `SELECT cfg.merchant_code,c.notipay_reference,c.notipay_order_id,c.principal,c.payment_state,c.payment_version,c.notipay_id
		FROM `+database.TenantTable(tenant, "portal_checkout")+` c JOIN `+database.TenantTable(tenant, "portal_payment_config")+` cfg ON cfg.id=c.payment_config_id WHERE c.id=$1 FOR UPDATE OF c`, id).Scan(&merchant, &reference, &order, &principal, &state, &version, &providerID)
	if err != nil {
		return false, err
	}
	if p.OrderID != order || p.MerchantCode != merchant || p.Reference != reference || p.Amount != principal || (providerID != nil && *providerID != p.ID) {
		return false, ErrPaymentMismatch
	}
	if providerID != nil {
		var matches bool
		if err := tx.QueryRow(ctx, `SELECT total=$2 AND unique_code=$3 AND expires_at=$4 AND checking_ends_at=$5 AND qris_payload=$6 FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1`, id, p.Total, p.UniqueCode, p.ExpiresAt, p.CheckingEndsAt, p.QRISPayload).Scan(&matches); err != nil {
			return false, err
		}
		if !matches {
			return false, ErrPaymentMismatch
		}
	}
	var other bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "portal_checkout")+` other JOIN `+database.TenantTable(tenant, "portal_checkout")+` own ON own.id=$1 WHERE other.notipay_scope_id=own.notipay_scope_id AND other.notipay_id=$2 AND other.id<>own.id)`, id, p.ID).Scan(&other); err != nil {
		return false, err
	}
	if other {
		return false, ErrPaymentMismatch
	}
	if p.StatusVersion <= version || state == "succeeded" || state == "expired" || state == "creation_failed" {
		return false, nil
	}
	next := p.Status
	if next == "success" {
		next = "succeeded"
	}
	if state == "verifying" && next == "pending" {
		return false, ErrPaymentVersionConflict
	}
	_, err = tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET notipay_id=$2,unique_code=$3,total=$4,qris_payload=$5,merchant_name=$6,expires_at=$7,checking_ends_at=$8,payment_state=$9::varchar,payment_version=$10,
		next_action_at=CASE WHEN $9::varchar='expired' THEN NULL WHEN $9::varchar='succeeded' THEN NOW() ELSE NOW()+INTERVAL '10 seconds' END,provider_error_count=0,last_error_code=NULL,updated_at=NOW() WHERE id=$1`, id, p.ID, p.UniqueCode, p.Total, p.QRISPayload, p.MerchantName, p.ExpiresAt, p.CheckingEndsAt, next, p.StatusVersion)
	if err != nil {
		return false, err
	}
	if next == "expired" {
		if err := accountselection.EndReservation(ctx, tx, tenant, id, "released", "payment_expired"); err != nil {
			return false, err
		}
	}
	return true, nil
}

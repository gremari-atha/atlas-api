package accountselection

import (
	"context"
	"errors"

	"atlas-api/internal/database"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrReservedCapacity = errors.New("capacity reserved by portal checkout")

func Begin(ctx context.Context, pool *pgxpool.Pool, tenant string) (pgx.Tx, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if err := LockTenant(ctx, tx, tenant); err != nil {
		tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

// GuardHeld protects a mutation/deletion target including cascade ancestors.
// Call only in the tenant-locked transaction used to perform the write.
func GuardHeld(ctx context.Context, tx pgx.Tx, tenant, target string, id int64) error {
	join, predicate := "", ""
	switch target {
	case "profile":
		predicate = "r.profile_id=$1"
	case "account":
		predicate = "r.account_id=$1"
	case "variant":
		predicate = "r.variant_id=$1"
	case "product":
		join = " JOIN " + database.TenantTable(tenant, "product_variant") + " v ON v.id=r.variant_id "
		predicate = "v.product_id=$1"
	case "email":
		join = " JOIN " + database.TenantTable(tenant, "account") + " a ON a.id=r.account_id "
		predicate = "a.email_id=$1"
	default:
		return errors.New("invalid capacity target")
	}
	var held bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "portal_reservation")+` r `+join+` WHERE r.state='held' AND `+predicate+`)`, id).Scan(&held); err != nil {
		return err
	}
	if held {
		return ErrReservedCapacity
	}
	return nil
}

func GuardProfileChange(ctx context.Context, tx pgx.Tx, tenant string, id int64, maxUsers *int, allow *bool) error {
	var held, active int
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM `+database.TenantTable(tenant, "portal_reservation")+` WHERE profile_id=$1 AND state='held'),(SELECT count(*) FROM `+database.TenantTable(tenant, "account_user")+` WHERE account_profile_id=$1 AND status='active')`, id).Scan(&held, &active); err != nil {
		return err
	}
	if held > 0 && ((allow != nil && !*allow) || (maxUsers != nil && *maxUsers < active+held)) {
		return ErrReservedCapacity
	}
	return nil
}

// LockTenant must precede checkout/variant/account/profile locks and all reads
// used to authorize a capacity mutation. Caller owns the short transaction.
func LockTenant(ctx context.Context, tx pgx.Tx, tenant string) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout','5s',true)`); err != nil {
		return err
	}
	var id string
	return tx.QueryRow(ctx, `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenant).Scan(&id)
}

// Reserve binds one real profile unit to an existing immutable checkout intent.
// Payment timestamps never implicitly free this unit. No commit or I/O here.
func Reserve(ctx context.Context, tx pgx.Tx, tenant string, checkout uuid.UUID, variant int64) (Candidate, error) {
	if err := LockTenant(ctx, tx, tenant); err != nil {
		return Candidate{}, err
	}
	var valid bool
	if err := tx.QueryRow(ctx, `SELECT holds_capacity AND product_variant_id=$2 AND fulfillment_state='not_started' FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1 FOR UPDATE`, checkout, variant).Scan(&valid); err != nil {
		return Candidate{}, err
	}
	if !valid {
		return Candidate{}, ErrReservedCapacity
	}
	var existing Candidate
	err := tx.QueryRow(ctx, `SELECT r.profile_id,r.account_id,v.product_id,v.base_price,p.name,v.duration,'available' FROM `+database.TenantTable(tenant, "portal_reservation")+` r JOIN `+database.TenantTable(tenant, "product_variant")+` v ON v.id=r.variant_id JOIN `+database.TenantTable(tenant, "product")+` p ON p.id=v.product_id WHERE r.checkout_id=$1 AND r.state='held'`, checkout).Scan(&existing.ProfileID, &existing.AccountID, &existing.ProductID, &existing.BasePrice, &existing.ProductName, &existing.Duration, &existing.Status)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Candidate{}, err
	}
	candidate, err := Select(ctx, tx, tenant, variant)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && candidate.Status != "available") {
		return Candidate{}, ErrReservedCapacity
	}
	if err != nil {
		return Candidate{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO `+database.TenantTable(tenant, "portal_reservation")+` (id,checkout_id,profile_id,account_id,variant_id,historical_profile_id,historical_account_id,historical_variant_id,state) VALUES($1,$2,$3,$4,$5,$3,$4,$5,'held')`, uuid.New(), checkout, candidate.ProfileID, candidate.AccountID, variant)
	return candidate, err
}

// EndReservation drops operational FKs in the same transaction as the caller's
// final outcome. Same terminal transition is read-only/idempotent; no reopening.
func EndReservation(ctx context.Context, tx pgx.Tx, tenant string, checkout uuid.UUID, state, reason string) error {
	if state != "released" && state != "consumed" {
		return errors.New("invalid reservation transition")
	}
	if len(reason) > 100 {
		return errors.New("invalid reservation reason")
	}
	if err := LockTenant(ctx, tx, tenant); err != nil {
		return err
	}
	var id uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE id=$1 FOR UPDATE`, checkout).Scan(&id); err != nil {
		return err
	}
	var current string
	if err := tx.QueryRow(ctx, `SELECT state FROM `+database.TenantTable(tenant, "portal_reservation")+` WHERE checkout_id=$1 FOR UPDATE`, checkout).Scan(&current); err != nil {
		return err
	}
	if current != state && current != "held" {
		return errors.New("reservation already terminal")
	}
	if current == state {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_reservation")+` SET state=$2,reason=$3,ended_at=NOW(),profile_id=NULL,account_id=NULL,variant_id=NULL WHERE checkout_id=$1`, checkout, state, reason); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "portal_checkout")+` SET holds_capacity=false,updated_at=NOW() WHERE id=$1`, checkout)
	return err
}

// CheckNormal preserves manual legacy policy when no reservation exists. Held
// reservations (even past payment timestamps) consume real slots; positive
// cooldown makes the profile exclusive until explicitly released/consumed.
// Call after LockTenant, before inserting/reactivating a normal user.
func CheckNormal(ctx context.Context, tx pgx.Tx, tenant string, profile int64) error {
	var held, active, maxUsers int
	var cooldown int64
	var eligible bool
	err := tx.QueryRow(ctx, `SELECT ap.max_user,v.cooldown,COALESCE(a.status<>'disable' AND a.freeze_until IS NULL,false),
		(SELECT count(*) FROM `+database.TenantTable(tenant, "portal_reservation")+` r WHERE r.profile_id=ap.id AND r.state='held'),
		(SELECT count(*) FROM `+database.TenantTable(tenant, "account_user")+` u WHERE u.account_profile_id=ap.id AND u.status='active')
		FROM `+database.TenantTable(tenant, "account_profile")+` ap JOIN `+database.TenantTable(tenant, "account")+` a ON a.id=ap.account_id JOIN `+database.TenantTable(tenant, "product_variant")+` v ON v.id=a.product_variant_id WHERE ap.id=$1`, profile).Scan(&maxUsers, &cooldown, &eligible, &held, &active)
	if err != nil {
		return err
	}
	if held > 0 && (!eligible || cooldown > 0 || active+held >= maxUsers) {
		return ErrReservedCapacity
	}
	return nil
}

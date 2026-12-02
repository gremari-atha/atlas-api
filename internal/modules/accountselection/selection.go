// Package accountselection selects a profile for automatic user placement.
// Callers insert the user in the same transaction so subsequent selections see it.
package accountselection

import (
	"context"
	"fmt"

	"atlas-api/internal/database"

	"github.com/jackc/pgx/v5"
)

const (
	FillFirst  = "fill-first"
	RoundRobin = "round-robin"
)

func DefaultMethod(method string) string {
	if method == "" {
		return FillFirst
	}
	return method
}

type Candidate struct {
	ProfileID   int64
	AccountID   int64
	ProductID   int64
	BasePrice   int64
	ProductName string
	Duration    int64
	Status      string
}

// LockVariants acquires batch locks in a stable order before any users are
// inserted, avoiding deadlocks between transactions with reversed item orders.
func LockVariants(ctx context.Context, tx pgx.Tx, tenantID string, variantIDs []int64) error {
	if err := LockTenant(ctx, tx, tenantID); err != nil {
		return err
	}
	if len(variantIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT id FROM %s WHERE id = ANY($1) ORDER BY id FOR UPDATE
	`, database.TenantTable(tenantID, "product_variant")), variantIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		// Drain the result to acquire every lock before returning.
	}
	return rows.Err()
}

// Select serializes automatic placements for a variant until the caller commits.
// Manual profile placement is intentionally outside this selection policy.
func Select(ctx context.Context, tx pgx.Tx, tenantID string, variantID int64) (Candidate, error) {
	if err := LockTenant(ctx, tx, tenantID); err != nil {
		return Candidate{}, err
	}
	var method string
	err := tx.QueryRow(ctx, fmt.Sprintf(`
		SELECT account_fill_method FROM %s WHERE id = $1 FOR UPDATE
	`, database.TenantTable(tenantID, "product_variant")), variantID).Scan(&method)
	if err != nil {
		return Candidate{}, err
	}

	return selectCandidate(ctx, tx, tenantID, variantID, method)
}

// Observe shares exactly the selection policy without taking mutation locks.
// Used by snapshot catalog reads only. A later purchase must call Select after
// the tenant capacity lock, never trust this observation as authorization.
func Observe(ctx context.Context, tx pgx.Tx, tenantID string, variantID int64) (Candidate, error) {
	var method string
	if err := tx.QueryRow(ctx, `SELECT account_fill_method FROM `+database.TenantTable(tenantID, "product_variant")+` WHERE id=$1`, variantID).Scan(&method); err != nil {
		return Candidate{}, err
	}
	return selectCandidate(ctx, tx, tenantID, variantID, method)
}

func selectCandidate(ctx context.Context, tx pgx.Tx, tenantID string, variantID int64, method string) (Candidate, error) {
	var candidate Candidate
	err := tx.QueryRow(ctx, candidateQuery(tenantID, method), variantID).Scan(
		&candidate.ProfileID, &candidate.AccountID, &candidate.ProductID,
		&candidate.BasePrice, &candidate.ProductName, &candidate.Duration, &candidate.Status,
	)
	return candidate, err
}

func candidateQuery(tenantID, method string) string {
	// Keep fill-first's existing profile and account priorities unchanged.
	orderBy := `CASE WHEN cs.current_user_count > 0 THEN 0 ELSE 1 END ASC,
		cs.total_account_users DESC,
		(cs.max_user - cs.current_user_count) ASC,
		cs.profile_id ASC`
	if method == RoundRobin {
		// Count all active users on an account, including profiles with generation
		// disabled. Only the destination profile must allow generation.
		orderBy = fmt.Sprintf(`(
			SELECT COUNT(*) FROM %s au
			WHERE au.account_id = cs.account_id AND au.status = 'active'
		) + (SELECT COUNT(*) FROM %s r WHERE r.account_id=cs.account_id AND r.state='held') ASC,
		cs.account_id ASC,
		%s`, database.TenantTable(tenantID, "account_user"), database.TenantTable(tenantID, "portal_reservation"), orderBy)
	}

	return fmt.Sprintf(`WITH candidate_stats AS (
		SELECT ap.id AS profile_id, ap.account_id, ap.max_user,
			pv.cooldown, pv.duration, pv.product_id, pv.base_price,
			p.name AS product_name,
			COUNT(au.id)+COALESCE(held.n,0) AS current_user_count,
			COALESCE(held.n,0) AS reserved_count,
			MAX(au.created_at) AS last_user_created_at,
			SUM(COUNT(au.id)+COALESCE(held.n,0)) OVER (PARTITION BY ap.account_id) AS total_account_users
		FROM %s ap
		JOIN %s a ON ap.account_id = a.id
		JOIN %s pv ON a.product_variant_id = pv.id
		JOIN %s p ON pv.product_id = p.id
		LEFT JOIN %s au ON ap.id = au.account_profile_id AND au.status = 'active'
		LEFT JOIN (SELECT profile_id,count(*) n FROM %s WHERE state='held' GROUP BY profile_id) held ON held.profile_id=ap.id
		WHERE a.product_variant_id = $1
			AND ap.allow_generate = true
			AND a.status != 'disable'
			AND a.freeze_until IS NULL
		GROUP BY ap.id, ap.account_id, ap.max_user, pv.cooldown, pv.duration,
			pv.product_id, pv.base_price, p.name,held.n
	), candidates AS (
		SELECT *, CASE WHEN cooldown>0 AND reserved_count>0 THEN 'reserved' WHEN last_user_created_at IS NULL OR
			NOW() - last_user_created_at > (cooldown / 1000) * INTERVAL '1 second'
			THEN 'available' ELSE 'cooldown' END AS availability_status
		FROM candidate_stats
		WHERE current_user_count < max_user
	)
	SELECT cs.profile_id, cs.account_id, cs.product_id, cs.base_price,
		cs.product_name, cs.duration, cs.availability_status
	FROM candidates cs
	ORDER BY CASE WHEN cs.availability_status = 'available' THEN 1 ELSE 2 END ASC,
		%s
	LIMIT 1`,
		database.TenantTable(tenantID, "account_profile"),
		database.TenantTable(tenantID, "account"),
		database.TenantTable(tenantID, "product_variant"),
		database.TenantTable(tenantID, "product"),
		database.TenantTable(tenantID, "account_user"), database.TenantTable(tenantID, "portal_reservation"), orderBy)
}

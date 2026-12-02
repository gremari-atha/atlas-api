package accountselection

import (
	"context"
	"encoding/json"

	"atlas-api/internal/database"
	"github.com/jackc/pgx/v5"
)

type ReservationInfo struct {
	ID               string `json:"id"`
	SupportReference string `json:"support_reference"`
	State            string `json:"state"`
}
type ProfileCapacity struct {
	ActiveUserCount   int               `json:"active_user_count"`
	ReservedCount     int               `json:"reserved_count"`
	PhysicalFreeCount int               `json:"physical_free_count"`
	NormalAddAllowed  bool              `json:"normal_add_allowed"`
	BlockReason       string            `json:"block_reason"`
	Reservations      []ReservationInfo `json:"reservations"`
}

type RowReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// ReadProfileCapacity is a single-snapshot read projection, not an authorization
// token. Writers always recheck occupancy after taking the tenant lock.
func ReadProfileCapacity(ctx context.Context, db RowReader, tenant string, profile int64) (*ProfileCapacity, error) {
	var result ProfileCapacity
	var maxUsers int
	var enabled, unfrozen bool
	var cooldown int64
	var raw []byte
	err := db.QueryRow(ctx, `SELECT ap.max_user,COALESCE(a.status<>'disable',false),a.freeze_until IS NULL,v.cooldown,
		(SELECT count(*) FROM `+database.TenantTable(tenant, "account_user")+` u WHERE u.account_profile_id=ap.id AND u.status='active'),
		COALESCE((SELECT jsonb_agg(jsonb_build_object('id',r.id,'support_reference',c.support_reference,'state',r.state) ORDER BY r.created_at,r.id) FROM `+database.TenantTable(tenant, "portal_reservation")+` r JOIN `+database.TenantTable(tenant, "portal_checkout")+` c ON c.id=r.checkout_id WHERE r.profile_id=ap.id AND r.state='held'),'[]'::jsonb)
		FROM `+database.TenantTable(tenant, "account_profile")+` ap JOIN `+database.TenantTable(tenant, "account")+` a ON a.id=ap.account_id JOIN `+database.TenantTable(tenant, "product_variant")+` v ON v.id=a.product_variant_id WHERE ap.id=$1`, profile).Scan(&maxUsers, &enabled, &unfrozen, &cooldown, &result.ActiveUserCount, &raw)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &result.Reservations); err != nil {
		return nil, err
	}
	result.ReservedCount = len(result.Reservations)
	result.PhysicalFreeCount = max(0, maxUsers-result.ActiveUserCount-result.ReservedCount)
	switch {
	case result.ReservedCount > 0 && !enabled:
		result.BlockReason = "account_disabled"
	case result.ReservedCount > 0 && !unfrozen:
		result.BlockReason = "account_frozen"
	case result.PhysicalFreeCount == 0:
		result.BlockReason = "full"
	case cooldown > 0 && result.ReservedCount > 0:
		result.BlockReason = "reservation_cooldown"
	default:
		result.NormalAddAllowed = true
	}
	return &result, nil
}

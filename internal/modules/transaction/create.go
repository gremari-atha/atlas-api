package transaction

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var portalIDPattern = regexp.MustCompile(`^AP[A-Z2-7]{26}$`)
var ErrPortalNamespace = errors.New("portal transactions require trusted fulfillment")
var ErrExistingPortalTransaction = errors.New("portal transaction already exists")
var ErrUnavailable = errors.New("profile not available")

type SelectionFailure struct {
	Status      string `json:"availability_status"`
	VariantID   int64  `json:"product_variant_id,string"`
	ProductName string `json:"product_name"`
}
type CreateResult struct {
	Transaction *Transaction
	Users       []UserInfo
	Failures    []SelectionFailure
	Existing    bool
}
type PortalCreate struct {
	CheckoutID     uuid.UUID
	ID             string
	Customer       string
	VariantID      int64
	ProfileID      int64
	Total          int64
	DurationMillis int64
}

func reservedNamespace(payload CreateTransactionPayload) bool {
	return strings.EqualFold(strings.TrimSpace(payload.Platform), "portal") || portalIDPattern.MatchString(strings.ToUpper(payload.ID))
}

// CreateLegacyInTx owns effects but not commit/retry. Partial business selection
// failures remain typed results; SQL write/query errors always abort the caller.
func CreateLegacyInTx(ctx context.Context, tx pgx.Tx, tenant string, payload CreateTransactionPayload) (CreateResult, error) {
	if reservedNamespace(payload) {
		return CreateResult{}, ErrPortalNamespace
	}
	return createInTx(ctx, tx, tenant, payload, nil)
}

// CreatePortalInTx is a trusted internal-only entrypoint, never JSON-bound to a
// tenant/public create endpoint. CP07 calls it once within checkout finalization.
func CreatePortalInTx(ctx context.Context, tx pgx.Tx, tenant string, input PortalCreate) (CreateResult, error) {
	if input.CheckoutID == uuid.Nil || !portalIDPattern.MatchString(input.ID) || input.Customer == "" || input.ProfileID <= 0 || input.VariantID <= 0 || input.Total < 1 || input.Total > 10000000 || input.DurationMillis <= 0 || input.DurationMillis > math.MaxInt64/int64(time.Millisecond) {
		return CreateResult{}, errors.New("invalid trusted portal create")
	}
	payload := CreateTransactionPayload{ID: input.ID, Customer: input.Customer, Platform: "portal", Items: []CreateTransactionItem{{ProductVariantID: input.VariantID, AccountProfileID: &input.ProfileID, Price: &input.Total}}}
	return createInTx(ctx, tx, tenant, payload, &input)
}

func createInTx(ctx context.Context, tx pgx.Tx, tenant string, payload CreateTransactionPayload, portal *PortalCreate) (CreateResult, error) {
	result := CreateResult{Users: []UserInfo{}, Failures: []SelectionFailure{}}
	if err := accountselection.LockTenant(ctx, tx, tenant); err != nil {
		return result, err
	}
	if payload.ID != "" {
		var existing Transaction
		err := tx.QueryRow(ctx, `SELECT id,customer,platform,total_price,created_at FROM `+database.TenantTable(tenant, "transaction_ts")+` WHERE id=$1 ORDER BY created_at DESC LIMIT 1`, payload.ID).Scan(&existing.ID, &existing.Customer, &existing.Platform, &existing.TotalPrice, &existing.CreatedAt)
		if err == nil {
			if portal != nil {
				return result, ErrExistingPortalTransaction
			}
			result.Transaction = &existing
			result.Existing = true
			return result, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return result, err
		}
	}
	if portal != nil {
		var own bool
		if err := tx.QueryRow(ctx, `SELECT c.holds_capacity AND c.ap_id=$2 AND r.state='held' AND r.profile_id=$3 AND r.variant_id=$4
			FROM `+database.TenantTable(tenant, "portal_checkout")+` c JOIN `+database.TenantTable(tenant, "portal_reservation")+` r ON r.checkout_id=c.id WHERE c.id=$1 FOR UPDATE OF c,r`, portal.CheckoutID, portal.ID, portal.ProfileID, portal.VariantID).Scan(&own); err != nil {
			return result, err
		}
		if !own {
			return result, ErrUnavailable
		}
	}
	id := payload.ID
	if id == "" {
		id = generateRandomNumericID()
	}
	var variantIDs []int64
	for _, item := range payload.Items {
		if item.AccountProfileID == nil {
			variantIDs = append(variantIDs, item.ProductVariantID)
		}
	}
	if err := accountselection.LockVariants(ctx, tx, tenant, variantIDs); err != nil {
		return result, err
	}
	items := []TransactionItem{}
	accounts := map[int64]bool{}
	var total int64
	for _, item := range payload.Items {
		var accountID, profileID, productID, base, duration int64
		var productName string
		if item.AccountProfileID != nil {
			var actualVariant int64
			var count, maxUsers int
			var allowed bool
			err := tx.QueryRow(ctx, `SELECT ap.account_id,ap.max_user,COUNT(au.id),a.product_variant_id,v.product_id,v.base_price,p.name,v.duration,
				COALESCE((ap.allow_generate AND a.status<>'disable' AND a.freeze_until IS NULL),false)
				FROM `+database.TenantTable(tenant, "account_profile")+` ap JOIN `+database.TenantTable(tenant, "account")+` a ON a.id=ap.account_id
				JOIN `+database.TenantTable(tenant, "product_variant")+` v ON v.id=a.product_variant_id JOIN `+database.TenantTable(tenant, "product")+` p ON p.id=v.product_id
				LEFT JOIN `+database.TenantTable(tenant, "account_user")+` au ON au.account_profile_id=ap.id AND au.status='active'
				WHERE ap.id=$1 GROUP BY ap.id,ap.account_id,ap.max_user,a.product_variant_id,v.product_id,v.base_price,p.name,v.duration,ap.allow_generate,a.status,a.freeze_until`, *item.AccountProfileID).Scan(&accountID, &maxUsers, &count, &actualVariant, &productID, &base, &productName, &duration, &allowed)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return result, err
			}
			if errors.Is(err, pgx.ErrNoRows) || count >= maxUsers || (portal != nil && (!allowed || actualVariant != item.ProductVariantID)) {
				if portal != nil {
					return result, ErrUnavailable
				}
				result.Failures = append(result.Failures, SelectionFailure{"NOT_AVAILABLE", item.ProductVariantID, "-"})
				continue
			}
			profileID = *item.AccountProfileID
			if portal == nil {
				if err := accountselection.CheckNormal(ctx, tx, tenant, profileID); err != nil {
					if errors.Is(err, accountselection.ErrReservedCapacity) {
						result.Failures = append(result.Failures, SelectionFailure{"NOT_AVAILABLE", item.ProductVariantID, "-"})
						continue
					}
					return result, err
				}
			}
			if portal != nil {
				// Our held unit is replaced, not counted twice. Other held units
				// still constrain capacity; never steal another checkout's slot.
				var fits bool
				if err := tx.QueryRow(ctx, `SELECT $2::int+(SELECT count(*) FROM `+database.TenantTable(tenant, "portal_reservation")+` WHERE profile_id=$1 AND state='held')<=$3::int`, profileID, count, maxUsers).Scan(&fits); err != nil {
					return result, err
				}
				if !fits {
					return result, ErrUnavailable
				}
			}
		} else {
			candidate, err := accountselection.Select(ctx, tx, tenant, item.ProductVariantID)
			if errors.Is(err, pgx.ErrNoRows) {
				result.Failures = append(result.Failures, SelectionFailure{"NOT_AVAILABLE", item.ProductVariantID, "-"})
				continue
			}
			if err != nil {
				return result, err
			}
			if candidate.Status == "reserved" {
				result.Failures = append(result.Failures, SelectionFailure{"COOLDOWN", item.ProductVariantID, candidate.ProductName})
				continue
			}
			if candidate.Status == "cooldown" {
				result.Failures = append(result.Failures, SelectionFailure{"COOLDOWN", item.ProductVariantID, candidate.ProductName})
				continue
			}
			profileID, accountID, productID, base, duration = candidate.ProfileID, candidate.AccountID, candidate.ProductID, candidate.BasePrice, candidate.Duration
		}
		if portal != nil {
			duration = portal.DurationMillis
		}
		var expiry *time.Time
		if duration > 0 {
			if duration > math.MaxInt64/int64(time.Millisecond) {
				return result, errors.New("duration overflow")
			}
			value := time.Now().Add(time.Duration(duration) * time.Millisecond)
			expiry = &value
		}
		var user UserInfo
		err := tx.QueryRow(ctx, `INSERT INTO `+database.TenantTable(tenant, "account_user")+` (name,status,expired_at,account_profile_id,account_id) VALUES($1,'active',$2,$3,$4) RETURNING id,name,status,expired_at,account_profile_id,account_id,created_at,updated_at`, payload.Customer, expiry, profileID, accountID).Scan(&user.ID, &user.Name, &user.Status, &user.ExpiredAt, &user.AccountProfileID, &user.AccountID, &user.CreatedAt, &user.UpdatedAt)
		if err != nil {
			return result, err
		}
		price := base
		if item.Price != nil {
			price = *item.Price
		}
		if (price > 0 && total > math.MaxInt64-price) || (price < 0 && total < math.MinInt64-price) {
			return result, errors.New("total overflow")
		}
		total += price
		account, product, variant, userID := accountID, productID, item.ProductVariantID, user.ID
		items = append(items, TransactionItem{TransactionID: id, Price: price, AccountID: &account, AccountUserID: &userID, ProductID: &product, ProductVariantID: &variant})
		result.Users = append(result.Users, user)
		accounts[accountID] = true
	}
	if len(items) == 0 {
		return result, nil
	}
	ids := make([]int64, 0, len(accounts))
	for id := range accounts {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, account := range ids {
		_, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "account")+` SET status=CASE WHEN EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "account_user")+` WHERE account_id=$1 AND status='active') THEN 'active' ELSE 'ready' END,
			batch_end_date=(SELECT MAX(expired_at) FROM `+database.TenantTable(tenant, "account_user")+` WHERE account_id=$1 AND status='active'),
			batch_start_date=CASE WHEN EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "account_user")+` WHERE account_id=$1 AND status='active') THEN COALESCE(batch_start_date,(SELECT MIN(created_at) FROM `+database.TenantTable(tenant, "account_user")+` WHERE account_id=$1 AND status='active'),NOW()) ELSE NULL END
			WHERE id=$1 AND status<>'disable'`, account)
		if err != nil {
			return result, fmt.Errorf("sync account: %w", err)
		}
	}
	var sale Transaction
	if err := tx.QueryRow(ctx, `INSERT INTO `+database.TenantTable(tenant, "transaction_ts")+` (id,customer,platform,total_price) VALUES($1,$2,$3,$4) RETURNING id,customer,platform,total_price,created_at`, id, payload.Customer, payload.Platform, total).Scan(&sale.ID, &sale.Customer, &sale.Platform, &sale.TotalPrice, &sale.CreatedAt); err != nil {
		return result, err
	}
	for i := range items {
		item := &items[i]
		if err := tx.QueryRow(ctx, `INSERT INTO `+database.TenantTable(tenant, "transaction_item_ts")+` (transaction_id,price,account_id,account_user_id,product_id,product_variant_id) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, id, item.Price, item.AccountID, item.AccountUserID, item.ProductID, item.ProductVariantID).Scan(&item.ID); err != nil {
			return result, err
		}
	}
	sale.Items = items
	result.Transaction = &sale
	if portal != nil {
		if err := accountselection.EndReservation(ctx, tx, tenant, portal.CheckoutID, "consumed", "fulfilled"); err != nil {
			return result, err
		}
	}
	return result, nil
}

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Item struct {
	ID          int64    `json:"id,string"`
	Name        string   `json:"name"`
	VariantName string   `json:"variant_name"`
	BasePrice   int64    `json:"base_price"`
	Duration    int64    `json:"duration"`
	ImageURL    *string  `json:"image_url"`
	Available   bool     `json:"available"`
	Rules       []string `json:"rules,omitempty"`
	Tags        []string `json:"tags"`
	variantID   int64
}

type PromoSnapshot struct {
	ID    uuid.UUID `json:"id"`
	Code  string    `json:"code"`
	Type  string    `json:"discount_type"`
	Value int64     `json:"discount_value"`
}
type SaleSnapshot struct {
	Version     int            `json:"version"`
	ListingID   int64          `json:"listing_id,string"`
	VariantID   int64          `json:"product_variant_id,string"`
	Name        string         `json:"name"`
	VariantName string         `json:"variant_name"`
	BasePrice   int64          `json:"base_price"`
	Principal   int64          `json:"principal"`
	Duration    int64          `json:"duration"`
	Rules       []string       `json:"rules"`
	Promo       *PromoSnapshot `json:"promo"`
}
type Quote struct {
	SaleSnapshot
	Hash      string `json:"quote_hash"`
	Available bool   `json:"available"`
}

func salesEnabled(ctx context.Context, tx pgx.Tx, tenant string) (bool, error) {
	var enabled bool
	err := tx.QueryRow(ctx, `SELECT sales_enabled FROM `+database.TenantTable(tenant, "portal_config")+` WHERE singleton`).Scan(&enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return enabled, classify(err)
}

func publicItemsQuery(tenant string) string {
	return `SELECT p.id,p.name,v.id,v.name,v.base_price,v.duration,m.storage_key,x.rules,x.tags FROM ` + database.TenantTable(tenant, "platform_product") + ` p JOIN ` + database.TenantTable(tenant, "platform_product_portal") + ` x ON x.platform_product_id=p.id JOIN ` + database.TenantTable(tenant, "product_variant") + ` v ON v.id=p.product_variant_id LEFT JOIN ` + database.TenantTable(tenant, "media_asset") + ` m ON m.id=x.image_media_id AND m.state='ready' WHERE p.platform='portal' AND x.active`
}

func scanItem(row pgx.Row) (Item, error) {
	var item Item
	var key *string
	err := row.Scan(&item.ID, &item.Name, &item.variantID, &item.VariantName, &item.BasePrice, &item.Duration, &key, &item.Rules, &item.Tags)
	if key != nil {
		value := "/_portal-media/" + *key
		item.ImageURL = &value
	}
	if item.Tags == nil {
		item.Tags = []string{}
	}
	return item, classify(err)
}

func available(ctx context.Context, tx pgx.Tx, tenant string, variant int64) (bool, error) {
	// Read-only snapshot observation, including held occupancy. Purchases must
	// recheck under the tenant lock; quotes never authorize/reserve a unit.
	candidate, err := accountselection.Observe(ctx, tx, tenant, variant)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, classify(err)
	}
	return candidate.Status == "available", nil
}

func (s *Store) Catalog(ctx context.Context, tenant string, page, limit int) ([]Item, int64, error) {
	if page < 1 || page > 1000000 || limit < 1 || limit > 100 {
		return nil, 0, invalid("invalid_pagination")
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return nil, 0, classify(err)
	}
	defer tx.Rollback(ctx)
	enabled, err := salesEnabled(ctx, tx, tenant)
	if err != nil {
		return nil, 0, err
	}
	items := []Item{}
	if !enabled {
		return items, 0, nil
	}
	var total int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+database.TenantTable(tenant, "platform_product_portal")+` WHERE active`).Scan(&total); err != nil {
		return nil, 0, classify(err)
	}
	rows, err := tx.Query(ctx, publicItemsQuery(tenant)+` ORDER BY p.id`)
	if err != nil {
		return nil, 0, classify(err)
	}
	all := []Item{}
	for rows.Next() {
		item, err := scanItem(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		all = append(all, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, 0, classify(err)
	}
	for i := range all {
		all[i].Available, err = available(ctx, tx, tenant, all[i].variantID)
		if err != nil {
			return nil, 0, err
		}
	}
	// Sort globally before pagination: available listings first, then
	// out-of-stock, preserving id ASC order inside each group.
	ordered := make([]Item, 0, len(all))
	for _, item := range all {
		if item.Available {
			ordered = append(ordered, item)
		}
	}
	for _, item := range all {
		if !item.Available {
			ordered = append(ordered, item)
		}
	}
	start := (page - 1) * limit
	if start >= len(ordered) {
		return []Item{}, total, nil
	}
	end := min(start+limit, len(ordered))
	return ordered[start:end], total, nil
}

func (s *Store) Detail(ctx context.Context, tenant string, id int64) (Item, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return Item{}, classify(err)
	}
	defer tx.Rollback(ctx)
	enabled, err := salesEnabled(ctx, tx, tenant)
	if err != nil {
		return Item{}, err
	}
	if !enabled {
		return Item{}, &Error{404, "listing_not_found"}
	}
	item, err := scanItem(tx.QueryRow(ctx, publicItemsQuery(tenant)+` AND p.id=$1`, id))
	if err != nil {
		return Item{}, err
	}
	item.Available, err = available(ctx, tx, tenant, item.variantID)
	return item, err
}

// Quote snapshots sale terms in one consistent DB view. Recompute inside the
// future checkout transaction; a client hash is never authority for a price.
func (s *Store) Quote(ctx context.Context, tenant string, id int64, promoCode string) (Quote, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return Quote{}, classify(err)
	}
	defer tx.Rollback(ctx)
	return s.QuoteInTx(ctx, tx, tenant, id, promoCode)
}

// QuoteInTx recomputes the same sale terms inside the caller's authoritative
// checkout transaction, after its tenant capacity lock. No reservation/effects.
func (s *Store) QuoteInTx(ctx context.Context, tx pgx.Tx, tenant string, id int64, promoCode string) (Quote, error) {
	enabled, err := salesEnabled(ctx, tx, tenant)
	if err != nil {
		return Quote{}, err
	}
	if !enabled {
		return Quote{}, conflict("sales_disabled")
	}
	item, err := scanItem(tx.QueryRow(ctx, publicItemsQuery(tenant)+` AND p.id=$1`, id))
	if err != nil {
		return Quote{}, err
	}
	snapshot := SaleSnapshot{Version: 1, ListingID: item.ID, VariantID: item.variantID, Name: item.Name, VariantName: item.VariantName, BasePrice: item.BasePrice, Duration: item.Duration, Rules: item.Rules}
	kind := ""
	var discount int64
	promoCode = strings.ToUpper(strings.TrimSpace(promoCode))
	if promoCode != "" {
		promo, err := scanPromo(tx.QueryRow(ctx, `SELECT `+promoColumns+` FROM `+database.TenantTable(tenant, "portal_promo")+` WHERE code=$1 AND active AND (platform_product_id IS NULL OR platform_product_id=$2)`, promoCode, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return Quote{}, invalid("promo_invalid")
		}
		if err != nil {
			return Quote{}, classify(err)
		}
		kind, discount = promo.DiscountType, promo.DiscountValue
		snapshot.Promo = &PromoSnapshot{ID: promo.ID, Code: promo.Code, Type: kind, Value: discount}
	}
	snapshot.Principal, err = Price(item.BasePrice, kind, discount)
	if err != nil {
		return Quote{}, err
	}
	bytes, err := json.Marshal(snapshot)
	if err != nil {
		return Quote{}, classify(err)
	}
	hash := sha256.Sum256(bytes)
	stock, err := available(ctx, tx, tenant, item.variantID)
	if err != nil {
		return Quote{}, err
	}
	return Quote{SaleSnapshot: snapshot, Hash: hex.EncodeToString(hash[:]), Available: stock}, nil
}

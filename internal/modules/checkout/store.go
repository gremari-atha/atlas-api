package checkout

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/modules/catalog"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrIdempotencyConflict = errors.New("idempotency_conflict")
var ErrActiveCheckout = errors.New("active_checkout_exists")
var ErrInvalidIntent = errors.New("invalid_checkout")
var ErrSalesDisabled = errors.New("sales_disabled")
var ErrOutOfStock = errors.New("out_of_stock")
var ErrPaymentsUnavailable = errors.New("payments_unavailable")

type QuoteChanged struct{ Quote catalog.Quote }

func (*QuoteChanged) Error() string { return "quote_changed" }

type Scope struct {
	Tenant              string
	PortalID, BrowserID uuid.UUID
}
type Input struct {
	ListingID    int64  `json:"listing_id,string"`
	CustomerName string `json:"customer_name"`
	PromoCode    string `json:"promo_code,omitempty"`
	QuoteHash    string `json:"quote_hash"`
}
type Intent struct {
	ID               uuid.UUID `json:"id"`
	SupportReference string    `json:"support_reference"`
	PaymentState     string    `json:"payment_state"`
}
type Store struct {
	db       *pgxpool.Pool
	limiter  *Limiter
	readOnly bool
}

func NewStore(db *pgxpool.Pool, limiter *Limiter) *Store { return &Store{db: db, limiter: limiter} }

// NewReadOnlyStore preserves saved-intent resume when payment integration is
// unavailable, without allowing new holds that cannot reach a provider.
func NewReadOnlyStore(db *pgxpool.Pool) *Store { return &Store{db: db, readOnly: true} }

// Prepare durably saves intent+snapshot+buyer link+concrete hold. No provider
// call happens before commit, and retries first resolve the browser's saved
// intent even when sales/limiter are now unavailable. Scope is server authority.
func (s *Store) Prepare(ctx context.Context, scope Scope, input Input, key, ip string) (Intent, bool, error) {
	input.CustomerName = strings.TrimSpace(input.CustomerName)
	input.PromoCode = strings.ToUpper(strings.TrimSpace(input.PromoCode))
	input.QuoteHash = strings.ToLower(input.QuoteHash)
	keyID, keyErr := uuid.Parse(key)
	quoteBytes, quoteErr := hex.DecodeString(input.QuoteHash)
	if scope.PortalID == uuid.Nil || scope.BrowserID == uuid.Nil || scope.Tenant == "" || input.ListingID < 1 || !utf8.ValidString(input.CustomerName) || utf8.RuneCountInString(input.CustomerName) < 1 || utf8.RuneCountInString(input.CustomerName) > 100 || len(input.PromoCode) > 12 || quoteErr != nil || len(quoteBytes) != 32 || keyErr != nil || keyID.String() != key {
		return Intent{}, false, ErrInvalidIntent
	}
	for _, r := range input.CustomerName {
		if unicode.IsControl(r) {
			return Intent{}, false, ErrInvalidIntent
		}
	}
	normalized, err := json.Marshal(input)
	if err != nil {
		return Intent{}, false, ErrInvalidIntent
	}
	hash := sha256.Sum256(normalized)
	tx, err := accountselection.Begin(ctx, s.db, scope.Tenant)
	if err != nil {
		return Intent{}, false, err
	}
	defer tx.Rollback(ctx)
	var intent Intent
	var oldHash []byte
	err = tx.QueryRow(ctx, `SELECT id,support_reference,payment_state,intent_hash FROM `+database.TenantTable(scope.Tenant, "portal_checkout")+` WHERE portal_id=$1 AND browser_id=$2 AND client_intent_key=$3`, scope.PortalID, scope.BrowserID, key).Scan(&intent.ID, &intent.SupportReference, &intent.PaymentState, &oldHash)
	if err == nil {
		if subtle.ConstantTimeCompare(oldHash, hash[:]) != 1 {
			return intent, false, ErrIdempotencyConflict
		}
		return intent, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Intent{}, false, err
	}
	err = tx.QueryRow(ctx, `SELECT id,support_reference,payment_state FROM `+database.TenantTable(scope.Tenant, "portal_checkout")+` WHERE portal_id=$1 AND browser_id=$2 AND holds_capacity`, scope.PortalID, scope.BrowserID).Scan(&intent.ID, &intent.SupportReference, &intent.PaymentState)
	if err == nil {
		return intent, false, ErrActiveCheckout
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Intent{}, false, err
	}
	var paymentConfig, integration uuid.UUID
	var merchant string
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT sales_enabled FROM `+database.TenantTable(scope.Tenant, "portal_config")+` WHERE portal_id=$1 AND singleton`, scope.PortalID).Scan(&enabled); errors.Is(err, pgx.ErrNoRows) {
		return Intent{}, false, ErrSalesDisabled
	} else if err != nil {
		return Intent{}, false, err
	}
	if !enabled {
		return Intent{}, false, ErrSalesDisabled
	}
	if s.readOnly {
		return Intent{}, false, ErrPaymentsUnavailable
	}
	err = tx.QueryRow(ctx, `SELECT c.current_payment_config_id,p.integration_identity,p.merchant_code FROM `+database.TenantTable(scope.Tenant, "portal_config")+` c JOIN `+database.TenantTable(scope.Tenant, "portal_payment_config")+` p ON p.id=c.current_payment_config_id WHERE c.portal_id=$1 AND c.singleton`, scope.PortalID).Scan(&paymentConfig, &integration, &merchant)
	if err != nil {
		return Intent{}, false, err
	}
	quote, err := catalog.NewStore(s.db).QuoteInTx(ctx, tx, scope.Tenant, input.ListingID, input.PromoCode)
	if err != nil {
		return Intent{}, false, err
	}
	if quote.Hash != input.QuoteHash {
		return Intent{}, false, &QuoteChanged{quote}
	}
	if !quote.Available {
		return Intent{}, false, ErrOutOfStock
	}
	intent = Intent{ID: uuid.New(), SupportReference: "AT-" + uuid.New().String(), PaymentState: "creating"}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return Intent{}, false, err
	}
	ap := "AP" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(random[:])
	snapshot, err := json.Marshal(quote.SaleSnapshot)
	if err != nil {
		return Intent{}, false, err
	}
	providerKey := "atlas-portal:" + scope.PortalID.String() + ":" + intent.ID.String()
	providerReference := "portal:" + scope.PortalID.String() + ":" + intent.ID.String()
	orderID := "atlas-portal-" + strings.ReplaceAll(intent.ID.String(), "-", "")
	request, err := json.Marshal(struct {
		OrderID   string `json:"order_id"`
		Merchant  string `json:"merchant_code"`
		Amount    int64  `json:"amount"`
		Mode      string `json:"mode"`
		Reference string `json:"reference_id"`
	}{orderID, merchant, quote.Principal, "qris_payload", providerReference})
	if err != nil {
		return Intent{}, false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO `+database.TenantTable(scope.Tenant, "portal_checkout")+` (id,portal_id,browser_id,client_intent_key,intent_hash,support_reference,ap_id,listing_id,product_variant_id,customer_name,snapshot,quote_hash,payment_config_id,notipay_scope_id,notipay_reference,notipay_idempotency_key,notipay_request,principal,notipay_order_id,payment_state,next_action_at,purge_after)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,'creating',NOW(),NOW()+INTERVAL '1 year')`, intent.ID, scope.PortalID, scope.BrowserID, key, hash[:], intent.SupportReference, ap, input.ListingID, quote.VariantID, input.CustomerName, snapshot, quoteBytes, paymentConfig, integration, providerReference, providerKey, request, quote.Principal, orderID)
	if err != nil {
		return Intent{}, false, err
	}
	if _, err := accountselection.Reserve(ctx, tx, scope.Tenant, intent.ID, quote.VariantID); err != nil {
		if errors.Is(err, accountselection.ErrReservedCapacity) {
			err = ErrOutOfStock
		}
		return Intent{}, false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO `+database.TenantTable(scope.Tenant, "portal_browser_link")+` (checkout_id,browser_id,kind,expires_at) SELECT id,browser_id,'buyer',purge_after FROM `+database.TenantTable(scope.Tenant, "portal_checkout")+` WHERE id=$1`, intent.ID); err != nil {
		return Intent{}, false, err
	}
	if err := s.limiter.Allow(ctx, scope.PortalID, scope.BrowserID, ip, intent.ID); err != nil {
		return Intent{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Intent{}, false, err
	}
	return intent, false, nil
}

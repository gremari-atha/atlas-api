// Package portalaccess authorizes browser-bound access to an existing fulfilled
// purchase. Claims and opens never allocate users or invoke transaction creation.
package portalaccess

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/security"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Error struct {
	Status          int
	Code, Reference string
}

func (e *Error) Error() string                        { return e.Code }
func denied(status int, code, reference string) error { return &Error{status, code, reference} }

func withReference(err *error, reference string) {
	if *err == nil {
		return
	}
	var known *Error
	if !errors.As(*err, &known) {
		*err = denied(503, "access_unavailable", reference)
	}
}

type Store struct {
	db        *pgxpool.Pool
	origin    string
	otpCrypto *security.OTPCrypto
}

func NewStore(db *pgxpool.Pool, origin string, crypto *security.OTPCrypto) *Store {
	return &Store{db, origin, crypto}
}

type Window struct {
	ID              uuid.UUID `json:"id"`
	ServerTime      time.Time `json:"server_time"`
	AccessExpiresAt time.Time `json:"access_expires_at"`
}
type Step struct {
	ImageURL    *string `json:"image_url,omitempty"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
}
type ProfileMetadataEntry struct {
	Title string `json:"title"`
	Value string `json:"value"`
}
type Account struct {
	Window
	Login           string                 `json:"login"`
	Password        string                 `json:"password"`
	Profile         string                 `json:"profile"`
	ProfileMetadata []ProfileMetadataEntry `json:"profile_metadata"`
	EnableInbox     bool                   `json:"enable_inbox"`
	EnableOTP       bool                   `json:"enable_otp"`
	Steps           []Step                 `json:"login_steps"`
}

type profileMetadataConfig struct {
	Title    string `json:"title"`
	Metadata string `json:"metadata"`
}

const missingProfileMetadata = "-"

// resolveProfileMetadata maps tenant-configured display titles to the obtained
// account profile's metadata JSON. Keys are matched exactly at the top level.
func resolveProfileMetadata(configured []byte, raw *string) []ProfileMetadataEntry {
	result := []ProfileMetadataEntry{}
	var items []profileMetadataConfig
	if len(configured) > 0 && string(configured) != "null" {
		if json.Unmarshal(configured, &items) != nil {
			items = nil
		}
	}
	values := map[string]any{}
	if raw != nil && strings.TrimSpace(*raw) != "" {
		decoder := json.NewDecoder(strings.NewReader(*raw))
		decoder.UseNumber()
		var parsed any
		if decoder.Decode(&parsed) == nil {
			if object, ok := parsed.(map[string]any); ok {
				values = object
			}
		}
	}
	for _, item := range items {
		result = append(result, ProfileMetadataEntry{
			Title: item.Title,
			Value: resolveMetadataValue(values, item.Metadata),
		})
	}
	return result
}

func resolveMetadataValue(values map[string]any, key string) string {
	raw, ok := values[key]
	if !ok || raw == nil {
		return missingProfileMetadata
	}
	switch value := raw.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			return missingProfileMetadata
		}
		return value
	case json.Number:
		return value.String()
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(value)
	default:
		return missingProfileMetadata
	}
}

var apPattern = regexp.MustCompile(`^AP[A-Z2-7]{26}$`)

type grant struct {
	id                                       uuid.UUID
	reference, state                         string
	user, account, profile, variant, listing *int64
	cutoff, retention, now                   time.Time
	opened, deadline                         *time.Time
	owner                                    *uuid.UUID
}

func load(ctx context.Context, tx pgx.Tx, scope checkout.Scope, id uuid.UUID, byCode string) (grant, error) {
	var g grant
	query := `SELECT c.id,c.support_reference,c.fulfillment_state,c.account_user_id,c.account_id,c.profile_id,c.product_variant_id,c.listing_id,c.purge_after,a.retention_deadline,a.opened_at,a.access_expires_at,a.owner_browser_id,clock_timestamp()
		FROM ` + database.TenantTable(scope.Tenant, "portal_checkout") + ` c JOIN ` + database.TenantTable(scope.Tenant, "portal_access") + ` a ON a.checkout_id=c.id WHERE c.portal_id=$1`
	args := []any{scope.PortalID}
	if byCode != "" {
		query += ` AND c.ap_id=$2`
		args = append(args, byCode)
	} else {
		query += ` AND c.id=$2 AND EXISTS(SELECT 1 FROM ` + database.TenantTable(scope.Tenant, "portal_browser_link") + ` b WHERE b.checkout_id=c.id AND b.browser_id=$3 AND b.expires_at>clock_timestamp())`
		args = append(args, id, scope.BrowserID)
	}
	err := tx.QueryRow(ctx, query+` FOR UPDATE OF c,a`, args...).Scan(&g.id, &g.reference, &g.state, &g.user, &g.account, &g.profile, &g.variant, &g.listing, &g.cutoff, &g.retention, &g.opened, &g.deadline, &g.owner, &g.now)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, denied(404, "unauthorized_checkout", "")
	}
	if err != nil {
		return g, err
	}
	g.now = g.now.UTC()
	g.cutoff = g.cutoff.UTC()
	g.retention = g.retention.UTC()
	if g.state != "ready" {
		return g, denied(404, "unauthorized_checkout", "")
	}
	if !g.now.Before(g.cutoff) || !g.now.Before(g.retention) {
		return g, denied(410, "access_expired", g.reference)
	}
	return g, nil
}

// currentUser checks the original mapping on every request. Following a moved
// user to a new account or falling back from a deleted user would grant new rights.
func currentUser(ctx context.Context, tx pgx.Tx, scope checkout.Scope, g grant) (*time.Time, error) {
	var expiry *time.Time
	err := tx.QueryRow(ctx, `SELECT u.expired_at FROM `+database.TenantTable(scope.Tenant, "account_user")+` u
		JOIN `+database.TenantTable(scope.Tenant, "account")+` a ON a.id=u.account_id
		JOIN `+database.TenantTable(scope.Tenant, "account_profile")+` p ON p.id=u.account_profile_id AND p.account_id=a.id
		WHERE u.id=$1 AND u.account_id=$2 AND u.account_profile_id=$3 AND a.product_variant_id=$4 AND u.status='active' AND (u.expired_at IS NULL OR u.expired_at>clock_timestamp())`, g.user, g.account, g.profile, g.variant).Scan(&expiry)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, denied(410, "access_expired", g.reference)
	}
	return expiry, err
}

func authorize(ctx context.Context, tx pgx.Tx, scope checkout.Scope, g *grant) error {
	if g.opened == nil {
		return denied(403, "access_not_open", g.reference)
	}
	if g.owner == nil || *g.owner != scope.BrowserID {
		return denied(409, "access_used", g.reference)
	}
	expiry, err := currentUser(ctx, tx, scope, *g)
	if err != nil {
		return err
	}
	if g.deadline == nil {
		return denied(410, "access_expired", g.reference)
	}
	end := g.deadline.UTC()
	if expiry != nil && expiry.Before(end) {
		end = expiry.UTC()
	}
	if g.cutoff.Before(end) {
		end = g.cutoff
	}
	if g.retention.Before(end) {
		end = g.retention
	}
	if end.Before(*g.deadline) {
		// Once a shorter user/cutoff bound has been observed successfully,
		// later renewal must not expand this one-time information window.
		if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(scope.Tenant, "portal_access")+` SET access_expires_at=$2 WHERE checkout_id=$1`, g.id, end); err != nil {
			return err
		}
	}
	g.deadline = &end
	if !g.now.Before(end) {
		return denied(410, "access_expired", g.reference)
	}
	return nil
}

// Recheck time after blocking reads/locks and immediately before committing
// sensitive responses. Initial authorization cannot outlive its deadline.
func reauthorize(ctx context.Context, tx pgx.Tx, scope checkout.Scope, g *grant) error {
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&g.now); err != nil {
		return err
	}
	g.now = g.now.UTC()
	return authorize(ctx, tx, scope, g)
}

func (s *Store) Claim(ctx context.Context, scope checkout.Scope, code string) (_ uuid.UUID, err error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if !apPattern.MatchString(code) {
		return uuid.Nil, denied(404, "invalid_claim", "")
	}
	tx, err := accountselection.Begin(ctx, s.db, scope.Tenant)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx)
	g, err := load(ctx, tx, scope, uuid.Nil, code)
	if err != nil {
		var problem *Error
		if errors.As(err, &problem) && problem.Code == "unauthorized_checkout" {
			return uuid.Nil, denied(404, "invalid_claim", "")
		}
		return uuid.Nil, err
	}
	defer withReference(&err, g.reference)
	if g.opened != nil {
		if err := authorize(ctx, tx, scope, &g); err != nil {
			return uuid.Nil, err
		}
	} else {
		if _, err := currentUser(ctx, tx, scope, g); err != nil {
			return uuid.Nil, err
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO `+database.TenantTable(scope.Tenant, "portal_browser_link")+` (checkout_id,browser_id,kind,expires_at) VALUES($1,$2,'claim',$3) ON CONFLICT(checkout_id,browser_id) DO NOTHING`, g.id, scope.BrowserID, g.cutoff)
	if err != nil {
		return uuid.Nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, err
	}
	return g.id, nil
}

func (s *Store) Open(ctx context.Context, scope checkout.Scope, id uuid.UUID, accepted bool) (_ Window, err error) {
	tx, err := accountselection.Begin(ctx, s.db, scope.Tenant)
	if err != nil {
		return Window{}, err
	}
	defer tx.Rollback(ctx)
	g, err := load(ctx, tx, scope, id, "")
	if err != nil {
		return Window{}, err
	}
	defer withReference(&err, g.reference)
	if !accepted {
		return Window{}, denied(422, "acceptance_required", g.reference)
	}
	if g.opened == nil {
		expiry, err := currentUser(ctx, tx, scope, g)
		if err != nil {
			return Window{}, err
		}
		var windowMinutes int
		if err := tx.QueryRow(ctx, `SELECT access_window_minutes FROM `+database.TenantTable(scope.Tenant, "platform_product_portal")+` WHERE platform_product_id=$1`, g.listing).Scan(&windowMinutes); err != nil {
			return Window{}, err
		}
		end := g.now.Add(time.Duration(windowMinutes) * time.Minute)
		for _, cutoff := range []time.Time{g.cutoff, g.retention} {
			if cutoff.Before(end) {
				end = cutoff
			}
		}
		if expiry != nil && expiry.Before(end) {
			end = expiry.UTC()
		}
		_, err = tx.Exec(ctx, `UPDATE `+database.TenantTable(scope.Tenant, "portal_access")+` SET opened_at=$2,owner_browser_id=$3,access_expires_at=$4 WHERE checkout_id=$1 AND opened_at IS NULL`, id, g.now, scope.BrowserID, end)
		if err != nil {
			return Window{}, err
		}
		g.opened = &g.now
		g.owner = &scope.BrowserID
		g.deadline = &end
	}
	if err := reauthorize(ctx, tx, scope, &g); err != nil {
		return Window{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Window{}, err
	}
	return Window{id, g.now, *g.deadline}, nil
}

func (s *Store) Account(ctx context.Context, scope checkout.Scope, id uuid.UUID) (_ Account, err error) {
	tx, err := accountselection.Begin(ctx, s.db, scope.Tenant)
	if err != nil {
		return Account{}, err
	}
	defer tx.Rollback(ctx)
	g, err := load(ctx, tx, scope, id, "")
	if err != nil {
		return Account{}, err
	}
	defer withReference(&err, g.reference)
	if err := authorize(ctx, tx, scope, &g); err != nil {
		return Account{}, err
	}
	value := Account{Window: Window{id, g.now, *g.deadline}, ProfileMetadata: []ProfileMetadataEntry{}, Steps: []Step{}}
	var rawProfileMetadata *string
	var configuredMetadata []byte
	err = tx.QueryRow(ctx, `SELECT e.email,a.account_password,p.name,p.metadata,x.product_metadata,x.enable_inbox,x.enable_otp FROM `+database.TenantTable(scope.Tenant, "account")+` a JOIN `+database.TenantTable(scope.Tenant, "email")+` e ON e.id=a.email_id JOIN `+database.TenantTable(scope.Tenant, "account_profile")+` p ON p.id=$2 AND p.account_id=a.id JOIN `+database.TenantTable(scope.Tenant, "platform_product_portal")+` x ON x.platform_product_id=$3 WHERE a.id=$1`, g.account, g.profile, g.listing).Scan(&value.Login, &value.Password, &value.Profile, &rawProfileMetadata, &configuredMetadata, &value.EnableInbox, &value.EnableOTP)
	if err != nil {
		return Account{}, err
	}
	value.ProfileMetadata = resolveProfileMetadata(configuredMetadata, rawProfileMetadata)
	rows, err := tx.Query(ctx, `SELECT m.storage_key,s.title,s.description FROM `+database.TenantTable(scope.Tenant, "portal_login_step")+` s LEFT JOIN `+database.TenantTable(scope.Tenant, "media_asset")+` m ON m.id=s.image_media_id AND m.state='ready' WHERE s.platform_product_id=$1 ORDER BY s.position`, g.listing)
	if err != nil {
		return Account{}, err
	}
	for rows.Next() {
		var step Step
		var key *string
		if err := rows.Scan(&key, &step.Title, &step.Description); err != nil {
			rows.Close()
			return Account{}, err
		}
		if key != nil {
			url := s.origin + "/_portal-media/" + *key
			step.ImageURL = &url
		}
		value.Steps = append(value.Steps, step)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return Account{}, err
	}
	if err := reauthorize(ctx, tx, scope, &g); err != nil {
		return Account{}, err
	}
	value.Window = Window{id, g.now, *g.deadline}
	if err := tx.Commit(ctx); err != nil {
		return Account{}, err
	}
	return value, nil
}

// Status is a credential-free preview. It never starts the information window.
func (s *Store) Status(ctx context.Context, scope checkout.Scope, id uuid.UUID) (checkout.AccessView, error) {
	tx, err := accountselection.Begin(ctx, s.db, scope.Tenant)
	if err != nil {
		return checkout.AccessView{}, err
	}
	defer tx.Rollback(ctx)
	g, err := load(ctx, tx, scope, id, "")
	if err != nil {
		var known *Error
		if errors.As(err, &known) && known.Code == "access_expired" {
			return checkout.AccessView{State: "expired"}, nil
		}
		return checkout.AccessView{}, err
	}
	if g.opened == nil {
		if _, err := currentUser(ctx, tx, scope, g); err != nil {
			var known *Error
			if errors.As(err, &known) {
				return checkout.AccessView{State: "unavailable"}, nil
			}
			return checkout.AccessView{}, err
		}
		return checkout.AccessView{State: "unopened"}, nil
	}
	if err := reauthorize(ctx, tx, scope, &g); err != nil {
		var known *Error
		if errors.As(err, &known) {
			if known.Code == "access_used" {
				return checkout.AccessView{State: "used"}, nil
			}
			return checkout.AccessView{State: "expired"}, nil
		}
		return checkout.AccessView{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return checkout.AccessView{}, err
	}
	return checkout.AccessView{State: "open", AccessExpiresAt: g.deadline}, nil
}

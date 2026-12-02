// Package catalog owns portal sale configuration and customer-safe quotations.
package catalog

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"atlas-api/internal/database"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Error struct {
	Status int
	Code   string
}

func (e *Error) Error() string   { return e.Code }
func invalid(code string) error  { return &Error{422, code} }
func conflict(code string) error { return &Error{409, code} }
func classify(err error) error {
	if err == nil {
		return nil
	}
	var known *Error
	if errors.As(err, &known) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return &Error{404, "listing_not_found"}
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return conflict("listing_exists")
		case "23503", "23001":
			return conflict("listing_in_use")
		case "23514":
			return invalid("listing_invalid")
		}
	}
	return &Error{503, "catalog_unavailable"}
}

type Step struct {
	ID           uuid.UUID  `json:"id"`
	ImageMediaID *uuid.UUID `json:"image_media_id"`
	Title        string     `json:"title"`
	Description  string     `json:"description"`
}
type Listing struct {
	Active       bool       `json:"active"`
	ImageMediaID *uuid.UUID `json:"image_media_id"`
	EnableOTP    bool       `json:"enable_otp"`
	EnableInbox  bool       `json:"enable_inbox"`
	SubjectIDs   []string   `json:"subject_ids"`
	Rules        []string   `json:"rules"`
	LoginSteps   []Step     `json:"login_steps"`
	Revision     int64      `json:"revision"`
}

type Store struct{ db *pgxpool.Pool }

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

type Querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func ReadListing(ctx context.Context, q Querier, tenant string, id int64) (*Listing, error) {
	value := &Listing{SubjectIDs: []string{}, Rules: []string{}, LoginSteps: []Step{}}
	err := q.QueryRow(ctx, `SELECT active,image_media_id,enable_otp,enable_inbox,rules,revision,ARRAY(SELECT email_subject_id::text FROM `+database.TenantTable(tenant, "portal_listing_subject")+` WHERE platform_product_id=$1 ORDER BY email_subject_id) FROM `+database.TenantTable(tenant, "platform_product_portal")+` WHERE platform_product_id=$1`, id).Scan(&value.Active, &value.ImageMediaID, &value.EnableOTP, &value.EnableInbox, &value.Rules, &value.Revision, &value.SubjectIDs)
	if err != nil {
		return nil, classify(err)
	}
	rows, err := q.Query(ctx, `SELECT id,image_media_id,title,description FROM `+database.TenantTable(tenant, "portal_login_step")+` WHERE platform_product_id=$1 ORDER BY position`, id)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	for rows.Next() {
		var step Step
		if err := rows.Scan(&step.ID, &step.ImageMediaID, &step.Title, &step.Description); err != nil {
			return nil, classify(err)
		}
		value.LoginSteps = append(value.LoginSteps, step)
	}
	return value, classify(rows.Err())
}

func validate(value *Listing) ([]int64, error) {
	if value.EnableInbox && len(value.SubjectIDs) == 0 {
		return nil, invalid("inbox_subject_required")
	}
	if len(value.SubjectIDs) > 100 || len(value.Rules) > 100 || len(value.LoginSteps) > 100 {
		return nil, invalid("listing_too_large")
	}
	ids := []int64{}
	seen := map[int64]bool{}
	for _, id := range value.SubjectIDs {
		number, err := strconv.ParseInt(id, 10, 64)
		if err != nil || number <= 0 || seen[number] {
			return nil, invalid("invalid_subject")
		}
		seen[number] = true
		ids = append(ids, number)
	}
	for i, rule := range value.Rules {
		rule = strings.TrimSpace(rule)
		if rule == "" || len(rule) > 2000 {
			return nil, invalid("invalid_rule")
		}
		value.Rules[i] = rule
	}
	for i := range value.LoginSteps {
		step := &value.LoginSteps[i]
		step.Title = strings.TrimSpace(step.Title)
		step.Description = strings.TrimSpace(step.Description)
		if step.Title == "" || len(step.Title) > 200 || step.Description == "" || len(step.Description) > 10000 {
			return nil, invalid("invalid_login_step")
		}
		if step.ID == uuid.Nil {
			step.ID = uuid.New()
		}
	}
	if value.Rules == nil {
		value.Rules = []string{}
	}
	return ids, nil
}

// Save atomically owns the parent, typed extension and its ordered children.
// id0 creates; edits require the current extension revision. Tenant lock also
// fences Media deletion and future checkout/reservation revalidation.
func (s *Store) Save(ctx context.Context, tenant string, id int64, name string, variantID int64, value Listing) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 || variantID <= 0 {
		return 0, invalid("invalid_listing")
	}
	subjectIDs, err := validate(&value)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, classify(err)
	}
	defer tx.Rollback(ctx)
	var owner string
	if err := tx.QueryRow(ctx, `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenant).Scan(&owner); err != nil {
		return 0, classify(err)
	}
	var variantExists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "product_variant")+` WHERE id=$1)`, variantID).Scan(&variantExists); err != nil {
		return 0, classify(err)
	}
	if !variantExists {
		return 0, invalid("variant_not_found")
	}
	for _, mediaID := range append([]*uuid.UUID{value.ImageMediaID}, stepImages(value.LoginSteps)...) {
		if mediaID == nil {
			continue
		}
		var ready bool
		err := tx.QueryRow(ctx, `SELECT state='ready' FROM `+database.TenantTable(tenant, "media_asset")+` WHERE id=$1 FOR SHARE`, mediaID).Scan(&ready)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !ready) {
			return 0, invalid("media_not_found")
		}
		if err != nil {
			return 0, classify(err)
		}
	}
	var subjects int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+database.TenantTable(tenant, "email_subject")+` WHERE id=ANY($1::bigint[])`, subjectIDs).Scan(&subjects); err != nil {
		return 0, classify(err)
	}
	if subjects != len(subjectIDs) {
		return 0, invalid("subject_not_found")
	}
	if id == 0 {
		if value.Revision != 0 {
			return 0, conflict("revision_conflict")
		}
		if err := tx.QueryRow(ctx, `INSERT INTO `+database.TenantTable(tenant, "platform_product")+` (platform,name,product_variant_id) VALUES('portal',$1,$2) RETURNING id`, name, variantID).Scan(&id); err != nil {
			return 0, classify(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+database.TenantTable(tenant, "platform_product_portal")+` (platform_product_id) VALUES($1)`, id); err != nil {
			return 0, classify(err)
		}
	} else {
		var revision, currentVariant int64
		if err := tx.QueryRow(ctx, `SELECT x.revision,p.product_variant_id FROM `+database.TenantTable(tenant, "platform_product_portal")+` x JOIN `+database.TenantTable(tenant, "platform_product")+` p ON p.id=x.platform_product_id WHERE p.id=$1 AND p.platform='portal' FOR UPDATE OF x,p`, id).Scan(&revision, &currentVariant); err != nil {
			return 0, classify(err)
		}
		if revision != value.Revision {
			return 0, conflict("revision_conflict")
		}
		if currentVariant != variantID {
			var held bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE listing_id=$1 AND holds_capacity)`, id).Scan(&held); err != nil {
				return 0, classify(err)
			}
			if held {
				return 0, conflict("listing_in_use")
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "platform_product")+` SET name=$2,product_variant_id=$3 WHERE id=$1`, id, name, variantID); err != nil {
			return 0, classify(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "platform_product_portal")+` SET revision=revision+1 WHERE platform_product_id=$1`, id); err != nil {
			return 0, classify(err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "platform_product_portal")+` SET active=$2,image_media_id=$3,enable_otp=$4,enable_inbox=$5,rules=$6,updated_at=NOW() WHERE platform_product_id=$1`, id, value.Active, value.ImageMediaID, value.EnableOTP, value.EnableInbox, value.Rules); err != nil {
		return 0, classify(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+database.TenantTable(tenant, "portal_listing_subject")+` WHERE platform_product_id=$1`, id); err != nil {
		return 0, classify(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+database.TenantTable(tenant, "portal_login_step")+` WHERE platform_product_id=$1`, id); err != nil {
		return 0, classify(err)
	}
	for _, subject := range subjectIDs {
		if _, err := tx.Exec(ctx, `INSERT INTO `+database.TenantTable(tenant, "portal_listing_subject")+` (platform_product_id,email_subject_id) VALUES($1,$2)`, id, subject); err != nil {
			return 0, classify(err)
		}
	}
	for index, step := range value.LoginSteps {
		if _, err := tx.Exec(ctx, `INSERT INTO `+database.TenantTable(tenant, "portal_login_step")+` (id,platform_product_id,position,image_media_id,title,description) VALUES($1,$2,$3,$4,$5,$6)`, step.ID, id, index, step.ImageMediaID, step.Title, step.Description); err != nil {
			return 0, classify(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, classify(err)
	}
	return id, nil
}

func stepImages(steps []Step) []*uuid.UUID {
	result := make([]*uuid.UUID, 0, len(steps))
	for _, step := range steps {
		result = append(result, step.ImageMediaID)
	}
	return result
}

func (s *Store) DeleteListing(ctx context.Context, tenant string, id int64) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return classify(err)
	}
	defer tx.Rollback(ctx)
	var owner string
	if err := tx.QueryRow(ctx, `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenant).Scan(&owner); err != nil {
		return classify(err)
	}
	var listing int64
	if err := tx.QueryRow(ctx, `SELECT platform_product_id FROM `+database.TenantTable(tenant, "platform_product_portal")+` WHERE platform_product_id=$1 FOR UPDATE`, id).Scan(&listing); err != nil {
		return classify(err)
	}
	for _, table := range []string{"portal_listing_subject", "portal_login_step", "platform_product_portal"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+database.TenantTable(tenant, table)+` WHERE platform_product_id=$1`, id); err != nil {
			return classify(err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+database.TenantTable(tenant, "platform_product")+` WHERE id=$1 AND platform='portal'`, id); err != nil {
		return classify(err)
	}
	return classify(tx.Commit(ctx))
}

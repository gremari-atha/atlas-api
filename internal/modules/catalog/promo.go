package catalog

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"atlas-api/internal/database"
	"atlas-api/internal/middleware"
	"atlas-api/internal/response"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type Promo struct {
	ID            uuid.UUID `json:"id"`
	Code          string    `json:"code"`
	Active        bool      `json:"active"`
	ListingID     *int64    `json:"platform_product_id,string"`
	DiscountType  string    `json:"discount_type"`
	DiscountValue int64     `json:"discount_value"`
	Revision      int64     `json:"revision"`
}

type promoInput struct {
	Code          *string         `json:"code"`
	Active        *bool           `json:"active"`
	Target        json.RawMessage `json:"platform_product_id"`
	DiscountType  *string         `json:"discount_type"`
	DiscountValue *int64          `json:"discount_value"`
	Revision      int64           `json:"revision"`
}

var promoCode = regexp.MustCompile(`^[A-Z0-9]{3,12}$`)

const promoColumns = `id,code,active,platform_product_id,discount_type,discount_value,revision`

func scanPromo(row pgx.Row) (Promo, error) {
	var promo Promo
	err := row.Scan(&promo.ID, &promo.Code, &promo.Active, &promo.ListingID, &promo.DiscountType, &promo.DiscountValue, &promo.Revision)
	return promo, err
}

func (s *Store) RegisterRoutes(r chi.Router, auth *middleware.AuthMiddleware) {
	r.Route("/promo", func(r chi.Router) {
		r.Use(auth.TenantAuth)
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				next.ServeHTTP(w, r)
			})
		})
		r.Get("/", s.listPromos)
		r.Post("/", s.savePromo)
		r.Get("/{id}", s.getPromo)
		r.Patch("/{id}", s.savePromo)
		r.Delete("/{id}", s.deletePromo)
	})
}

func callerTenant(r *http.Request) string {
	user, _ := middleware.GetUserContext(r.Context())
	return user.TenantID
}
func writeError(w http.ResponseWriter, err error) {
	var problem *Error
	if !errors.As(err, &problem) {
		problem = &Error{503, "catalog_unavailable"}
	}
	response.JSON(w, problem.Status, map[string]any{"error": map[string]string{"code": problem.Code, "message": problem.Code}})
}
func promoProblem(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return &Error{404, "promo_not_found"}
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return conflict("promo_exists")
	}
	return classify(err)
}
func readJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeError(w, &Error{415, "json_required"})
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, &Error{400, "invalid_request"})
		return false
	}
	return true
}

func (s *Store) savePromo(w http.ResponseWriter, r *http.Request) {
	var input promoInput
	if !readJSON(w, r, &input) {
		return
	}
	tenant := callerTenant(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, classify(err))
		return
	}
	defer tx.Rollback(r.Context())
	var owner string
	if err := tx.QueryRow(r.Context(), `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenant).Scan(&owner); err != nil {
		writeError(w, classify(err))
		return
	}
	promo := Promo{ID: uuid.New(), Active: true, Revision: 1}
	creating := r.Method == http.MethodPost
	if !creating {
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeError(w, &Error{404, "promo_not_found"})
			return
		}
		promo, err = scanPromo(tx.QueryRow(r.Context(), `SELECT `+promoColumns+` FROM `+database.TenantTable(tenant, "portal_promo")+` WHERE id=$1 FOR UPDATE`, id))
		if err != nil {
			writeError(w, promoProblem(err))
			return
		}
		if promo.Revision != input.Revision {
			writeError(w, conflict("revision_conflict"))
			return
		}
		promo.Revision++
	} else if input.Revision != 0 {
		writeError(w, conflict("revision_conflict"))
		return
	}
	if input.Code != nil {
		promo.Code = strings.ToUpper(strings.TrimSpace(*input.Code))
	}
	if input.Active != nil {
		promo.Active = *input.Active
	}
	if input.DiscountType != nil {
		promo.DiscountType = *input.DiscountType
	}
	if input.DiscountValue != nil {
		promo.DiscountValue = *input.DiscountValue
	}
	if input.Target != nil {
		promo.ListingID = nil
		if string(input.Target) != "null" {
			var text string
			var id int64
			if json.Unmarshal(input.Target, &text) != nil {
				writeError(w, invalid("invalid_promo_scope"))
				return
			}
			id, err = strconv.ParseInt(text, 10, 64)
			if err != nil || id <= 0 {
				writeError(w, invalid("invalid_promo_scope"))
				return
			}
			promo.ListingID = &id
		}
	}
	if !promoCode.MatchString(promo.Code) || promo.DiscountValue <= 0 || (promo.DiscountType == "price" && promo.DiscountValue > 10000000) || (promo.DiscountType != "percent" && promo.DiscountType != "nominal" && promo.DiscountType != "price") || (promo.DiscountType == "percent" && promo.DiscountValue >= 100) {
		writeError(w, invalid("promo_invalid"))
		return
	}
	if promo.ListingID != nil {
		var base int64
		err := tx.QueryRow(r.Context(), `SELECT v.base_price FROM `+database.TenantTable(tenant, "platform_product_portal")+` x JOIN `+database.TenantTable(tenant, "platform_product")+` p ON p.id=x.platform_product_id JOIN `+database.TenantTable(tenant, "product_variant")+` v ON v.id=p.product_variant_id WHERE p.id=$1 AND p.platform='portal'`, *promo.ListingID).Scan(&base)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, invalid("invalid_promo_scope"))
			return
		}
		if err != nil {
			writeError(w, classify(err))
			return
		}
		if _, err := Price(base, promo.DiscountType, promo.DiscountValue); err != nil {
			writeError(w, err)
			return
		}
	}
	if creating {
		_, err = tx.Exec(r.Context(), `INSERT INTO `+database.TenantTable(tenant, "portal_promo")+` (id,code,active,platform_product_id,discount_type,discount_value) VALUES($1,$2,$3,$4,$5,$6)`, promo.ID, promo.Code, promo.Active, promo.ListingID, promo.DiscountType, promo.DiscountValue)
	} else {
		_, err = tx.Exec(r.Context(), `UPDATE `+database.TenantTable(tenant, "portal_promo")+` SET code=$2,active=$3,platform_product_id=$4,discount_type=$5,discount_value=$6,revision=$7,updated_at=NOW() WHERE id=$1`, promo.ID, promo.Code, promo.Active, promo.ListingID, promo.DiscountType, promo.DiscountValue, promo.Revision)
	}
	if err != nil {
		writeError(w, promoProblem(err))
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, classify(err))
		return
	}
	status := 200
	if creating {
		status = 201
	}
	response.JSON(w, status, map[string]any{"data": promo})
}

func (s *Store) getPromo(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, &Error{404, "promo_not_found"})
		return
	}
	promo, err := scanPromo(s.db.QueryRow(r.Context(), `SELECT `+promoColumns+` FROM `+database.TenantTable(callerTenant(r), "portal_promo")+` WHERE id=$1`, id))
	if err != nil {
		writeError(w, promoProblem(err))
		return
	}
	response.JSON(w, 200, map[string]any{"data": promo})
}

func (s *Store) listPromos(w http.ResponseWriter, r *http.Request) {
	page, limit, _ := response.ParsePagination(r)
	limit = min(limit, 100)
	if page > 1000000 {
		writeError(w, invalid("invalid_pagination"))
		return
	}
	var count int64
	if s.db.QueryRow(r.Context(), `SELECT count(*) FROM `+database.TenantTable(callerTenant(r), "portal_promo")).Scan(&count) != nil {
		writeError(w, classify(errors.New("count failed")))
		return
	}
	rows, err := s.db.Query(r.Context(), `SELECT `+promoColumns+` FROM `+database.TenantTable(callerTenant(r), "portal_promo")+` ORDER BY created_at DESC,id LIMIT $1 OFFSET $2`, limit, (page-1)*limit)
	if err != nil {
		writeError(w, classify(err))
		return
	}
	defer rows.Close()
	promos := []Promo{}
	for rows.Next() {
		value, err := scanPromo(rows)
		if err != nil {
			writeError(w, classify(err))
			return
		}
		promos = append(promos, value)
	}
	if rows.Err() != nil {
		writeError(w, classify(rows.Err()))
		return
	}
	response.JSON(w, 200, response.NewPaginationResponse(promos, count, page, limit))
}

func (s *Store) deletePromo(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, &Error{404, "promo_not_found"})
		return
	}
	tenant := callerTenant(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, classify(err))
		return
	}
	defer tx.Rollback(r.Context())
	var owner string
	if tx.QueryRow(r.Context(), `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenant).Scan(&owner) != nil {
		writeError(w, &Error{503, "catalog_unavailable"})
		return
	}
	var used bool
	if tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "portal_checkout")+` WHERE snapshot->'promo'->>'id'=$1)`, id.String()).Scan(&used) != nil {
		writeError(w, &Error{503, "catalog_unavailable"})
		return
	}
	if used {
		writeError(w, conflict("promo_in_use"))
		return
	}
	result, err := tx.Exec(r.Context(), `DELETE FROM `+database.TenantTable(tenant, "portal_promo")+` WHERE id=$1`, id)
	if err != nil {
		writeError(w, classify(err))
		return
	}
	if result.RowsAffected() != 1 {
		writeError(w, &Error{404, "promo_not_found"})
		return
	}
	if tx.Commit(r.Context()) != nil {
		writeError(w, &Error{503, "catalog_unavailable"})
		return
	}
	w.WriteHeader(204)
}

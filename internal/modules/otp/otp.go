package otp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/middleware"
	"atlas-api/internal/ratelimit"
	"atlas-api/internal/response"
	"atlas-api/internal/security"
	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

type Handler struct {
	db      *pgxpool.Pool
	crypto  *security.OTPCrypto
	limiter *ratelimit.RedisLimiter
}

func NewHandler(db *pgxpool.Pool, redisClient redis.Cmdable, crypto *security.OTPCrypto) *Handler {
	return &Handler{db: db, crypto: crypto, limiter: ratelimit.NewRedis(redisClient)}
}
func tenant(r *http.Request) string {
	u, _ := middleware.GetUserContext(r.Context())
	return u.TenantID
}
func keyTenant(r *http.Request) string { return tenant(r) }
func keyOTP(r *http.Request) string    { return tenant(r) + ":" + chi.URLParam(r, "id") }

func (h *Handler) RegisterRoutes(r chi.Router, auth *middleware.AuthMiddleware) {
	minute := time.Minute
	preview := ratelimit.Policy{Limit: 30, Window: minute, FailOpen: true, Prefix: "otp-preview"}
	imports := ratelimit.Policy{Limit: 10, Window: minute, FailOpen: true, Prefix: "otp-import"}
	exports := ratelimit.Policy{Limit: 10, Window: minute, FailOpen: true, Prefix: "otp-export"}
	r.Route("/otp", func(r chi.Router) {
		r.Use(auth.TenantAuth)
		r.Get("/", h.list)
		r.Get("/{id}", h.get)
		r.With(maxBody(64<<10)).Post("/", h.create)
		r.With(maxBody(64<<10)).Patch("/{id}", h.update)
		r.Delete("/{id}", h.delete)
		r.With(h.limiter.Middleware(preview, keyTenant), maxBody(64<<10)).Post("/preview", h.preview)
		r.Post("/{id}/code", h.code)
		r.Post("/by-account/{accountId}/code", h.codeByAccount)
		r.With(h.limiter.Middleware(imports, keyTenant), maxBody(2<<20)).Post("/import/preview", h.importPreview)
		r.With(h.limiter.Middleware(imports, keyTenant), maxBody(2<<20)).Post("/import", h.importPersist)
		r.With(h.limiter.Middleware(exports, keyOTP), maxBody(64<<10)).Post("/{id}/export", h.exportOne)
		r.With(h.limiter.Middleware(exports, keyTenant), maxBody(64<<10)).Post("/export", h.exportBatch)
	})
}
func maxBody(n int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, n)
			next.ServeHTTP(w, r)
		})
	}
}
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(v); err != nil {
		if strings.Contains(err.Error(), "request body too large") {
			response.Error(w, 413, "otp request body too large")
		} else {
			response.Error(w, 400, "invalid request body")
		}
		return false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		response.Error(w, 400, "invalid request body")
		return false
	}
	return true
}
func writeErr(w http.ResponseWriter, err error) {
	var d *domainError
	if errors.As(err, &d) {
		response.Error(w, d.status, d.message)
		return
	}
	slog.Error("otp operation failed", "err", err)
	response.Error(w, 500, "otp operation failed")
}
func audit(r *http.Request, event string, attrs ...any) {
	u, _ := middleware.GetUserContext(r.Context())
	base := []any{"event", event, "tenant_id", u.TenantID, "role", u.Role, "request_id", chimiddleware.GetReqID(r.Context()), "timestamp", time.Now().UTC()}
	slog.Info("otp audit", append(base, attrs...)...)
}

func prepareCreate(p CreateRequest) (Credential, *int64, error) {
	if p.URI != "" && p.Secret != "" {
		return Credential{}, nil, errDomain(400, "ambiguous otp create payload")
	}
	var c Credential
	var err error
	if p.URI != "" {
		c, err = ParseURI(p.URI)
		if err != nil {
			return c, nil, errDomain(400, err.Error())
		}
	} else {
		if p.Secret == "" || p.Label == nil || p.Type == nil {
			return c, nil, errDomain(400, "invalid otp secret")
		}
		c = Credential{Secret: p.Secret, Label: *p.Label, Type: *p.Type, Algorithm: "sha1", Digits: 6}
		if c.Type == "steamtotp" {
			c.Issuer = "Steam"
			c.Digits = 5
			q := 30
			c.Period = &q
		} else if c.Type == "hotp" {
			z := uint64(0)
			c.Counter = &z
		} else {
			q := 30
			c.Period = &q
		}
	}
	if p.Issuer != nil {
		c.Issuer = *p.Issuer
	}
	if p.Label != nil {
		c.Label = *p.Label
	}
	if p.Type != nil && p.URI == "" {
		c.Type = *p.Type
	}
	if p.Algorithm != nil {
		c.Algorithm = strings.ToLower(*p.Algorithm)
	}
	if p.Digits != nil {
		c.Digits = *p.Digits
	}
	if p.Period != nil {
		c.Period = p.Period
		c.Counter = nil
	}
	if p.Counter != nil {
		c.Counter = p.Counter
		c.Period = nil
	}
	c.Secret, err = NormalizeSecret(c.Secret)
	if err != nil {
		return c, nil, errDomain(400, err.Error())
	}
	if err = Validate(c); err != nil {
		return c, nil, errDomain(400, err.Error())
	}
	if _, err = Generate(c, time.Now()); err != nil {
		return c, nil, errDomain(400, "invalid otp secret")
	}
	return c, p.AccountID, nil
}

func (h *Handler) insert(ctx context.Context, tx pgx.Tx, tID string, c Credential, accountID *int64, source *string) (Record, error) {
	if accountID != nil {
		var ok bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM "+database.TenantTable(tID, "account")+" WHERE id=$1)", *accountID).Scan(&ok); err != nil {
			return Record{}, err
		}
		if !ok {
			return Record{}, errDomain(404, "account not found")
		}
	}
	enc, err := h.crypto.Encrypt(tID, c.Secret)
	if err != nil {
		return Record{}, err
	}
	fp := h.crypto.Fingerprint(tID, identity(c))
	var rec Record
	rec.Credential = c
	rec.Secret = ""
	err = tx.QueryRow(ctx, "INSERT INTO "+database.TenantTable(tID, "otp")+" (account_id,issuer,label,otp_type,algorithm,digits,period,counter,secret_encrypted,secret_fingerprint,source) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id,created_at,updated_at", accountID, nullString(c.Issuer), c.Label, c.Type, c.Algorithm, c.Digits, c.Period, c.Counter, enc, fp, source).Scan(&rec.ID, &rec.CreatedAt, &rec.UpdatedAt)
	if err != nil {
		return Record{}, mapPG(err)
	}
	rec.AccountID = accountID
	rec.Source = source
	return rec, nil
}
func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func mapPG(err error) error {
	var p *pgconn.PgError
	if errors.As(err, &p) && p.Code == "23505" {
		if strings.Contains(p.ConstraintName, "account") {
			return errDomain(409, "account already linked to another otp")
		}
		return errDomain(409, "otp already exists")
	}
	return err
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var p CreateRequest
	if !decode(w, r, &p) {
		return
	}
	c, a, e := prepareCreate(p)
	if e != nil {
		writeErr(w, e)
		return
	}
	tx, e := h.db.Begin(r.Context())
	if e != nil {
		writeErr(w, e)
		return
	}
	defer tx.Rollback(r.Context())
	rec, e := h.insert(r.Context(), tx, tenant(r), c, a, nil)
	if e == nil {
		e = tx.Commit(r.Context())
	}
	if e != nil {
		writeErr(w, e)
		return
	}
	rec.Account = h.accountInfo(r.Context(), tenant(r), rec.AccountID)
	audit(r, "create", "otp_id", rec.ID, "account_id", a)
	response.JSON(w, 201, rec)
}
func (h *Handler) preview(w http.ResponseWriter, r *http.Request) {
	var p PreviewRequest
	if !decode(w, r, &p) {
		return
	}
	c, e := ParseURI(p.URI)
	if e != nil {
		response.Error(w, 400, e.Error())
		return
	}
	code, e := Generate(c, time.Now())
	if e != nil {
		writeErr(w, e)
		return
	}
	response.JSON(w, 200, map[string]any{"issuer": c.Issuer, "label": c.Label, "otp_type": c.Type, "algorithm": c.Algorithm, "digits": c.Digits, "period": c.Period, "counter": c.Counter, "preview_code": code})
}

func scanRecord(row pgx.Row, h *Handler, tID string) (Record, error) {
	var x Record
	var issuer, source *string
	var enc string
	err := row.Scan(&x.ID, &x.AccountID, &issuer, &x.Label, &x.Type, &x.Algorithm, &x.Digits, &x.Period, &x.Counter, &enc, &source, &x.CreatedAt, &x.UpdatedAt)
	if err != nil {
		return x, err
	}
	if issuer != nil {
		x.Issuer = *issuer
	}
	x.Source = source
	x.Secret, err = h.crypto.Decrypt(tID, enc)
	return x, err
}
func selectCols() string {
	return "id,account_id,issuer,label,otp_type,algorithm,digits,period,counter,secret_encrypted,source,created_at,updated_at"
}
func (h *Handler) load(ctx context.Context, tID string, id int64) (Record, error) {
	x, e := scanRecord(h.db.QueryRow(ctx, "SELECT "+selectCols()+" FROM "+database.TenantTable(tID, "otp")+" WHERE id=$1", id), h, tID)
	if errors.Is(e, pgx.ErrNoRows) {
		return x, errDomain(404, "otp not found")
	}
	return x, e
}
func decorate(x *Record, now time.Time) error {
	code, e := Generate(x.Credential, now)
	if e != nil {
		return e
	}
	x.CurrentCode = code
	x.Secret = ""
	if x.Type != "hotp" {
		start := time.Unix(now.Unix()/int64(*x.Period)*int64(*x.Period), 0).UTC()
		end := start.Add(time.Duration(*x.Period) * time.Second)
		next := end.Add(time.Second)
		nc, _ := Generate(x.Credential, next)
		x.NextCode = nc
		x.WindowStart = &start
		x.ExpiresAt = &end
	}
	return nil
}

func (h *Handler) accountInfo(ctx context.Context, tenantID string, accountID *int64) *AccountInfo {
	if accountID == nil {
		return nil
	}
	var a AccountInfo
	a.ID = *accountID
	err := h.db.QueryRow(ctx, "SELECT COALESCE(a.label, ''), e.email, p.name, pv.name FROM "+database.TenantTable(tenantID, "account")+" a JOIN "+database.TenantTable(tenantID, "email")+" e ON e.id=a.email_id JOIN "+database.TenantTable(tenantID, "product_variant")+" pv ON pv.id=a.product_variant_id JOIN "+database.TenantTable(tenantID, "product")+" p ON p.id=pv.product_id WHERE a.id=$1", *accountID).Scan(&a.Label, &a.Email, &a.ProductName, &a.VariantName)
	if err != nil {
		return nil
	}
	return &a
}
func idParam(r *http.Request, name string) (int64, error) {
	id, e := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	if e != nil || id <= 0 {
		return 0, errDomain(404, "otp not found")
	}
	return id, nil
}
func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	id, e := idParam(r, "id")
	if e != nil {
		writeErr(w, e)
		return
	}
	x, e := h.load(r.Context(), tenant(r), id)
	if e == nil {
		e = decorate(&x, time.Now())
	}
	if e != nil {
		writeErr(w, e)
		return
	}
	x.Account = h.accountInfo(r.Context(), tenant(r), x.AccountID)
	response.JSON(w, 200, x)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if _, ok := q["limit"]; ok {
		response.Error(w, 400, "otp pagination limit is fixed")
		return
	}
	page := 1
	if n, e := strconv.Atoi(q.Get("page")); e == nil && n > 0 {
		page = n
	}
	t := database.TenantTable(tenant(r), "otp")
	conds := []string{"1=1"}
	args := []any{}
	add := func(s string, v any) { args = append(args, v); conds = append(conds, fmt.Sprintf(s, len(args))) }
	if s := q.Get("search"); s != "" {
		add("(label ILIKE $%d OR issuer ILIKE $%d)", "%"+s+"%")
		args = append(args, args[len(args)-1])
		conds[len(conds)-1] = fmt.Sprintf("(label ILIKE $%d OR issuer ILIKE $%d)", len(args)-1, len(args))
	}
	if s := q.Get("account_id"); s != "" {
		if n, e := strconv.ParseInt(s, 10, 64); e == nil {
			add("account_id=$%d", n)
		}
	}
	if s := q.Get("otp_type"); s != "" {
		add("otp_type=$%d", s)
	}
	order := map[string]string{"label": "label", "issuer": "issuer", "otp_type": "otp_type", "created_at": "created_at", "updated_at": "updated_at"}[q.Get("order_by")]
	if order == "" {
		order = "updated_at"
	}
	dir := "DESC"
	if strings.EqualFold(q.Get("order_direction"), "asc") {
		dir = "ASC"
	}
	where := strings.Join(conds, " AND ")
	var total int64
	if e := h.db.QueryRow(r.Context(), "SELECT count(*) FROM "+t+" WHERE "+where, args...).Scan(&total); e != nil {
		writeErr(w, e)
		return
	}
	args = append(args, pageLimit, (page-1)*pageLimit)
	rows, e := h.db.Query(r.Context(), "SELECT "+selectCols()+" FROM "+t+" WHERE "+where+" ORDER BY "+order+" "+dir+" LIMIT $"+strconv.Itoa(len(args)-1)+" OFFSET $"+strconv.Itoa(len(args)), args...)
	if e != nil {
		writeErr(w, e)
		return
	}
	defer rows.Close()
	now := time.Now().UTC()
	out := []Record{}
	for rows.Next() {
		x, e := scanRecord(rows, h, tenant(r))
		if e != nil {
			writeErr(w, e)
			return
		}
		if e = decorate(&x, now); e != nil {
			writeErr(w, e)
			return
		}
		x.Account = h.accountInfo(r.Context(), tenant(r), x.AccountID)
		out = append(out, x)
	}
	p := Page{Data: out, ServerTime: now}
	p.Meta.Total = total
	p.Meta.Page = page
	p.Meta.Limit = pageLimit
	p.Meta.TotalPages = max(1, int((total+9)/10))
	response.JSON(w, 200, p)
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	id, e := idParam(r, "id")
	if e != nil {
		writeErr(w, e)
		return
	}
	tag, e := h.db.Exec(r.Context(), "DELETE FROM "+database.TenantTable(tenant(r), "otp")+" WHERE id=$1", id)
	if e != nil {
		writeErr(w, e)
		return
	}
	if tag.RowsAffected() == 0 {
		writeErr(w, errDomain(404, "otp not found"))
		return
	}
	audit(r, "delete", "otp_id", id)
	w.WriteHeader(204)
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	id, e := idParam(r, "id")
	if e != nil {
		writeErr(w, e)
		return
	}
	var p UpdateRequest
	if !decode(w, r, &p) {
		return
	}
	tx, e := h.db.Begin(r.Context())
	if e != nil {
		writeErr(w, e)
		return
	}
	defer tx.Rollback(r.Context())
	x, e := scanRecord(tx.QueryRow(r.Context(), "SELECT "+selectCols()+" FROM "+database.TenantTable(tenant(r), "otp")+" WHERE id=$1 FOR UPDATE", id), h, tenant(r))
	if errors.Is(e, pgx.ErrNoRows) {
		e = errDomain(404, "otp not found")
	}
	if e != nil {
		writeErr(w, e)
		return
	}
	if p.Issuer.Set {
		x.Issuer = p.Issuer.Value
	}
	if p.Label.Set {
		x.Label = p.Label.Value
	}
	if p.Algorithm.Set {
		x.Algorithm = strings.ToLower(p.Algorithm.Value)
	}
	if p.Digits.Set {
		x.Digits = p.Digits.Value
	}
	if p.Period.Set {
		x.Period = &p.Period.Value
		x.Counter = nil
	}
	if p.Counter.Set {
		x.Counter = &p.Counter.Value
		x.Period = nil
	}
	if p.Secret.Set {
		x.Secret, e = NormalizeSecret(p.Secret.Value)
	}
	if e == nil {
		e = Validate(x.Credential)
	}
	if e == nil {
		_, e = Generate(x.Credential, time.Now())
	}
	if e != nil {
		writeErr(w, errDomain(400, e.Error()))
		return
	}
	var aid = *(&x.AccountID)
	if p.AccountID.Set {
		if p.AccountID.Null {
			aid = nil
		} else {
			aid = &p.AccountID.Value
			var ok bool
			e = tx.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM "+database.TenantTable(tenant(r), "account")+" WHERE id=$1)", *aid).Scan(&ok)
			if e == nil && !ok {
				e = errDomain(404, "account not found")
			}
		}
	}
	enc, e2 := h.crypto.Encrypt(tenant(r), x.Secret)
	if e == nil {
		e = e2
	}
	fp := h.crypto.Fingerprint(tenant(r), identity(x.Credential))
	if e == nil {
		_, e = tx.Exec(r.Context(), "UPDATE "+database.TenantTable(tenant(r), "otp")+" SET account_id=$1,issuer=$2,label=$3,algorithm=$4,digits=$5,period=$6,counter=$7,secret_encrypted=$8,secret_fingerprint=$9 WHERE id=$10", aid, nullString(x.Issuer), x.Label, x.Algorithm, x.Digits, x.Period, x.Counter, enc, fp, id)
		e = mapPG(e)
	}
	if e == nil {
		e = tx.Commit(r.Context())
	}
	if e != nil {
		writeErr(w, e)
		return
	}
	x.AccountID = aid
	x.Account = h.accountInfo(r.Context(), tenant(r), aid)
	x.Secret = ""
	audit(r, "update", "otp_id", id, "account_id", aid)
	response.JSON(w, 200, x)
}

func (h *Handler) code(w http.ResponseWriter, r *http.Request) {
	id, e := idParam(r, "id")
	if e != nil {
		writeErr(w, e)
		return
	}
	h.consumeCode(w, r, id)
}
func (h *Handler) codeByAccount(w http.ResponseWriter, r *http.Request) {
	aid, e := idParam(r, "accountId")
	if e != nil {
		writeErr(w, errDomain(404, "otp for account not found"))
		return
	}
	var id int64
	e = h.db.QueryRow(r.Context(), "SELECT id FROM "+database.TenantTable(tenant(r), "otp")+" WHERE account_id=$1", aid).Scan(&id)
	if errors.Is(e, pgx.ErrNoRows) {
		e = errDomain(404, "otp for account not found")
	}
	if e != nil {
		writeErr(w, e)
		return
	}
	h.consumeCode(w, r, id)
}
func (h *Handler) consumeCode(w http.ResponseWriter, r *http.Request, id int64) {
	x, e := h.load(r.Context(), tenant(r), id)
	if e != nil {
		writeErr(w, e)
		return
	}
	limit := 120
	if x.Type == "hotp" {
		limit = 30
	}
	allowed, retry := h.limiter.Allow(r.Context(), ratelimit.Policy{Limit: limit, Window: time.Minute, FailOpen: true, Prefix: "otp-code"}, tenant(r)+":"+strconv.FormatInt(id, 10))
	w.Header().Set("X-RateLimit-Limit", strconv.Itoa(limit))
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retry.Seconds()))))
		response.Error(w, 429, "otp rate limit exceeded")
		return
	}
	now := time.Now()
	if x.Type == "hotp" {
		tx, err := h.db.Begin(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		defer tx.Rollback(r.Context())
		x, err = scanRecord(tx.QueryRow(r.Context(), "SELECT "+selectCols()+" FROM "+database.TenantTable(tenant(r), "otp")+" WHERE id=$1 FOR UPDATE", id), h, tenant(r))
		if errors.Is(err, pgx.ErrNoRows) {
			err = errDomain(404, "otp not found")
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		code, err := Generate(x.Credential, now)
		if err != nil {
			writeErr(w, err)
			return
		}
		consumed := *x.Counter
		if consumed == math.MaxUint64 {
			writeErr(w, errDomain(400, "hotp counter exhausted"))
			return
		}
		next := consumed + 1
		if _, err = tx.Exec(r.Context(), "UPDATE "+database.TenantTable(tenant(r), "otp")+" SET counter=$1 WHERE id=$2", next, id); err == nil {
			err = tx.Commit(r.Context())
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		audit(r, "code", "otp_id", id, "account_id", x.AccountID, "consumed_counter", consumed, "next_counter", next)
		response.JSON(w, 200, map[string]any{"code": code, "server_time": now.UTC(), "consumed_counter": consumed, "next_counter": next})
		return
	}
	code, e := Generate(x.Credential, now)
	if e != nil {
		writeErr(w, e)
		return
	}
	audit(r, "code", "otp_id", id, "account_id", x.AccountID)
	response.JSON(w, 200, map[string]any{"code": code, "server_time": now.UTC()})
}

func (h *Handler) candidates(ctx context.Context, tID string, payloads []string) ([]Candidate, error) {
	ds, e := decodeImports(payloads)
	if e != nil {
		return nil, errDomain(400, e.Error())
	}
	seen := map[string]int{}
	out := make([]Candidate, 0, len(ds))
	for _, d := range ds {
		k := d.Source + "\x00" + identity(d.Credential) + "\x00" + d.Credential.Issuer + "\x00" + d.Credential.Label
		idx := seen[k]
		seen[k]++
		id := h.crypto.CandidateID(tID, k+"\x00"+strconv.Itoa(idx))
		c := Candidate{CandidateID: id, Credential: d.Credential, Status: "valid", source: d.Source, occurrence: idx}
		c.Secret = ""
		if d.Err != nil {
			s := d.Err.Error()
			c.Status = "invalid"
			c.Error = &s
		} else {
			var exists bool
			e = h.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM "+database.TenantTable(tID, "otp")+" WHERE secret_fingerprint=$1)", h.crypto.Fingerprint(tID, identity(d.Credential))).Scan(&exists)
			if e != nil {
				return nil, e
			}
			c.Duplicate = exists
		}
		out = append(out, c)
	}
	return out, nil
}
func (h *Handler) importPreview(w http.ResponseWriter, r *http.Request) {
	var p ImportRequest
	if !decode(w, r, &p) {
		return
	}
	cs, e := h.candidates(r.Context(), tenant(r), p.Payloads)
	if e != nil {
		writeErr(w, e)
		return
	}
	response.JSON(w, 200, map[string]any{"candidates": cs})
}
func (h *Handler) importPersist(w http.ResponseWriter, r *http.Request) {
	var p ImportRequest
	if !decode(w, r, &p) {
		return
	}
	ds, e := decodeImports(p.Payloads)
	if e != nil {
		writeErr(w, errDomain(400, e.Error()))
		return
	}
	cs, e := h.candidates(r.Context(), tenant(r), p.Payloads)
	if e != nil {
		writeErr(w, e)
		return
	}
	selected := map[string]bool{}
	for _, id := range p.CandidateIDs {
		selected[id] = true
	}
	tx, e := h.db.Begin(r.Context())
	if e != nil {
		writeErr(w, e)
		return
	}
	defer tx.Rollback(r.Context())
	imported, skipped := 0, 0
	for i, c := range cs {
		if c.Status != "valid" || c.Duplicate || (len(selected) > 0 && !selected[c.CandidateID]) {
			skipped++
			continue
		}
		fingerprint := h.crypto.Fingerprint(tenant(r), identity(ds[i].Credential))
		var duplicate bool
		if _, e = tx.Exec(r.Context(), "SELECT pg_advisory_xact_lock(hashtextextended(encode($1, 'hex'), 0))", fingerprint); e != nil {
			writeErr(w, e)
			return
		}
		if e = tx.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM "+database.TenantTable(tenant(r), "otp")+" WHERE secret_fingerprint=$1)", fingerprint).Scan(&duplicate); e != nil {
			writeErr(w, e)
			return
		}
		if duplicate {
			skipped++
			continue
		}
		source := ds[i].Source
		if _, e = h.insert(r.Context(), tx, tenant(r), ds[i].Credential, nil, &source); e != nil {
			writeErr(w, e)
			return
		}
		imported++
	}
	if e = tx.Commit(r.Context()); e != nil {
		writeErr(w, e)
		return
	}
	audit(r, "import", "item_count", imported)
	response.JSON(w, 201, map[string]int{"imported": imported, "skipped": skipped})
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}
func (h *Handler) exportOne(w http.ResponseWriter, r *http.Request) {
	id, e := idParam(r, "id")
	if e != nil {
		writeErr(w, e)
		return
	}
	x, e := h.load(r.Context(), tenant(r), id)
	if e != nil {
		writeErr(w, e)
		return
	}
	noStore(w)
	audit(r, "export", "otp_id", id, "item_count", 1)
	response.JSON(w, 200, map[string]string{"uri": ExportURI(x.Credential)})
}
func (h *Handler) exportBatch(w http.ResponseWriter, r *http.Request) {
	var p ExportRequest
	if !decode(w, r, &p) {
		return
	}
	if len(p.OTPIDs) < 1 || len(p.OTPIDs) > 10 {
		response.Error(w, 400, "otp export requires 1-10 ids")
		return
	}
	seen := map[int64]bool{}
	for _, id := range p.OTPIDs {
		if id <= 0 || seen[id] {
			response.Error(w, 400, "otp export ids must be unique")
			return
		}
		seen[id] = true
	}
	tx, e := h.db.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		writeErr(w, e)
		return
	}
	defer tx.Rollback(r.Context())
	cs := make([]Credential, 0, len(p.OTPIDs))
	for _, id := range p.OTPIDs {
		x, e := scanRecord(tx.QueryRow(r.Context(), "SELECT "+selectCols()+" FROM "+database.TenantTable(tenant(r), "otp")+" WHERE id=$1", id), h, tenant(r))
		if errors.Is(e, pgx.ErrNoRows) {
			e = errDomain(404, "otp not found")
		}
		if e != nil {
			writeErr(w, e)
			return
		}
		cs = append(cs, x.Credential)
	}
	if e = tx.Commit(r.Context()); e != nil {
		writeErr(w, e)
		return
	}
	noStore(w)
	if p.Format == "google_auth_migration" {
		chunks, e := googleExport(cs)
		if e != nil {
			response.Error(w, 400, e.Error())
			return
		}
		audit(r, "export", "item_count", len(cs), "selected_ids", p.OTPIDs)
		response.JSON(w, 200, map[string]any{"format": p.Format, "payloads": chunks})
		return
	}
	if p.Format != "otpauth_text" {
		response.Error(w, 400, "unsupported otp export format")
		return
	}
	uris := make([]string, len(cs))
	for i, c := range cs {
		uris[i] = ExportURI(c)
	}
	audit(r, "export", "item_count", len(cs), "selected_ids", p.OTPIDs)
	response.JSON(w, 200, map[string]any{"format": p.Format, "uris": uris, "text": strings.Join(uris, "\n")})
}

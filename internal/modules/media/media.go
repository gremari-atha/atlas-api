// Package media owns the tenant image collection and its public optimized files.
package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/middleware"
	"atlas-api/internal/response"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const maxUpload = 5 * 1024 * 1024
const maxPixels = 20 * 1000 * 1000

type Handler struct {
	db       *pgxpool.Pool
	root     string
	decoders chan struct{}
}

func NewHandler(db *pgxpool.Pool, root string) (*Handler, error) {
	if root == "" {
		return nil, errors.New("Media storage directory is required")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{"files", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			return nil, err
		}
	}
	return &Handler{db: db, root: root, decoders: make(chan struct{}, 2)}, nil
}

func (h *Handler) RegisterRoutes(r chi.Router, auth *middleware.AuthMiddleware) {
	r.Route("/media", func(r chi.Router) {
		r.Use(auth.TenantAuth)
		r.Post("/", h.upload)
		r.Get("/", h.list)
		r.Delete("/{id}", h.remove)
	})
	r.Get("/_portal-media/{key}", h.serve)
}

type Asset struct {
	ID     uuid.UUID `json:"id"`
	State  string    `json:"state"`
	Name   string    `json:"original_name"`
	MIME   string    `json:"mime_type"`
	Bytes  int64     `json:"bytes"`
	Width  int       `json:"width"`
	Height int       `json:"height"`
	URL    string    `json:"url"`
}

func mediaError(w http.ResponseWriter, status int, code string) {
	response.JSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": code}})
}
func tenant(r *http.Request) string {
	user, _ := middleware.GetUserContext(r.Context())
	return user.TenantID
}

func readUpload(w http.ResponseWriter, r *http.Request) ([]byte, string, error) {
	content, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || content != "multipart/form-data" || params["boundary"] == "" {
		return nil, "", errors.New("invalid_upload")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+64*1024)
	reader := multipart.NewReader(r.Body, params["boundary"])
	part, err := reader.NextPart()
	if err != nil {
		return nil, "", errors.New("invalid_upload")
	}
	defer part.Close()
	_, disposition, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	if err != nil || strings.ContainsAny(disposition["filename"], "/\\\x00") {
		return nil, "", errors.New("invalid_filename")
	}
	name := part.FileName()
	if part.FormName() != "file" || name == "" || len(name) > 255 || strings.ContainsAny(name, "/\\\x00") {
		return nil, "", errors.New("invalid_filename")
	}
	data, err := io.ReadAll(io.LimitReader(part, maxUpload+1))
	if err != nil || len(data) > maxUpload {
		return nil, "", errors.New("upload_too_large")
	}
	if _, err := reader.NextPart(); err != io.EOF {
		return nil, "", errors.New("single_image_required")
	}
	return data, name, nil
}

func optimize(data []byte) ([]byte, string, int, int, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png" && format != "webp") {
		return nil, "", 0, 0, errors.New("invalid_image")
	}
	if config.Width < 1 || config.Height < 1 || int64(config.Width)*int64(config.Height) > maxPixels {
		return nil, "", 0, 0, errors.New("image_too_large")
	}
	img, decoded, err := image.Decode(bytes.NewReader(data))
	if err != nil || decoded != format || img.Bounds().Dx() != config.Width || img.Bounds().Dy() != config.Height {
		return nil, "", 0, 0, errors.New("invalid_image")
	}
	if orientation := imageOrientation(data, format); orientation != 1 {
		img = orientedImage{Image: img, orientation: orientation}
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w > 1600 || h > 1600 {
		// Bound kernel-contribution tables for valid extreme-aspect inputs.
		// ApproxBiLinear's memory is independent of source dimensions. The
		// final CatmullRom pass still handles at most4:1 reduction afterward.
		if w > 6400 || h > 6400 {
			preW, preH := 6400, max(1, h*6400/w)
			if h > w {
				preH, preW = 6400, max(1, w*6400/h)
			}
			pre := image.NewNRGBA(image.Rect(0, 0, preW, preH))
			draw.ApproxBiLinear.Scale(pre, pre.Bounds(), img, img.Bounds(), draw.Src, nil)
			img = pre
		}
		if w >= h {
			h = max(1, h*1600/w)
			w = 1600
		} else {
			w = max(1, w*1600/h)
			h = 1600
		}
		// x/image's separable scaler allocates dstWidth*srcHeight float64
		// scratch pixels. Transpose portrait inputs as a view to prevent a valid
		// very tall/narrow20MP image from allocating640MB of scaling scratch.
		portrait := img.Bounds().Dy() > img.Bounds().Dx()
		scaleW, scaleH := w, h
		if portrait {
			img = orientedImage{Image: img, orientation: 5}
			scaleW, scaleH = h, w
		}
		resized := image.NewNRGBA(image.Rect(0, 0, scaleW, scaleH))
		draw.CatmullRom.Scale(resized, resized.Bounds(), img, img.Bounds(), draw.Src, nil)
		img = resized
		if portrait {
			img = orientedImage{Image: img, orientation: 5}
		}
	}
	var output bytes.Buffer
	// PNG input preserves guide text and alpha losslessly; WebP with alpha is
	// encoded PNG. Opaque photos use JPEG85. Metadata never crosses re-encode.
	opaque := false
	if value, ok := img.(interface{ Opaque() bool }); ok {
		opaque = value.Opaque()
	}
	ext := "jpg"
	if format == "png" || !opaque {
		ext = "png"
		err = png.Encode(&output, img)
	} else {
		err = jpeg.Encode(&output, img, &jpeg.Options{Quality: 85})
	}
	return output.Bytes(), ext, w, h, err
}

func (h *Handler) upload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	select {
	case h.decoders <- struct{}{}:
		defer func() { <-h.decoders }()
	case <-r.Context().Done():
		mediaError(w, 503, "upload_unavailable")
		return
	}
	data, name, err := readUpload(w, r)
	if err != nil {
		status := 422
		if err.Error() == "upload_too_large" {
			status = 413
		}
		mediaError(w, status, err.Error())
		return
	}
	id := uuid.New()
	tenantID := tenant(r)
	tx, err := h.db.Begin(r.Context())
	if err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	defer tx.Rollback(r.Context())
	var owner string
	if err := tx.QueryRow(r.Context(), `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenantID).Scan(&owner); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	var count int
	if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM `+database.TenantTable(tenantID, "media_asset")).Scan(&count); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if count >= 100 {
		mediaError(w, 409, "media_quota_exceeded")
		return
	}
	if _, err := tx.Exec(r.Context(), `INSERT INTO `+database.TenantTable(tenantID, "media_asset")+` (id,state,storage_key,original_name,upload_deadline) VALUES($1,'uploading',$2,$3,NOW()+INTERVAL '15 minutes')`, id, id.String(), name); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if _, err := tx.Exec(r.Context(), `INSERT INTO master.media_locator(id,tenant_id,storage_key) VALUES($1,$2,$3)`, id, tenantID, id.String()); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if tx.Commit(r.Context()) != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	success := false
	ambiguous := false
	defer func() {
		if !success && !ambiguous {
			h.abandonUpload(tenantID, id)
		}
	}()
	optimized, ext, width, height, err := optimize(data)
	if err != nil {
		mediaError(w, 422, err.Error())
		return
	}
	key := id.String() + "." + ext
	asset := Asset{ID: id, State: "ready", Name: name, MIME: "image/jpeg", Bytes: int64(len(optimized)), Width: width, Height: height, URL: "/_portal-media/" + key}
	if ext == "png" {
		asset.MIME = "image/png"
	}
	if _, err := h.db.Exec(r.Context(), `UPDATE `+database.TenantTable(tenantID, "media_asset")+` SET storage_key=$2 WHERE id=$1 AND state='uploading'`, id, key); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	file, err := os.OpenFile(filepath.Join(h.root, "tmp", id.String()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	temp := file.Name()
	defer os.Remove(temp)
	_, writeErr := file.Write(optimized)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	final := filepath.Join(h.root, "files", key)
	finalTx, err := h.db.Begin(r.Context())
	if err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	defer finalTx.Rollback(r.Context())
	if err := finalTx.QueryRow(r.Context(), `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenantID).Scan(&owner); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	var live bool
	if finalTx.QueryRow(r.Context(), `SELECT state='uploading' AND upload_deadline>NOW() FROM `+database.TenantTable(tenantID, "media_asset")+` WHERE id=$1 FOR UPDATE`, id).Scan(&live) != nil || !live {
		mediaError(w, 503, "upload_expired")
		return
	}
	if err := os.Rename(temp, final); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	directory, err := os.Open(filepath.Join(h.root, "files"))
	if err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	syncErr := directory.Sync()
	closeErr = directory.Close()
	if syncErr != nil || closeErr != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if _, err := finalTx.Exec(r.Context(), `UPDATE `+database.TenantTable(tenantID, "media_asset")+` SET state='ready',mime_type=$2,bytes=$3,width=$4,height=$5,updated_at=NOW() WHERE id=$1`, id, asset.MIME, asset.Bytes, width, height); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if _, err := finalTx.Exec(r.Context(), `UPDATE master.media_locator SET storage_key=$2 WHERE id=$1`, id, key); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if finalTx.Commit(r.Context()) != nil {
		ambiguous = true
		mediaError(w, 503, "storage_unavailable")
		return
	}
	success = true
	response.JSON(w, 201, map[string]any{"data": asset})
}

func (h *Handler) abandonUpload(tenant string, id uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := h.db.Exec(ctx, `UPDATE `+database.TenantTable(tenant, "media_asset")+` SET state='deleting' WHERE id=$1 AND state='uploading'`, id)
	if err != nil || result.RowsAffected() != 1 {
		return
	}
	for _, path := range []string{filepath.Join(h.root, "tmp", id.String()), filepath.Join(h.root, "files", id.String()+".jpg"), filepath.Join(h.root, "files", id.String()+".png")} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return
		}
	}
	h.finishDelete(ctx, tenant, id)
}

func (h *Handler) finishDelete(ctx context.Context, tenant string, id uuid.UUID) error {
	// Persist unlink before releasing quota. A power loss must not resurrect a
	// deleted file after its metadata/locator have already disappeared.
	for _, folder := range []string{"files", "tmp"} {
		if err := syncDirectory(filepath.Join(h.root, folder)); err != nil {
			return err
		}
	}
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `DELETE FROM `+database.TenantTable(tenant, "media_asset")+` WHERE id=$1 AND state='deleting'`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM master.media_locator WHERE id=$1 AND tenant_id=$2`, id, tenant); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := directory.Sync()
	closeErr := directory.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func (h *Handler) remove(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		mediaError(w, 404, "media_not_found")
		return
	}
	tenantID := tenant(r)
	tx, err := h.db.Begin(r.Context())
	if err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	defer tx.Rollback(r.Context())
	var owner string
	if tx.QueryRow(r.Context(), `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenantID).Scan(&owner) != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	var key, state string
	err = tx.QueryRow(r.Context(), `SELECT storage_key,state FROM `+database.TenantTable(tenantID, "media_asset")+` WHERE id=$1 FOR UPDATE`, id).Scan(&key, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		mediaError(w, 404, "media_not_found")
		return
	}
	if err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if state == "uploading" {
		mediaError(w, 409, "media_processing")
		return
	}
	// A DELETE savepoint asks the database to validate every real FK, including
	// logo/listing/guide references, without inventing a parallel reference list.
	if _, err = tx.Exec(r.Context(), `SAVEPOINT media_references`); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	_, deleteErr := tx.Exec(r.Context(), `DELETE FROM `+database.TenantTable(tenantID, "media_asset")+` WHERE id=$1`, id)
	if _, err = tx.Exec(r.Context(), `ROLLBACK TO SAVEPOINT media_references`); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if deleteErr != nil {
		var pgErr *pgconn.PgError
		// PostgreSQL18 reports ON DELETE RESTRICT as23001 rather than23503.
		if errors.As(deleteErr, &pgErr) && (pgErr.Code == "23503" || pgErr.Code == "23001") {
			mediaError(w, 409, "media_in_use")
		} else {
			mediaError(w, 503, "storage_unavailable")
		}
		return
	}
	if _, err = tx.Exec(r.Context(), `UPDATE `+database.TenantTable(tenantID, "media_asset")+` SET state='deleting',updated_at=NOW() WHERE id=$1`, id); err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if tx.Commit(r.Context()) != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if !validKey(id, key) {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if err := os.Remove(filepath.Join(h.root, "files", key)); err != nil && !errors.Is(err, os.ErrNotExist) {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	if h.finishDelete(r.Context(), tenantID, id) != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	w.WriteHeader(204)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	page, limit, offset := response.ParsePagination(r)
	limit = min(limit, 100)
	if page > 1000000 {
		mediaError(w, 422, "invalid_pagination")
		return
	}
	offset = (page - 1) * limit
	var total int64
	var used int64
	if h.db.QueryRow(r.Context(), `SELECT count(*) FILTER(WHERE state='ready'),count(*) FROM `+database.TenantTable(tenant(r), "media_asset")).Scan(&total, &used) != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	rows, err := h.db.Query(r.Context(), `SELECT id,state,original_name,mime_type,bytes,width,height,storage_key FROM `+database.TenantTable(tenant(r), "media_asset")+` WHERE state='ready' ORDER BY created_at DESC,id LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	defer rows.Close()
	assets := []Asset{}
	for rows.Next() {
		var asset Asset
		var key string
		if rows.Scan(&asset.ID, &asset.State, &asset.Name, &asset.MIME, &asset.Bytes, &asset.Width, &asset.Height, &key) != nil {
			mediaError(w, 503, "storage_unavailable")
			return
		}
		asset.URL = "/_portal-media/" + key
		assets = append(assets, asset)
	}
	if rows.Err() != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	response.JSON(w, 200, map[string]any{"data": assets, "meta": response.PaginationMeta{Total: total, Page: page, Limit: limit, TotalPages: max(1, int((total+int64(limit)-1)/int64(limit)))}, "quota": map[string]any{"used": used, "limit": 100}})
}

func validKey(id uuid.UUID, key string) bool {
	return key == id.String()+".jpg" || key == id.String()+".png"
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	ext := filepath.Ext(key)
	id, err := uuid.Parse(strings.TrimSuffix(key, ext))
	if err != nil || id.String()+ext != key || (ext != ".jpg" && ext != ".png") {
		http.NotFound(w, r)
		return
	}
	var tenantID string
	err = h.db.QueryRow(r.Context(), `SELECT tenant_id FROM master.media_locator WHERE id=$1 AND storage_key=$2`, id, key).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	var ready bool
	err = h.db.QueryRow(r.Context(), `SELECT state='ready' FROM `+database.TenantTable(tenantID, "media_asset")+` WHERE id=$1 AND storage_key=$2`, id, key).Scan(&ready)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !ready) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		mediaError(w, 503, "storage_unavailable")
		return
	}
	file, err := os.Open(filepath.Join(h.root, "files", key))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	mime := "image/jpeg"
	if ext == ".png" {
		mime = "image/png"
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "public,max-age=86400,immutable")
	http.ServeContent(w, r, key, stat.ModTime(), file)
}

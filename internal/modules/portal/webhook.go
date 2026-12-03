package portal

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"atlas-api/internal/database"
	"atlas-api/internal/modules/checkout"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var timestampPattern = regexp.MustCompile(`^[0-9]{1,12}$`)
var signaturePattern = regexp.MustCompile(`^v1=[0-9a-f]{64}$`)

func (h *Handler) notipayWebhook(w http.ResponseWriter, r *http.Request) {
	portalID, err := uuid.Parse(chi.URLParam(r, "portalID"))
	if err != nil {
		fail(w, r, 404, "portal_not_found")
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		fail(w, r, 400, "invalid_event")
		return
	}
	timestamp, signature, eventID := r.Header.Get("X-Atlas-Timestamp"), r.Header.Get("X-Atlas-Signature"), r.Header.Get("X-Atlas-Event-Id")
	if len(r.Header.Values("X-Atlas-Timestamp")) != 1 || len(r.Header.Values("X-Atlas-Signature")) != 1 || len(r.Header.Values("X-Atlas-Event-Id")) != 1 || !timestampPattern.MatchString(timestamp) || !signaturePattern.MatchString(signature) {
		fail(w, r, 401, "invalid_signature")
		return
	}
	sent, err := strconv.ParseInt(timestamp, 10, 64)
	now := time.Now().Unix()
	if err != nil || sent < now-300 || sent > now+300 {
		fail(w, r, 401, "invalid_signature")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, r, 400, "invalid_event")
		return
	}
	var tenant string
	err = h.db.QueryRow(r.Context(), `SELECT tenant_id FROM master.portal_registry WHERE id=$1`, portalID).Scan(&tenant)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, 404, "portal_not_found")
		return
	}
	if err != nil {
		fail(w, r, 503, "webhook_unavailable")
		return
	}
	rows, err := h.db.Query(r.Context(), `SELECT p.webhook_secret_encrypted,p.key_version,p.integration_identity FROM `+database.TenantTable(tenant, "portal_payment_config")+` p JOIN `+database.TenantTable(tenant, "portal_config")+` c ON c.portal_id=$1
		WHERE p.id=c.current_payment_config_id OR EXISTS(SELECT 1 FROM `+database.TenantTable(tenant, "portal_checkout")+` x WHERE x.notipay_scope_id=p.integration_identity AND x.purge_after>NOW())
		ORDER BY (p.id=c.current_payment_config_id) DESC,p.created_at DESC,p.id DESC LIMIT 33`, portalID)
	if err != nil {
		fail(w, r, 503, "webhook_unavailable")
		return
	}
	var scopes []uuid.UUID
	count := 0
	unavailable := false
	received, _ := hex.DecodeString(signature[3:])
	for rows.Next() {
		count++
		if count > 32 {
			continue
		}
		var encrypted string
		var version int
		var scope uuid.UUID
		if err := rows.Scan(&encrypted, &version, &scope); err != nil {
			unavailable = true
			continue
		}
		secret, err := h.decrypt(portalID.String(), "notipay-webhook", encrypted, version)
		if err != nil {
			unavailable = true
			continue
		}
		if secret == "" {
			continue
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(timestamp + "."))
		mac.Write(raw)
		if hmac.Equal(received, mac.Sum(nil)) {
			scopes = append(scopes, scope)
		}
	}
	if rows.Err() != nil {
		unavailable = true
	}
	rows.Close()
	if len(scopes) == 0 {
		if unavailable || count > 32 {
			fail(w, r, 503, "webhook_unavailable")
		} else {
			fail(w, r, 401, "invalid_signature")
		}
		return
	}
	var event checkout.Event
	if !utf8.Valid(raw) {
		fail(w, r, 400, "invalid_event")
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if decoder.Decode(&event) != nil || decoder.Decode(new(any)) != io.EOF || !event.Valid() || event.ID != eventID {
		fail(w, r, 400, "invalid_event")
		return
	}
	if err := h.checkouts.AcceptEvent(r.Context(), tenant, portalID, scopes, event); err != nil {
		if errors.Is(err, checkout.ErrEventScopeMismatch) && !unavailable && count <= 32 {
			w.WriteHeader(204)
			return
		}
		fail(w, r, 503, "webhook_unavailable")
		return
	}
	w.WriteHeader(204)
}

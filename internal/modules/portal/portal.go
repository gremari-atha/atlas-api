// Package portal owns public storefront authority, independent of tenant auth.
package portal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"atlas-api/internal/database"
	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/catalog"
	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/modules/portalaccess"
	"atlas-api/internal/response"
	"atlas-api/internal/security"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

type Options struct {
	OTPCrypto            *security.OTPCrypto
	AtlasCreate          checkout.AtlasCreate
	CheckoutBrowserLimit int
	CheckoutIPLimit      int
	TrustedProxyCIDRs    []string
	CheckoutRedis        *redis.Client
	NotipayOrigin        string
	NotipayTransport     http.RoundTripper
	PublicOrigin         string
	CurrentKeyVersion    int
	Keys                 map[int][]byte
	BrowserMaxAge        time.Duration
}

type Handler struct {
	cleanupMu      sync.Mutex
	cleanupAfter   string
	cleanupNext    time.Time
	access         *portalaccess.Store
	dueMu          sync.Mutex
	dueAfter       string
	fulfillment    *checkout.Fulfiller
	trustedProxies []netip.Prefix
	checkouts      *checkout.Store
	payments       *checkout.Processor
	db             *pgxpool.Pool
	origin         string
	currentVersion int
	keys           map[int][]byte
	browserMaxAge  time.Duration
}

func NewHandler(db *pgxpool.Pool, options Options) (*Handler, error) {
	u, err := url.Parse(options.PublicOrigin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("PORTAL_PUBLIC_ORIGIN must be an exact HTTPS origin")
	}
	if options.CurrentKeyVersion < 1 || len(options.Keys[options.CurrentKeyVersion]) != 32 {
		return nil, errors.New("portal current encryption key must contain 32 bytes")
	}
	keys := make(map[int][]byte, len(options.Keys))
	for version, key := range options.Keys {
		if version < 1 || len(key) != 32 {
			return nil, errors.New("invalid portal key ring")
		}
		keys[version] = append([]byte(nil), key...)
	}
	if options.BrowserMaxAge == 0 {
		options.BrowserMaxAge = browserMaxAge
	}
	if options.BrowserMaxAge < time.Hour || options.BrowserMaxAge > 365*24*time.Hour {
		return nil, errors.New("portal browser lifetime must be between one hour and one year")
	}
	h := &Handler{db: db, origin: options.PublicOrigin, currentVersion: options.CurrentKeyVersion, keys: keys, browserMaxAge: options.BrowserMaxAge}
	h.fulfillment = checkout.NewFulfiller(db, options.AtlasCreate)
	h.access = portalaccess.NewStore(db, options.PublicOrigin, options.OTPCrypto)
	if options.CheckoutBrowserLimit == 0 {
		options.CheckoutBrowserLimit = 5
	}
	if options.CheckoutIPLimit == 0 {
		options.CheckoutIPLimit = 20
	}
	if options.CheckoutBrowserLimit < 1 || options.CheckoutBrowserLimit > 1000 || options.CheckoutIPLimit < 1 || options.CheckoutIPLimit > 10000 {
		return nil, errors.New("invalid checkout limits")
	}
	if len(options.TrustedProxyCIDRs) > 32 {
		return nil, errors.New("too many trusted proxies")
	}
	for _, value := range options.TrustedProxyCIDRs {
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix.Bits() == 0 {
			return nil, errors.New("invalid trusted proxy CIDR")
		}
		h.trustedProxies = append(h.trustedProxies, prefix.Masked())
	}
	h.checkouts = checkout.NewReadOnlyStore(db)
	if options.NotipayOrigin != "" {
		provider, err := checkout.NewNotipay(options.NotipayOrigin, options.NotipayTransport)
		if err != nil {
			return nil, err
		}
		h.payments = checkout.NewProcessor(db, provider, h.paymentCredential)
		h.checkouts = checkout.NewStore(db, checkout.NewLimiter(options.CheckoutRedis, options.CheckoutBrowserLimit, options.CheckoutIPLimit))
	}
	return h, nil
}

func (h *Handler) RegisterRoutes(r chi.Router, auth *middleware.AuthMiddleware) {
	catalog.NewStore(h.db).RegisterRoutes(r, auth)
	r.Route("/portal", func(r chi.Router) {
		r.Use(auth.TenantAuth)
		r.Use(noStore)
		r.Get("/", h.getConfig)
		r.Put("/", h.putConfig)
		r.Get("/webhook-info", h.webhookInfo)
	})
	r.Route("/_portal-api", func(r chi.Router) {
		r.Use(noStore)
		r.Use(publicCORS)
		r.NotFound(func(w http.ResponseWriter, r *http.Request) { fail(w, r, 404, "not_found") })
		r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) { fail(w, r, 405, "method_not_allowed") })
		r.Post("/v1/webhooks/notipay/{portalID}", h.notipayWebhook)
		r.Route("/v1/portals/{slug}", func(r chi.Router) {
			r.Use(h.publicSecurity)
			r.Use(h.portalScope)
			r.Get("/config", h.publicConfig)
			r.Post("/bootstrap", h.bootstrap)
			r.Get("/catalog", h.publicCatalog)
			r.Get("/listings/{id}", h.publicListing)
			r.With(h.Browser).Post("/quote", h.quote)
			r.With(h.Browser).Post("/checkouts", h.createCheckout)
			r.With(h.Browser).Get("/checkouts/active", h.activeCheckout)
			r.With(h.Browser).Get("/checkouts/{checkoutID}", h.readCheckout)
			r.With(h.Browser).Post("/claims", h.claim)
			r.With(h.Browser).Post("/checkouts/{checkoutID}/open", h.open)
			r.With(h.Browser).Get("/checkouts/{checkoutID}/account", h.account)
			r.With(h.Browser).Get("/checkouts/{checkoutID}/inbox", h.inbox)
			r.With(h.Browser).Get("/checkouts/{checkoutID}/inbox/{messageID}", h.message)
			r.With(h.Browser).Get("/checkouts/{checkoutID}/otp", h.otpCode)
			r.With(h.Browser).Post("/checkouts/{checkoutID}/otp/copy", h.copyOTP)
		})
	})
}

func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

func fail(w http.ResponseWriter, r *http.Request, status int, code string) {
	response.JSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": code, "request_id": chimiddleware.GetReqID(r.Context())}})
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		fail(w, r, 415, "json_required")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(value) != nil || decoder.Decode(new(any)) != io.EOF {
		fail(w, r, 400, "invalid_request")
		return false
	}
	return true
}

func tenantID(r *http.Request) string {
	user, _ := middleware.GetUserContext(r.Context())
	return user.TenantID
}

type configInput struct {
	Slug           string     `json:"slug"`
	BrandName      string     `json:"brand_name"`
	Whatsapp       string     `json:"whatsapp"`
	Theme          string     `json:"theme"`
	ColorTheme     string     `json:"color_theme"`
	SalesEnabled   bool       `json:"sales_enabled"`
	APIKey         string     `json:"api_key"`
	WebhookSecret  string     `json:"webhook_secret"`
	MerchantCode   string     `json:"merchant_code"`
	LogoMediaID    *uuid.UUID `json:"logo_media_id"`
	Revision       int64      `json:"revision"`
	NewIntegration bool       `json:"new_integration"`
}

type configView struct {
	Configured              bool       `json:"configured"`
	PortalID                *uuid.UUID `json:"portal_id,omitempty"`
	Slug                    string     `json:"slug"`
	BrandName               string     `json:"brand_name"`
	Whatsapp                string     `json:"whatsapp"`
	Theme                   string     `json:"theme"`
	ColorTheme              string     `json:"color_theme"`
	SalesEnabled            bool       `json:"sales_enabled"`
	APIKeyConfigured        bool       `json:"api_key_configured"`
	WebhookSecretConfigured bool       `json:"webhook_secret_configured"`
	MerchantCode            string     `json:"merchant_code"`
	LogoMediaID             *uuid.UUID `json:"logo_media_id"`
	Revision                int64      `json:"revision"`
	URL                     string     `json:"url,omitempty"`
	WebhookURL              string     `json:"webhook_url,omitempty"`
}

const configSelect = `SELECT pr.id,pr.slug,c.brand_name,c.whatsapp,c.theme,c.color_theme,c.sales_enabled,c.logo_media_id,c.revision,
	COALESCE(p.merchant_code,''),COALESCE(p.api_key_encrypted,''),COALESCE(p.webhook_secret_encrypted,''),COALESCE(p.key_version,0),p.integration_identity
	FROM %s c JOIN master.portal_registry pr ON pr.id=c.portal_id
	LEFT JOIN %s p ON p.id=c.current_payment_config_id WHERE c.singleton`

type paymentSecrets struct {
	apiKey, webhook string
	version         int
	identity        *uuid.UUID
}

func scanConfig(row pgx.Row) (configView, paymentSecrets, error) {
	var view configView
	var secret paymentSecrets
	err := row.Scan(&view.PortalID, &view.Slug, &view.BrandName, &view.Whatsapp, &view.Theme, &view.ColorTheme, &view.SalesEnabled, &view.LogoMediaID, &view.Revision, &view.MerchantCode, &secret.apiKey, &secret.webhook, &secret.version, &secret.identity)
	view.Configured = err == nil
	return view, secret, err
}

func configQuery(tenant string) string {
	return fmt.Sprintf(configSelect, database.TenantTable(tenant, "portal_config"), database.TenantTable(tenant, "portal_payment_config"))
}

func (h *Handler) maskedConfig(view configView, secret paymentSecrets) (configView, error) {
	if view.PortalID == nil {
		return view, nil
	}
	api, err := h.decrypt(view.PortalID.String(), "notipay-api", secret.apiKey, secret.version)
	if err != nil {
		return view, err
	}
	webhook, err := h.decrypt(view.PortalID.String(), "notipay-webhook", secret.webhook, secret.version)
	if err != nil {
		return view, err
	}
	view.APIKeyConfigured = api != ""
	view.WebhookSecretConfigured = webhook != ""
	view.URL = h.origin + "/" + view.Slug
	view.WebhookURL = h.origin + "/_portal-api/v1/webhooks/notipay/" + view.PortalID.String()
	return view, nil
}

func (h *Handler) getConfig(w http.ResponseWriter, r *http.Request) {
	view, secrets, err := scanConfig(h.db.QueryRow(r.Context(), configQuery(tenantID(r))))
	if errors.Is(err, pgx.ErrNoRows) {
		response.JSON(w, 200, map[string]any{"data": configView{Theme: "light", ColorTheme: "ocean"}})
		return
	}
	if err != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	view, err = h.maskedConfig(view, secrets)
	if err != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	response.JSON(w, 200, map[string]any{"data": view})
}

func (h *Handler) webhookInfo(w http.ResponseWriter, r *http.Request) {
	view, secrets, err := scanConfig(h.db.QueryRow(r.Context(), configQuery(tenantID(r))))
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, 404, "portal_not_configured")
		return
	}
	if err != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	view, err = h.maskedConfig(view, secrets)
	if err != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	response.JSON(w, 200, map[string]any{"data": map[string]any{"url": view.WebhookURL, "webhook_secret_configured": view.WebhookSecretConfigured, "requires_setup": true}})
}

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}[a-z0-9]$`)
var validColorThemes = map[string]bool{"ocean": true, "indigo": true, "emerald": true, "amber": true, "rose": true, "graphite": true}
var whatsappPattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
var merchantPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var reservedSlugs = map[string]bool{"api": true, "assets": true, "portal": true, "media": true, "checkout": true, "payment": true, "claim": true, "account": true, "webhooks": true, "health": true}

func (h *Handler) putConfig(w http.ResponseWriter, r *http.Request) {
	var input configInput
	if !decode(w, r, &input) {
		return
	}
	input.Slug = strings.ToLower(strings.TrimSpace(input.Slug))
	input.BrandName = strings.TrimSpace(input.BrandName)
	input.Whatsapp = strings.TrimSpace(input.Whatsapp)
	if input.Theme == "" {
		input.Theme = "light"
	}
	if len(input.BrandName) > 100 || (input.Theme != "light" && input.Theme != "dark") ||
		(input.ColorTheme != "" && !validColorThemes[input.ColorTheme]) ||
		(input.Whatsapp != "" && !whatsappPattern.MatchString(input.Whatsapp)) ||
		(input.MerchantCode != "" && !merchantPattern.MatchString(input.MerchantCode)) ||
		len(input.APIKey) > 4096 || len(input.WebhookSecret) > 4096 || input.Revision < 0 {
		fail(w, r, 422, "invalid_configuration")
		return
	}
	if input.NewIntegration && (input.APIKey == "" || input.WebhookSecret == "" || input.MerchantCode == "") {
		fail(w, r, 422, "new_integration_incomplete")
		return
	}
	tx, err := h.db.Begin(r.Context())
	if err != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	defer tx.Rollback(r.Context())
	tenant := tenantID(r)
	var lock string
	if err := tx.QueryRow(r.Context(), `SELECT id FROM master.tenant WHERE id=$1 FOR UPDATE`, tenant).Scan(&lock); err != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	view, secrets, err := scanConfig(tx.QueryRow(r.Context(), configQuery(tenant)))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	if view.Configured {
		if input.Slug != "" && input.Slug != view.Slug {
			fail(w, r, 409, "slug_immutable")
			return
		}
		if input.Revision != view.Revision {
			fail(w, r, 409, "revision_conflict")
			return
		}
	} else {
		if input.Revision != 0 {
			fail(w, r, 409, "revision_conflict")
			return
		}
		if !slugPattern.MatchString(input.Slug) || reservedSlugs[input.Slug] {
			fail(w, r, 422, "invalid_slug")
			return
		}
		id := uuid.New()
		view.PortalID = &id
		view.Slug = input.Slug
		if _, err = tx.Exec(r.Context(), `INSERT INTO master.portal_registry(id,tenant_id,slug) VALUES($1,$2,$3)`, id, tenant, input.Slug); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				fail(w, r, 409, "slug_taken")
			} else {
				fail(w, r, 503, "configuration_unavailable")
			}
			return
		}
	}
	api, err := h.decrypt(view.PortalID.String(), "notipay-api", secrets.apiKey, secrets.version)
	if err != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	webhook, err := h.decrypt(view.PortalID.String(), "notipay-webhook", secrets.webhook, secrets.version)
	if err != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	if input.APIKey != "" {
		api = input.APIKey
	}
	if input.WebhookSecret != "" {
		webhook = input.WebhookSecret
	}
	merchant := view.MerchantCode
	if input.MerchantCode != "" {
		merchant = input.MerchantCode
	}
	if input.SalesEnabled && (input.BrandName == "" || input.Whatsapp == "" || api == "" || webhook == "" || merchant == "") {
		fail(w, r, 422, "activation_incomplete")
		return
	}
	if input.LogoMediaID != nil {
		var ready bool
		if tx.QueryRow(r.Context(), `SELECT state='ready' FROM `+database.TenantTable(tenant, "media_asset")+` WHERE id=$1 FOR SHARE`, input.LogoMediaID).Scan(&ready) != nil || !ready {
			fail(w, r, 422, "invalid_media")
			return
		}
	}
	var paymentID *uuid.UUID
	// A new immutable version keeps active payments independent from edits.
	if api != "" || webhook != "" || merchant != "" {
		identity := uuid.New()
		if secrets.identity != nil && merchant == view.MerchantCode && !input.NewIntegration {
			identity = *secrets.identity
		}
		id := uuid.New()
		paymentID = &id
		apiEncrypted, err := h.encrypt(view.PortalID.String(), "notipay-api", api)
		if err != nil {
			fail(w, r, 503, "configuration_unavailable")
			return
		}
		webhookEncrypted, err := h.encrypt(view.PortalID.String(), "notipay-webhook", webhook)
		if err != nil {
			fail(w, r, 503, "configuration_unavailable")
			return
		}
		// Stamp version order after acquiring the tenant lock, not at transaction
		// start: a writer waiting for that lock may have started before its predecessor.
		_, err = tx.Exec(r.Context(), `INSERT INTO `+database.TenantTable(tenant, "portal_payment_config")+` (id,merchant_code,integration_identity,api_key_encrypted,webhook_secret_encrypted,key_version,created_at) VALUES($1,$2,$3,$4,$5,$6,clock_timestamp())`, id, merchant, identity, apiEncrypted, webhookEncrypted, h.currentVersion)
		if err != nil {
			fail(w, r, 503, "configuration_unavailable")
			return
		}
		_, err = tx.Exec(r.Context(), `UPDATE `+database.TenantTable(tenant, "portal_payment_config")+` SET retired_at=COALESCE(retired_at,NOW()) WHERE id<>$1 AND retired_at IS NULL`, id)
		if err != nil {
			fail(w, r, 503, "configuration_unavailable")
			return
		}
	}
	colorTheme := input.ColorTheme
	if colorTheme == "" {
		colorTheme = view.ColorTheme
		if colorTheme == "" {
			colorTheme = "ocean"
		}
	}
	_, err = tx.Exec(r.Context(), `INSERT INTO `+database.TenantTable(tenant, "portal_config")+` (singleton,portal_id,sales_enabled,brand_name,whatsapp,theme,color_theme,logo_media_id,current_payment_config_id,revision)
		VALUES(true,$1,$2,$3,$4,$5,$6,$7,$8,1) ON CONFLICT(singleton) DO UPDATE SET sales_enabled=EXCLUDED.sales_enabled,brand_name=EXCLUDED.brand_name,whatsapp=EXCLUDED.whatsapp,theme=EXCLUDED.theme,color_theme=EXCLUDED.color_theme,logo_media_id=EXCLUDED.logo_media_id,current_payment_config_id=EXCLUDED.current_payment_config_id,revision=portal_config.revision+1,updated_at=NOW()`, view.PortalID, input.SalesEnabled, input.BrandName, input.Whatsapp, input.Theme, colorTheme, input.LogoMediaID, paymentID)
	if err != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	if tx.Commit(r.Context()) != nil {
		fail(w, r, 503, "configuration_unavailable")
		return
	}
	h.getConfig(w, r)
}

func (h *Handler) derive(version int, identity, purpose string) ([]byte, error) {
	key, ok := h.keys[version]
	if !ok {
		return nil, errors.New("portal key version unavailable")
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("atlas:portal:v1:" + purpose + ":" + identity))
	return mac.Sum(nil), nil
}

func (h *Handler) encrypt(identity, purpose, plaintext string) (string, error) {
	key, err := h.derive(h.currentVersion, identity, purpose)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), []byte("atlas:portal:v1:"+purpose+":"+identity))
	return "v" + strconv.Itoa(h.currentVersion) + "." + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (h *Handler) decrypt(identity, purpose, envelope string, version int) (string, error) {
	if envelope == "" && version == 0 {
		return "", nil
	}
	prefix := "v" + strconv.Itoa(version) + "."
	if !strings.HasPrefix(envelope, prefix) {
		return "", errors.New("invalid portal ciphertext")
	}
	key, err := h.derive(version, identity, purpose)
	if err != nil {
		return "", err
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(envelope, prefix))
	if err != nil {
		return "", errors.New("invalid portal ciphertext")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(data) < gcm.NonceSize() {
		return "", errors.New("invalid portal ciphertext")
	}
	plain, err := gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], []byte("atlas:portal:v1:"+purpose+":"+identity))
	if err != nil {
		return "", errors.New("invalid portal ciphertext")
	}
	return string(plain), nil
}

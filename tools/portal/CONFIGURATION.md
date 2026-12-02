# Portal CP01 operator configuration (local implementation)

Portal routes are opt-in: `PORTAL_ROUTES_ENABLED=true`. Default/off leaves legacy
routes unchanged. Keep this off in production until the remaining checkpoints
and release gates are complete. No production enablement was performed.

Required when enabled:

- `PORTAL_PUBLIC_ORIGIN`: exact HTTPS origin, no path/query/credentials/fragment.
- `PORTAL_SECRETS_KEY`: base64 encoding of exactly32 random bytes; distinct from
  `OTP_ENCRYPTION_KEY`. Never put real keys in samples, logs or evidence.

Optional:

- `PORTAL_SECRETS_KEY_VERSION`: positive integer, default1.
- `PORTAL_SECRETS_PREVIOUS_KEYS`: JSON object of prior integer versions to their
  base64 keys. Do not include current version twice. Retain prior keys until all
  referenced ciphertext is reencrypted/purged; missing key fails closed.
- `PORTAL_BROWSER_MAX_AGE`: integer seconds, default30days, allowed1hour–1year.
  Cookie lifetime never extends a ten-minute account grant or retention cutoff.

Invalid origin/key prevents startup before DB/worker initialization. No plaintext
or OTP-key fallback. Secrets are AES-GCM with portal identity, domain/purpose and
key version, independently encrypting API key and webhook secret.

## HTTP implemented here

- Tenant-authenticated GET/PUT `/portal`: envelope `data`, initial revision0,
  persisted revision1+, conflict409. Slug normalized lowercase once, then immutable.
  Incomplete initial configuration is allowed only with sales off. Blank/omitted
  API key/webhook secret preserves saved value; no implicit clear. GET only
  configured flags, merchant code, config and setup URLs, never ciphertext/plaintext.
- Changes create an immutable payment config version. Same-merchant key rotation
  keeps integration identity. When changing the underlying Notipay account,
  explicitly set `new_integration:true` and provide all merchant/key/secret fields;
  old versions remain available for their existing payments. Tenant does not
  supply a provider base URL.
- GET `/portal/webhook-info`: setup URL and configured-secret flag. Webhook
  fulfillment itself is **not implemented by CP01** and remains CP07.
- GET `/_portal-api/v1/portals/{slug}/config`: only brand/WhatsApp/theme/logo/sales
  flags. Unknown404; configured disabled200.
- POST same base `/bootstrap`: JSON `{}`, exact Origin and compatible Fetch
  Metadata; anonymous Secure/HttpOnly/host-only `__Host-atlas_portal_browser`
  SameSite=Lax cookie, Path=/, persistent Max-Age, no-store. Valid cookie resumes
  same identity; response contains only HMAC-derived CSRF proof, not cookie token.
- Public unknown API path404 JSON. Hostile Origin rejected without reflected
  credentialed CORS. Legacy global CORS explicitly bypasses this prefix, even
  OPTIONS; browser mutation authorization is not a proxy assumption.

`Browser` middleware requires an unexpired stored cookie and, on mutation,
exact Origin + CSRF. Tenant auth cannot substitute. Checkout/access routes are
added in later checkpoints. SPA Web Locks/bootstrap coordination and real HTTPS
browser verification are later CP11/12 gates, not claimed here.

Public requests keep socket RemoteAddr; forwarded headers are not trusted by
legacy RealIP. CP06 limiter will resolve only explicitly trusted proxy addresses.
Public caller X-Request-ID is discarded; public failure logs use a constant path
label and omit forged tenant/role headers. Request bodies/cookies/secrets are not
logged. Log redaction regression includes a caller putting a canary into a path.

## Schema

Master009 registry/browser and tenant016 additive control/configuration tables.
Portal control tables are ordinary PostgreSQL tables, without FK to Atlas
transaction hypertables; existing hypertable retention is unchanged. Migrations
do not populate a catalog from old data. Upgrades from tenant015 preserve Shopee;
new tenant provisioning and all-tenant CLI use the existing migrator. Down/up
validation is disposable only; never down-migrate production payment data.

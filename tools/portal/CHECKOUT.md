# Portal checkout / Notipay contract (CP06)

No migration: uses CP01 checkout/config/browser/reservation tables and CP05's
shared tenant-first capacity lock. No fulfillment attempt or user creation here.

## Deployment configuration

- `PORTAL_NOTIPAY_ORIGIN`: exact operator-owned HTTPS origin, no path/query/user;
  absent = existing status/resume only, new checkout503 without a reservation.
  Never accepted from tenant/browser input. Default transport validates TLS,
  disables environment proxies/redirects, caps body128KiB, total10s, dial/TLS5s,
  headers8s. Tests inject a synthetic TLS server, not a payable QR/provider.
- `PORTAL_CHECKOUT_BROWSER_LIMIT` default5 (1..1000) and
  `PORTAL_CHECKOUT_IP_LIMIT` default20 (1..10000): rolling ten-minute windows.
  Redis TIME + atomic Lua checks both; intent UUID makes limiter replay idempotent.
  Redis failure rejects a new checkout and rolls back its hold, never old reads.
  Redis I/O/context capped1s. A limit consumed before a failed DB commit remains
  conservatively charged until its window expires, never authorizes extra payment.
- `PORTAL_TRUSTED_PROXY_CIDRS`: comma-separated exact proxy network CIDRs, empty
  means trust none; /0 forbidden. Only a matching socket peer can supply XFF.
  Traverse right-to-left to first untrusted hop; malformed/oversize chain falls
  back to peer. Ignore X-Real-IP/Forwarded. Does not change RemoteAddr/log identity.

Production startup injects existing Redis client; no new service or credentials.
Routes remain behind `PORTAL_ROUTES_ENABLED`, encrypted keyring and exact Origin.
Payment/fulfillment worker scheduling is CP07; retention jobs are CP09. No new
background loop is introduced by this checkpoint.

## Browser HTTP

Base `/_portal-api/v1/portals/{slug}`; anonymous verified cookie, no-store. Mutating
requests need exact Origin, CSRF and bounded strict JSON; tenant auth isn't public
authority. Client-supplied tenant/browser/price fields are rejected.

- POST `/checkouts`: `{listing_id:"1",customer_name:"...",promo_code?:"SAVE15",
  quote_hash:"64 hexadecimal characters"}`, `Idempotency-Key` canonical UUID.
  Normalize name whitespace, promo uppercase, hash lowercase. A saved body mismatch
  is409; duplicate body200 existing, new201. Existing lookup precedes disabled
  sales/listing, unavailable limiter/provider checks. Other active intent409 with
  authorized resume ID/support reference; no second payment.
- Recompute quote under tenant lock before writes. Changed terms409 includes new
  quote; no reserve/payment. Insert immutable sale/config/request/key/AP/support
  reference, concrete profile hold and buyer link atomically; commit before Notipay.
  AP uses16 crypto/rand bytes encoded uppercase Base32 without padding (AP+26).
- GET `/checkouts/active`: own held checkout or null. GET `/checkouts/{uuid}`:
  requires unexpired buyer/claim link; missing/foreign404. Neither GET calls Notipay.
- Projection separates payment_state/payment_phase/fulfillment_state; total is
  final principal+unique code (5900+37=5937), not service fee. QR only pending and
  before server expires_at. After checking deadline unresolved phase=unknown,
  stored financial status and hold unchanged. AP appears only after ready.
  Support reference, current WhatsApp and server/deadline times support screenshots.

## Durable provider operation

`checkout.Processor.Process(tenant,id)` leases20s/generation under tenant→checkout
lock, commits, performs at most one Notipay create/read, then fences+binds under
the same lock order. Saved canonical JSONB request and idempotency key are reused;
reference is only correlation, never the idempotency mechanism. Due state persists
before I/O. Unknown creates/read failures remain due after5s and retain capacity.
POST transport replay is disabled: a possible commit must not be hidden behind
an implicit retry returning a definite rejection. The persisted generation is the
only create retry boundary. GET retries remain reads and cannot create a payment.
API key rotation uses the latest replacement only when its integration identity
and merchant equal the referenced version (prefer matching current, otherwise
latest retained version). Never changes the saved intent or switches an old
purchase to another account. Current/directly referenced versions and the latest
credential version of each referenced integration remain cleanup dependencies.

Validate exact merchant/mode/reference/principal, kind, total/unique bounds,
status/version and original deadlines/payment ID. Apply only newer versions and
never return a terminal state to pending. First definite rejection can release;
a rejection after an ambiguous earlier attempt cannot prove absence and stays
creation_unknown. Confirmed expired explicitly releases, never a local countdown.
An event-confirmed terminal state wins over a late read failure and preserves its
fulfillment action. Provider raw errors/keys/private body are never returned/logged.

CP07 adds signed early/duplicate webhook ingress, worker-driven due operations
without an open browser, and at-most-one attempted Atlas fulfillment + atomic
ready/access/consume. CP08 extends access/claim projection and resume after
fulfilled; CP09 adds retention/startup cleanup and recovery coverage.

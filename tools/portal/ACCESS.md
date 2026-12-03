# Portal account access (CP08)

Public API is under `/_portal-api/v1/portals/{slug}`. Every route uses registry
scope; mutations require the persistent browser cookie, exact Origin and CSRF.
No public account/email/OTP ID input or tenant-token fallback is accepted.

- `POST /claims {transaction_id}` normalizes the AP and links an existing ready
  portal purchase. Claim creates no user/transaction, and does not open a window.
- `POST /checkouts/{uuid}/open {accepted:true}` binds the first owner and a fixed
  deadline under tenant→checkout/access lock. Same owner retries return the original
  deadline; another browser409; missing link404; elapsed/unavailable410. No automatic
  open on GET, claim, preload or payment confirmation.
- `GET /checkouts/{uuid}/account` authorizes original user/account/profile/variant
  mapping and current status/expiry on every fetch. Returns login/account password,
  profile metadata, current enable flags and ordered current guide URLs. Never
  mailbox password, integration credentials or other account fallback.
- Deadline is at most opened+10minutes, current user expiry and transaction+one
  UTC calendar year. Time is sampled again after blocking work and before commit;
  responses are no-store/no-referrer. Deleting/deactivating/reassigning the user
  denies access. Sales/listing disable does not revoke an existing purchase.

## Inbox

`GET /checkouts/{uuid}/inbox?before=<opaque-message-id>` returns at most50 messages,
never RAW body in the list. Detail `/inbox/{messageId}` uses the same authorization
and SQL predicate: exact case/trim normalized mapped mailbox, selected subject,
tenant, opened≤email_date≤now, created_at≥opened. New ingestion does not make old
backfill visible. Current inbox enable is checked on list and detail.

RAW detail is an HTML document with CSP `sandbox`, no script/same-origin, default
resources none, data images only, no forms/base navigation/referrer. The UI must
also use a sandboxed iframe (not innerHTML). Browser tests prove opaque origin,
parent canary unchanged and blocked exfil requests. Non-RAW detail remains JSON
for escaped text rendering. API tests don't substitute for CP11 UI/CP12 proxy.

## OTP

The portal calls `otp.ReadAccountCodeInTx` with a server-resolved account in its
own transaction, reusing the existing encrypted loader, validator and generator.
Existing tenant OTP HTTP behavior remains unchanged. Production main injects the
existing OTP crypto; no new public credential/seed/export management surface.

- `GET /checkouts/{uuid}/otp` previews only, including HOTP with no counter advance.
  DTO includes current code/type/server_time/access deadline and period_end for
  time credentials only; no seed/URI/next_code/counter/OTP IDs.
- `POST /checkouts/{uuid}/otp/copy {operation_id:UUID}` consumes HOTP under OTP row
  lock, stores encrypted code+counter/hash and advances counter in one transaction.
  Lost response/copy failure retries same operation return the original result.
  Same-operation concurrent calls advance once. Storage failure rolls back both.
- Replays require original credential still linked to mapped account and current
  grant/config authorization. Expired operations never become new consumption.
  Result TTL≤access, encrypted with tenant/checkout/operation-separated context.
- Time code generation samples DB time after waiting for credential lock. A code
  that expired before final authorization isn't returned as current. Period follows
  credential (e.g.45seconds), Steam uses existing generator, never a client seed.

## Required browser setup

```sh
npm ci --prefix tools/portal/browser --ignore-scripts
node tools/portal/browser/node_modules/playwright/cli.js install chromium
python3 tools/portal/stack.py
```

Playwright version is pinned; missing runtime/browser fails, not skip. Tests serve
the production public handler through loopback HTTPS with real disposable PG.
Only synthetic credentials/AP cross subprocess stdin, never command-line URLs or
arguments. Node process has a bounded timeout and browser context is discarded.
Full suite also covers prior Shopee/capacity/worker/fulfillment behavior.

No production deployment, live mailbox, real provider payment, WhatsApp message
or bot dispatch is authorized by this local checkpoint.

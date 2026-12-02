# Portal catalog, listing and promo contract (CP03)

## Tenant Produk Platform

Existing `/platform-product` routes/auth retain legacy response shapes. A portal
row adds optional typed `portal`; Shopee responses omit it and preserve `variant`
and existing IDs. No old data is normalized/backfilled/deleted. The frontend-only
external-ID field from the CP00 audit remains untouched; no backing column or
new contract is invented here.
Platform create/update bodies are bounded32KiB before the existing decoder.

Create sends `platform:"portal"`, name, string product_variant_id and `portal`:

```json
{"active":false,"image_media_id":null,"enable_otp":false,"enable_inbox":false,
 "subject_ids":[],"rules":[],"login_steps":[],"revision":0}
```

Step: `{id?:UUID,image_media_id?:UUID,title,description}`. Empty new step ID gets
a server UUID. Step array order is authoritative and persisted. Inbox requires
at least one tenant subject. Media must be ready and belong to the tenant.
Write validates arrays/text/IDs before atomic parent+extension+child commit.
One listing per variant, including inactive listings; duplicate conflict409.

Portal PATCH sends the full desired `portal` object with current revision; name/
product_variant_id remain optional parent changes. Stale revision409. Legacy
Shopee-only variant field is forbidden on portal writes; portal object forbidden
for other platforms. Platform immutable for every new edit. Held checkout fences
variant changes. Delete unreferenced listing removes owned children atomically;
promo/checkout reference409 rolls all changes back. Hiding normally uses active.

## Tenant Promo

GET/POST `/promo`, GET/PATCH/DELETE `/promo/{uuid}`; same tenant auth, no-store.
Responses envelope `{data:Promo}`; list existing pagination envelope. Fields:
id,code,active,platform_product_id|null,discount_type,discount_value,revision.
Creation code trimmed/uppercase A–Z0–9 length3..12, active defaults true. Revision
starts1; PATCH is partial but requires current revision, target omitted keeps,
explicit null makes global. Code canonical uniqueness conflict409. Targets only
same-tenant portal listings, never Shopee. Invalid values/scope422. Delete any
retained checkout snapshot using this promo409; disable instead.

Arithmetic in integer rupiah:7000 less15%→5900 (floor to100), less2000→5000,
replacement2000→2000. Percent1..99, nominal/replacement positive, replacement
not above base; computed principal1..10000000 (Notipay transaction API bound).
The undiscounted base may exceed that bound if a discount makes its principal
payable; quotient/remainder integer arithmetic avoids int64 multiplication overflow.
Global promo can be invalid for a cheaper item: return422 at quote, never clamp.
Channel total including unique code is validated during payment, not guessed by
the customer or quoted as already final here. Credit top-up limits are unrelated.

## Public portal

Base `/_portal-api/v1/portals/{slug}`:

- GET `/catalog?page=1&limit=10` bounded100/page, lists active portal items;
  sales off→empty200. Item fields id/name/variant_name/base_price/duration/
  image_url/available, optional rules. Never stock/profile/reservation counts.
- GET `/listings/{id}` active item/rules; inactive/not-this-tenant/off→404.
- POST `/quote` `{listing_id:"...",promo_code?:"..."}` needs anonymous browser
  cookie+CSRF+exact Origin, no-store. Promo matching case-insensitive.
  Returns sale snapshot version1, quote_hash, available. Sales off409, invalid
  promo/price422. Creates no payment/checkout/user/reservation.

Sale snapshot version1: listing/variant ID+name, base_price/principal, duration,
rules and promo `{id,code,discount_type,discount_value}` or null. SHA256 over its
canonical struct JSON. Price/name/rule/duration/promo changes invalidate approval;
guide/OTP/inbox options and stock fluctuations do not change sale terms.
Recompute at checkout inside its authoritative transaction; hash is not a signed
authorization to charge an arbitrary supplied amount.

Catalog uses consistent DB view and shared normal selection seam, not raw
allow_generate/statistics. CP05 added held occupancy and a read-only Observe
entrypoint: no mutation locks after the catalog snapshot, no claim of capacity
ownership. Purchases recheck under tenant lock; see [CAPACITY.md](CAPACITY.md).
No held-capacity support is claimed by historical CP03 alone.

Only new public/tenant portal and promo routes feature-gated through existing
portal registration; typed product changes are additive to existing management.
No new migrations in CP03: CP01/02 tables supply the constraints and reference
fences. UI/gallery remains CP10/11; no payment/provider requests in this module.

# Media contract (CP02)

Feature-gated with `PORTAL_ROUTES_ENABLED=true`; operator `PORTAL_MEDIA_DIR`
defaults to `data/portal-media`, mounted persistently at `/app/data/portal-media`
by the later infra checkpoint. Do not enable production before release gates.
Single filesystem host only. Metadata and files must be backed up/restored as
one coordinated snapshot; no new object store/native image service is required.

## HTTP

- Tenant authentication (existing `VC` and tenant-header contract) required on
  GET/POST `/media` and DELETE `/media/{uuid}`. Another tenant cannot enumerate,
  select as logo/listing/guide, or delete an owner's images.
- POST: multipart/form-data with exactly one `file` part; raw filename limited
  to255bytes without separators/NUL. The filename is display text only, never
  a storage path. Validate actual decoder, not declared MIME/extension. JPEG,
  PNG, WebP only; maximum5MiB input and20,000,000 pixels, no SVG/GIF passthrough.
-201 `{data:{id,state,original_name,mime_type,bytes,width,height,url}}`; `url` is
  an opaque path at the public portal origin, not an owner schema identifier.
  Bytes/dimensions describe the reencoded output. Never store original metadata.
- GET: `{data:Asset[],meta:{total,page,limit,totalPages},quota:{used,limit:100}}`.
  Only ready images appear. Quota counts uploading/ready/deleting; pages default
  to10, max100. UI uses quota for full/error states, not ready count alone.
- DELETE:204 complete,404 unknown/another tenant,409 `media_in_use` or
  `media_processing`,503 storage/DB unavailable. In-use deletion leaves image and
  collection unchanged. Unlink failure keeps deleting row counted until recovery.
- GET `/_portal-media/{uuid}.{png|jpg}`: only registered ready images, correct
  MIME, nosniff, CSP sandbox, immutable public cache. Image data are explicitly
  nonsecret. Unknown/invalid key404, no directory listing/arbitrary path access.
- Collection responses no-store. Error JSON `{error:{code,message}}`; no raw DB
  exception, filesystem path or secret projection.

## Lifecycle and quota

Tenant row lock protects count+insert uploading. A master opaque locator is
inserted atomically with metadata. Two decoding/upload slots per process bound
body buffering/decoding. No SQL capacity lock is held while decoding/reencoding.
Source pixel bound is checked with DecodeConfig before full decode. Max output
side1600, no upscale. JPEG quality85 for opaque photos, lossless PNG for PNG/text
and transparent images; WebP decoding uses pinned pure-Go x/image v0.45.0.
EXIF orientation is applied from JPEG APP1, PNG eXIf, or WebP EXIF before metadata
is stripped. CatmullRom handles normal resizing; extreme source sides above6400
use a bounded ApproxBiLinear prepass. Portrait views are transposed for scaling
scratch locality, avoiding unbounded tall-image kernel/scratch allocations.
Lossy bytes may differ and are not guaranteed always smaller.

Files are UUID generated, written under `tmp/` (private, never served), synced,
renamed under `files/`, and directory synced before ready DB commit. If commit
outcome is unknown, leave record/file fenced; recovery decides from durable
state, never deletes a possibly ready image based on an HTTP failure.

References have RESTRICT FK plus readiness trigger with FOR SHARE: uploading or
deleting images cannot acquire a new reference during asynchronous removal.
Delete locks tenant/image, validates every FK through a rolled-back DELETE
savepoint, commits deleting state, unlinks, then drops metadata+locator atomically.
PostgreSQL18 RESTRICT SQLSTATE23001 and traditional23503 map to409.

Startup catch-up plus existing Asynq worker `portal:media-recovery` every minute:
stale uploading after15minutes and deleting are repeatable; orphan files older
than15minutes with no master registration are removed. Registered ready files
are never reaped. Retry is safe; queue uniqueness is only load suppression, not
the source of lifecycle safety. DB failure stops recovery rather than guessing.
No customer/payment/WhatsApp side effects. Broader portal jobs remain CP09.

Schema: master010 locator; tenant017 readiness guards, additive to CP01 tables.
Production rollback is feature/sales disable, not destructive down migration.
Disposable upgrade/down-up tests cover the migrations and old Shopee fixtures.

Quality evidence uses generated logo/text/photo/20MP samples. Exact PNG text/
logo pixels preserved without upscale; alpha/orientation and lossy dimensions
asserted. Full samples and command logs persist in workspace CP02 artifacts.

# Portal retention and recovery (CP09)

Opt-in `PORTAL_JOBS_ENABLED=true` registers cleanup on the existing Asynq worker
and its single scheduler: daily03:15UTC and startup catch-up. The existing tick
continues full cleanup batches; an empty scan is cooled down for one minute.
Restart discards scan hints, never PostgreSQL eligibility. No new service.

Cleanup enumerates at most100 configured tenants per pass and attempts at most200
expired purchases. Cursor wrap avoids starving later tenants. Each deletion is a
separate bounded transaction: tenant capacity lock→checkout lock, database wall
clock cutoff recheck, generation fence/clear lease, cascading delete of operational
children. Unknown/held at cutoff is administrative purge, NOT payment confirmation,
refund, failure proof or permission to invoke Atlas create again. Missing old IDs
are handled by provider completion, webhook and fulfillment without reconstruction.

Tenant018 anchors new checkout cutoff to creation+one UTC calendar year; after
Atlas success it uses actual transaction creation+one calendar year. Leap dates
clamp by PostgreSQL calendar arithmetic, not365days or a session DST timezone.
Existing UTC writer calculations remain compatible. Public/API and worker cutoff
checks deny elapsed grants even before cleanup runs. Waits for tenant locks cannot
use transaction-start `NOW()` as fresh retention authorization.

Checkout deletion cascades reservations, browser links, access, events and HOTP
operations, never actual Atlas user/history, tenant configuration, Media, listings
or promos. Native Timescale transaction/item retention remains independent, with
no foreign key from operational controls to hypertables and no retention policy
on ordinary portal tables.

Orphan cleanup under the tenant lock is bounded200 per kind: scrub expired HOTP
ciphertext, retain operation tombstones until access cannot authorize consumption,
then remove them; delete retired payment versions only if not current, directly
referenced or latest for the original merchant/integration of a retained purchase.
Expired master browser records are removed in batches, with a final expiry
predicate to protect concurrent renewal. No browser cleanup cascades purchases.
Media temporary-file/upload/deleting recovery stays in the existing Media job.

Redis is only wakeup/delivery. Browser status/access and signed webhook inbox use
PostgreSQL; new payments fail closed on limiter failure. No claim of cold-start
availability without Redis. Lost enqueue/runtime outage is recovered by scheduler,
startup and DB scans; retries never repeat a marked Atlas effect.

Acceptance/evidence is at workspace `.scratch/atlas-portal/evidence/CP-09.md`.
Run the unfiltered disposable stack and identical-source repeat, race/vet/build,
static CGO0 build and Python harness checks. Focused tests are not acceptance.
No production cleanup, live payment/mailbox, push or deployment is authorized.

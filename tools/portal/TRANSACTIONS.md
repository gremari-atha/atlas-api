# Transaction internal effect contract (CP04)

`internal/modules/transaction` now separates write effects from HTTP projection.
Two trusted in-process APIs accept context, **caller-owned pgx.Tx**, tenant ID:

- `CreateLegacyInTx(..., CreateTransactionPayload) (CreateResult,error)`
- `CreatePortalInTx(..., PortalCreate) (CreateResult,error)`

Neither commits, starts goroutines, emits external messages, nor retries a SQL
effect. Caller **must rollback on error**, commit only after all related required
effects succeeded. CP05 consumes the bound reservation in this operation; portal
caller must add ready/access/attempt state in the same transaction (CP07). Don't
commit a user first and finalize separately.

`CreateResult` has Transaction pointer, Users, typed SelectionFailure list and
Existing flag. No transaction + selection failures is a handled business result,
not successful fulfillment. SQL errors are errors, not NOT_AVAILABLE wrappers.
Required user/account-batch/transaction/item write failure aborts all effects.
Tenant row lock then canonical variant locks serialize capacity/idempotency.
Broader normal writer guards/held occupancy are now CP05; no live checkout yet.

PortalCreate is **not** an HTTP request DTO: CheckoutID, AP ID, customer,
variant/profile IDs, final Notipay total and snapshot duration milliseconds. The
AP must match its own held checkout/profile/variant (CP05). Validates namespace,
single item, positive channel total/duration, actual profile variant/eligibility.
Current variant price/duration cannot overwrite trusted charged snapshot values.
Existing AP ID returns ErrExistingPortalTransaction, never calls create again;
future marker/fencing determines the result instead of retrying this API.

Legacy tenant HTTP keeps auto/manual placement, price override, partial multiitem
201 and failed-items payload, all-selection-failed200, and existing-ID200 read.
AP-format IDs and platform portal cannot be created through this untrusted path;
platform PATCH cannot turn ordinary transactions into portal or change an AP's
platform. Normal customer metadata edits/legacy platforms are not redesigned.

After write commit, HTTP enriches returned users with account/profile details.
A failed read returns201 with basic committed result and projection_incomplete;
it cannot repeat effects. Existing-ID read projection failure503 committed=true
with transaction_id makes ambiguity explicit; clients read the same ID, never
invent a new create. Both immediate Query errors and deferred Rows.Err/Scan
errors are handled. Success response shapes remain unchanged.

No AP in failure access logs/error formatting. Public browser APIs still cannot
put AP in URLs; authorized tenant transaction detail uses existing route and
redacted access logging. No raw SQL/credential projection errors are logged here.

Real DB tests cover manual+auto+override+partial/idempotent HTTP, trusted caller
rollback/commit+duration/total, namespace rejection, four trigger-induced write
faults, and column-restricted PostgreSQL role to force post-commit projection
failure. No per-query mocks or production test endpoints. Existing selection,
Shopee/bot, old/new migration and full required stack regressions still mandatory.

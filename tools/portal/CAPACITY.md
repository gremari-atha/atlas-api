# Capacity and reservation contract (CP05)

`internal/modules/accountselection` owns the shared policy for normal placement,
portal reservations and authenticated profile projections. No new public checkout
endpoint or provider call is enabled here. Uses CP01 schema; no CP05 migration.

## Transaction discipline

- `Begin(ctx,pool,tenant)` / `LockTenant(ctx,tx,tenant)` takes master tenant row
  FOR UPDATE first, bounded lock wait5s (caller deadline may be shorter).
- Then checkout (if any), canonical variant locks, account/profile/user writes.
  Never acquire tenant after locking checkout from an event/access-only tx.
- All authoritative mutation reads happen after tenant lock, with READ COMMITTED
  fresh snapshots. Caller commits or rolls back; module never retries effects.
- No network/Asynq/WebSocket/image decoding while capacity lock is held. Scheduler
  password reset commits its validation read before existing bot dispatch.

## Selection and held occupancy

`Select` is the locked mutation selector; `Observe` is read-only and shares the
same candidate query. Catalog/detail/quote observe a consistent snapshot without
blocking on mutation locks. Checkout must revalidate via Select/Reserve, never
authorize using the public availability boolean.

Held reservations consume profile capacity until explicitly terminal. Past QR/
checking deadlines do not remove them. Fill-first priorities and round-robin
account totals count actual active users + held. Automatic eligibility remains
existing allow_generate/account status/freeze/cooldown policy; no new interval,
move or user-timpa feature.

Cooldown0: physical free=max_user−actual_active−held. Cooldown>0 with a hold:
profile exclusive even if physical free remains. Actual reserved count is still
the true number of purchases, not every blocked free unit.

`Reserve(ctx,tx,tenant,checkout,variant)` binds one concrete profile to existing
checkout intent under tenant→checkout locks. Same held checkout is idempotent.
`EndReservation(...,"released"|"consumed",reason)` changes state, clears live FKs,
saves ended_at/history and drops checkout.holds_capacity atomically. Terminal
state cannot change/reopen. Ending a reservation is not a payment confirmation.

Trusted `transaction.PortalCreate` now requires CheckoutID as well as AP/profile/
variant/total/duration. It checks own held unit and AP binding, preserves other
holds, inserts user/item/transaction and consumes its unit in the caller tx.
CP07 still must atomically write ready/access/attempt fencing and never retry the
create. Error requires caller rollback, including failed reservation consumption.

## Normal and admin writers

- Account-user explicit create/reactivation uses CheckNormal after lock. Held
  conflict409, unknown DB availability503; no raw SQL/claim code in guard errors.
- Legacy transaction partial multiitem contract is preserved: held business
  failure becomes NOT_AVAILABLE/COOLDOWN per item, all failed200, partial201;
  SQL errors abort all effects. HTTP2xx is not fulfillment success.
- Without held, existing manual placement can bypass automatic allow_generate/
  cooldown policy as before. `normal_add_allowed` describes this explicit manual
  Add User path, not automatic selector eligibility. No-held rules not redesigned.
- Admin account eligibility/password/mailbox/variant/batch/expiry edits, reset
  modifier edits, freeze, profile allow=false and destructive capacity shrink
  reject held conflicts. Safe name/pin/capacity increase/price/duration edits may
  proceed; purchased duration/price remain checkout snapshots.
- Profile/account/variant/product/email deletes guard held across cascade
  ancestors before any write. Terminal reservation history releases operational
  FK; checkout listing/variant snapshot dependencies retain their own lifecycle.
- Normal create/account/profile, remove/reactivate user and unfreeze serialize
  with the same tenant lock. Explicit superadmin tenant removal keeps destructive
  behavior; master DELETE itself takes the tenant lock before schema drop.
- Native disable/unfreeze lifecycle uses same lock but does not wait forever for
  hold resolution. A naturally disabled held account cannot be fulfilled. Exact
  existing ready+password bot callback at stored ended batch remains allowed;
  cannot forge/shorten that deadline or change mailbox/variant in same request.

## Authenticated read model (CP10 consumer)

Profile detail/list and nested account detail add:
`active_user_count`, `reserved_count`, `physical_free_count`,
`normal_add_allowed`, `block_reason`, `reservations:[{id,support_reference,state}]`.
Single-statement projection has coherent counts/reference list; it is not an
authorization token. No AP secret included. Render actual users, then actual
Reserved placeholders, then free units; show overcapacity warning, not hide users.
Reasons: full, reservation_cooldown, account_disabled/account_frozen while held.
No-held manual policy preserved. UI remains CP10; these are backend DTOs only.

## Evidence

Real disposable DB/HTTP/module tests: last-slot buyers vs buyer/manual, held
cooldown/capacity, admin shrink/freeze/delete/reassign/cascade races, safe edits,
all other normal writer locks, native lifecycle, fill policies, observer vs lock,
checking deadline retention, atomic consume rollback, terminal/idempotent states,
consume trigger failure and guard read timeout. Full no-held legacy/Shopee/bot
contract regressions still mandatory. No per-query mocks/production test hooks.

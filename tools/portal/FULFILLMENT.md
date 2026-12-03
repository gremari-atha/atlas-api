# Signed events, worker and single-attempt fulfillment (CP07)

Public endpoint: `POST /_portal-api/v1/webhooks/notipay/{portalUUID}`.
No browser cookie/CSRF/Origin is required; browser mutations retain their own
subtree policy. All public paths, including unknown ones, strip credentialed CORS.

## Ingress

- JSON body128KiB, no-store. Require single Event-Id/Timestamp/Signature headers.
  Signature `v1=`+lowercase hex HMAC-SHA256 over ASCII Unix sendtime+'.'+original
  bytes; secret UTF8 bytes as-is. Sendtime±300s; occurred_at may be old on replay.
- Verify retained current/active-integration secret versions before contract
  parsing; max32 candidates. A temporarily unavailable/decryptable missing key or
  incomplete candidate scan cannot cause a possibly valid target to be silently
  dropped: return503 where target verification cannot be established. No secret
  or raw body is logged/echoed. Unknown provider metadata is not retained.
- Contract version1, header/body event ID equality, type agrees with payment
  status; required fields are present/non-null and UTF8 valid. Invalid signature
  401, invalid contract400, storage503; durable successful/duplicate/old/known
  signed unknown204. Current unrelated integration cannot authorize old purchase.
- Under tenant→checkout lock, save normalized inbox+immutable payment binding+
  monotonic status/due in one transaction before2xx. Reference correlates a saved
  intent only; no order from event, no fulfillment inside HTTP request. Original
  merchant/scope/principal/total/unique/QR/deadlines/payment ID must match.
  Conflicting signed events are audited as redacted error codes, no replacement.

## Worker

`PORTAL_JOBS_ENABLED=true` with portal routes configured registers `portal:tick`
in existing Asynq worker/scheduler: every10s plus startup enqueue. Existing Media
recovery uses that same scheduler. Tick payload empty; no AP/password/body/secret.
Tasks timeout90s, DB due-work loop80s/50 checkouts/100-tenant scan with round-robin
cursor. Same-handler concurrent tick is coalesced; replicas remain safe through
DB locks/HTTP lease and fulfillment marker, not queue uniqueness alone.

Filter processable states, prioritize paid work and advance tenant cursor so a
busy earlier tenant cannot monopolize every tick. Cursor is a performance/fairness
hint only; restart repeats safe persisted rows. Redis wakeup failure never erases
DB work; periodic tick recovers. In read-only provider mode, already-paid work
still fulfills while unsendable create/read rows remain durable, not in budget.

## One attempted Atlas create

`checkout.Fulfiller.Process` uses the trusted caller-owned Atlas effect adapter
(`transaction.CreatePortalInTx` by default), never tenant/self HTTP.

1. TxA tenant→checkout: live succeeded/not_started, store random token, attempting,
   generation, started_at and due+60s; commit BEFORE business effect invocation.
2. TxB tenant→checkout: same token/generation/state/live cutoff. Bounded45s context/
  40s statement timeout. Invoke effect once with saved AP/customer/variant/held
   profile/duration and final Notipay total. Atomically write ready/user/transaction
   mapping, consumed hold, unopened portal_access, transaction+calendar-one-year
   UTC purge deadline and buyer-link expiry. Recheck cutoff at final ready write.
3. Known rollback/finalization failure: separate locked read/fence, mark failed+
   release. Payment remains succeeded and support reference/WhatsApp available.
   No another effect call on redelivery. Rollback cleanup bounded3s.
4. Stale/uncertain result: acquire same locks, inspect ready/mapping; fence old
   generation before failure/no-result release. Lock blocked? leave uncertain and
   retry inspection, not effect. Conflicting existing Atlas result remains unknown/
   held/manual. A paused pre-B executor cannot pass the fenced token/generation.

Crash tests kill/restart real test subprocesses at commit boundaries using pgx's
public QueryTracer in the test binary only. No fault environment flag/hook is in
production. Counts observe actual effect adapter calls, not just unique DB rows:

| Crash | Child calls | Recovery calls | Final |
| --- | ---: | ---: | --- |
| Before A commit |0|1|ready|
| After A commit |0|0|failed/manual|
| Before B commit |1|0|failed/manual, effects rolled back|
| After B commit, before response |1|0|ready, same result|

Same-process tracer barriers prove in-flight B blocks recovery; when B commits,
ready wins. Paused afterA executor can be fenced and never invokes create after
resuming. Deferred DB commit faults, ready/access/user write faults and cutoff
crossing roll back the whole effect, preserving the one-attempt marker.

Actual claim/open/inbox/OTP rights are CP08; retention deletion/startup cleanup
and prolonged-outage operational validation are CP09. No production/live payment,
WhatsApp message or bot dispatch is authorized by these local tests.

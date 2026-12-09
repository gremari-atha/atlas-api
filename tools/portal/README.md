# Disposable Atlas Portal integration harness

Run from `atlas-api`:

```bash
python3 -m unittest discover -s tools/portal -p 'test_*.py'
npm ci --prefix tools/portal/browser --ignore-scripts
node tools/portal/browser/node_modules/playwright/cli.js install chromium
python3 tools/portal/stack.py
```

The stack command owns a unique `atlas-portal-test-*` Compose project. It uses
digest-pinned **PostgreSQL18/TimescaleDB and Redis8**, matching the source infra
target. Database/Redis data are tmpfs, host ports are random loopback-only ports,
Redis uses DB15, and no existing containers, volumes, queues or application `.env`
files are used. Compose receives `--env-file /dev/null`. On completion (including
failure), only that invocation's project is removed. Do not use the workspace's
deployment Compose file for these tests.

The migrator is built from the current source and run from an owned temporary
directory under `/tmp/opencode`, with only a `migrations` symlink. This matters
because the existing CLI loads `.env` from its working directory.

`stack.py` starts a loopback Notipay HTTP contract fixture and calls `gate.py`
with explicit `TEST_DATABASE_URL`, `TEST_REDIS_URL`, `TEST_NOTIPAY_ORIGIN`. Direct
gate invocation requires all three. Missing/unsafe targets, unavailable services,
failed Go tests/build/vet, or **any skipped test** fail the command. Do not pass
production credentials, standard DB/Redis ports or remotely hosted services.

The required suite runs `go test -p=1 -race -count=1 -json ./...`, `go vet ./...` and
`go build ./cmd/server ./cmd/migrate`. Legacy integration fixtures receive
`ATLAS_TEST_DATABASE_URL` and `ATLAS_REQUIRE_INTEGRATION=1`; they never load `.env`
or use `DATABASE_URL` as a fallback. Ordinary `go test ./...` without explicit
integration env may skip DB fixtures; that is **not** the required gate.

CP08 API security tests also launch pinned Playwright/Chromium from
`tools/portal/browser` against a disposable HTTPS server and actual API/DB. Missing
Node/browser/dependencies fails, never skips those required assertions. This tests
cookie/bootstrap/open-response-loss/RAW isolation, not the later CP11 SPA or CP12
Traefik composition. The browser runner receives synthetic AP only over stdin.

Package execution is serial (`-p=1`) because existing selection fixtures briefly
register partial schemas that must not be enumerated by the migration CLI test.
Concurrency inside tests is unchanged; `-race` and concurrent writer tests remain
enabled. Future per-package database isolation can remove this package ordering.

CP00 integration checks actual TimescaleDB extension/hypertables, production
tenant HTTP provisioning, CLI tenant migration replay, and synthetic Shopee
resolve/by-names golden fixtures. Existing accountselection fixtures still omit
hypertable statements for focused capacity tests; the CP00 schema test runs real
migrations without filtering them. Later checkpoints must add old-schema upgrade,
portal HTTP, worker and browser coverage rather than infer it from CP00.

Notipay fixture coverage currently includes authenticated qris_payload
create/read, principal + synthetic unique37, stable intent replay and changed
intent409. It generates **no payable QR** and contacts no provider. It does not yet
implement signed event delivery or persistence across fixture restart. CP06 adds
synthetic TLS HTTP ledger/barrier tests for lost responses, original intent retry,
safe projections, Redis outages and concurrency; see [CHECKOUT.md](CHECKOUT.md).
CP07 adds real signed HTTP ingress, provider in-flight barriers, actual Asynq
startup and subprocess crash/recovery coverage; see [FULFILLMENT.md](FULFILLMENT.md).
CP08 adds browser-bound account/inbox/OTP access; see [ACCESS.md](ACCESS.md).
CP09 adds bounded cleanup/startup recovery and actual native retention tests;
see [RETENTION.md](RETENTION.md).
The fixture contract is based on
sibling `atlas-notipay/docs/{payment-api.md,webhooks.md,openapi.yaml}`, not a proof
of live provider payments. No fake test endpoint is added to the production API.

The current Notipay contract is **flat v2 only**, not the former `{data:Payment}`
or nested webhook1. A saved order ID is required before I/O; raw webhook HMAC still
uses `v1=`. Conflicts fence create and recover by exact order; normal private reads
are10s and durable error backoff is10/20/40/80/160/cap300s. Browser polling is local.
Independent literal TLS tests supplement fixture mappers. The actual producer
contract test copies only Notipay build/test sources into `/tmp/opencode`, invokes
its existing owned Postgres/synthetic settlement harness, and consumes actual HTTP
and stored v2 event bytes in Atlas. It never modifies the sibling working tree or
weakens production webhook SSRF checks. Local Docker access and sibling Notipay
sources are therefore required. `PORTAL_TEST_ARTIFACT_DIR` can retain synthetic
producer bytes and source hashes. No live credentials/payment endpoints are used.

The harness covers the API baseline and implemented portal checkpoints. Dashboard test/build/typecheck
commands run separately from `atlas-dashboard` (`bun run test`, `bun run build`,
`bun x --no-install tsc --noEmit`). HTTPS proxy and browser composition are added
when their production components exist (CP10–12).

CP10 builds the sibling `atlas-dashboard` with its installed dependencies into an
owned temporary directory, using explicit synthetic HTTPS API URLs and Vite
`portal-test` mode (no `.env`). Its authenticated Chromium scenario uses actual
tenant routes and the disposable database, not mocked browser API responses.
Install dashboard dependencies first. Optional `PORTAL_DASHBOARD_ARTIFACT_DIR`
saves synthetic screenshots only; it must point to an owned evidence directory.
The fixture has no actual credentials, provider payments or outgoing messages.

CP11 also builds the sibling `atlas-portal`; install its locked dependencies with
`bun install --frozen-lockfile --ignore-scripts` first. The public SPA browser
scenarios exercise actual Go routes and signed synthetic provider events,
including QR PNG decode, success/failed/unknown states and fixed account access.
`PORTAL_SPA_ARTIFACT_DIR` optionally saves synthetic light/dark screenshots.
See [CP11](checkpoints/CP11.md). Container/proxy/restart validation remains CP12.

CP12 requires the sibling portal Docker build context and local Docker access.
`stack.py` passes only its owned network name to the container scenario: actual
API/static images, Traefik HTTPS, bridge-bound synthetic HTTPS Notipay, existing
worker, sales-off pending fulfillment, restart/replay and whole DB+Media restore.
Only UUID-named test containers/images/volumes are cleaned up. Internal navigation
port5002 is never published. See [CP12](checkpoints/CP12.md).

On resource-constrained hosts use `bun run test --maxWorkers=2` for the **full**
dashboard suite. This bounds file workers, not test coverage or assertions; do
not replace a full gate with selected files or enlarged assertion timeouts.

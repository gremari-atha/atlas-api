# WebSocket Deployment Constraints

The WebSocket hub currently keeps live connections, subscriptions, bot
presence, and direct routing in process memory. Run the API WebSocket and task
dispatcher as a single replica until cluster routing is implemented.

Before deploying this version, apply master migration
`000007_create_websocket_task_ledger`. The ledger persists task assignment and
completion identity, but it does not route frames between API processes.

Drain or reconcile terminal bot tasks created by older bot versions before
upgrading. Pre-upgrade SQLite rows do not contain an `execution_id`, so their
completion cannot be authorized against the new assignment ledger. Inspect
`sys_tasks` rows where `source = 'EXTERNAL'`, `reported = 0`, and status is
terminal before replacing the bot binary.

Increasing the API replica count requires a Redis-backed broker with:

- tenant-scoped bot presence with TTL;
- direct routing to the API instance that owns a bot connection;
- cross-instance publication fanout;
- duplicate bot-name protection;
- PostgreSQL-backed assignment as the authoritative task state.

Do not rely on sticky HTTP sessions as a substitute. Workers, dashboards, and
bots can still land on different instances.

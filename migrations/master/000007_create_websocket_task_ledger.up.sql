CREATE TABLE websocket_task_ledger (
    task_id VARCHAR NOT NULL,
    execution_id VARCHAR NOT NULL,
    tenant_id VARCHAR NOT NULL REFERENCES tenant(id) ON DELETE CASCADE ON UPDATE CASCADE,
    bot_name VARCHAR NOT NULL,
    bot_client_id VARCHAR NOT NULL,
    legacy_event_name VARCHAR,
    state VARCHAR NOT NULL CHECK (state IN ('DISPATCHED', 'ACCEPTED', 'FINALIZED', 'EXPIRED')),
    delivery_deadline TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT (NOW() + INTERVAL '2 minutes'),
    completion_id VARCHAR,
    final_status VARCHAR,
    error_message TEXT,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT NOW() NOT NULL,
    updated_at TIMESTAMP WITH TIME ZONE DEFAULT NOW() NOT NULL,
    completed_at TIMESTAMP WITH TIME ZONE,
    PRIMARY KEY (task_id, execution_id)
);

CREATE UNIQUE INDEX websocket_task_ledger_completion_id_unique
ON websocket_task_ledger (tenant_id, completion_id)
WHERE completion_id IS NOT NULL;

CREATE UNIQUE INDEX websocket_task_ledger_active_task_unique
ON websocket_task_ledger (tenant_id, task_id)
WHERE state IN ('DISPATCHED', 'ACCEPTED');

CREATE INDEX websocket_task_ledger_task_tenant_updated
ON websocket_task_ledger (task_id, tenant_id, updated_at DESC);

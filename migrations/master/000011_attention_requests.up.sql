CREATE TABLE master.attention_requests (
    id UUID NOT NULL,
    tenant_id VARCHAR NOT NULL REFERENCES master.tenant(id) ON DELETE CASCADE ON UPDATE CASCADE,
    bot_name VARCHAR NOT NULL,
    module_instance_id VARCHAR,
    kind TEXT NOT NULL CHECK (kind IN ('otp', 'submit', 'notice', 'live_assist')),
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processing', 'resolved', 'expired', 'cancelled')),
    title TEXT,
    prompt TEXT,
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    sensitive BOOLEAN NOT NULL DEFAULT false,
    attempt INTEGER NOT NULL DEFAULT 0,
    last_error TEXT,
    expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at TIMESTAMPTZ,
    resolved_by TEXT,
    resolved_note TEXT,
    PRIMARY KEY (id, created_at)
);

SELECT create_hypertable(
    'master.attention_requests',
    'created_at',
    if_not_exists => TRUE,
    chunk_time_interval => INTERVAL '1 day'
);

SELECT add_retention_policy(
    'master.attention_requests',
    INTERVAL '1 month',
    if_not_exists => TRUE
);

CREATE INDEX idx_attention_requests_tenant_bot_status_time
    ON master.attention_requests (tenant_id, bot_name, status, created_at DESC);

CREATE INDEX idx_attention_requests_id
    ON master.attention_requests (id);

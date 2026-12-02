-- Tenant schemas own image metadata; this index resolves opaque public keys
-- without exposing tenant schema names or scanning every tenant per image read.
CREATE TABLE media_locator (
    id UUID PRIMARY KEY,
    tenant_id VARCHAR NOT NULL REFERENCES tenant(id) ON DELETE CASCADE,
    storage_key VARCHAR(64) NOT NULL UNIQUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX media_locator_tenant ON media_locator(tenant_id,id);

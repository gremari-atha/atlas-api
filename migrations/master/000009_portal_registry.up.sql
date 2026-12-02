CREATE TABLE portal_registry (
    id UUID PRIMARY KEY,
    tenant_id VARCHAR NOT NULL UNIQUE REFERENCES tenant(id) ON DELETE CASCADE ON UPDATE CASCADE,
    slug VARCHAR(50) NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9]([a-z0-9-]{1,48})[a-z0-9]$'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE FUNCTION portal_registry_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.slug IS DISTINCT FROM OLD.slug OR NEW.id IS DISTINCT FROM OLD.id
       OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id THEN
        RAISE EXCEPTION 'portal identity is immutable' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER portal_registry_identity BEFORE UPDATE ON portal_registry
    FOR EACH ROW EXECUTE FUNCTION portal_registry_immutable();

CREATE TABLE portal_browser (
    id UUID PRIMARY KEY,
    token_hash BYTEA NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX portal_browser_expiry ON portal_browser(expires_at);

CREATE TABLE media_asset (
    id UUID PRIMARY KEY,
    state VARCHAR NOT NULL CHECK (state IN ('uploading','ready','deleting')),
    storage_key VARCHAR NOT NULL UNIQUE,
    original_name VARCHAR(255) NOT NULL,
    mime_type VARCHAR CHECK (mime_type IN ('image/jpeg','image/png')),
    bytes BIGINT CHECK (bytes > 0),
    width INT CHECK (width > 0 AND width <= 1600),
    height INT CHECK (height > 0 AND height <= 1600),
    upload_deadline TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (state <> 'ready' OR (mime_type IS NOT NULL AND bytes IS NOT NULL AND width IS NOT NULL AND height IS NOT NULL))
);
CREATE INDEX media_asset_recovery ON media_asset(state,upload_deadline);

CREATE TABLE portal_payment_config (
    id UUID PRIMARY KEY,
    merchant_code VARCHAR(64) NOT NULL,
    integration_identity UUID NOT NULL,
    api_key_encrypted TEXT NOT NULL,
    webhook_secret_encrypted TEXT NOT NULL,
    key_version INT NOT NULL CHECK (key_version > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    retired_at TIMESTAMPTZ
);

CREATE TABLE portal_config (
    singleton BOOL PRIMARY KEY DEFAULT true CHECK (singleton),
    portal_id UUID NOT NULL UNIQUE REFERENCES master.portal_registry(id) ON DELETE CASCADE,
    sales_enabled BOOL NOT NULL DEFAULT false,
    brand_name VARCHAR(100) NOT NULL DEFAULT '',
    whatsapp VARCHAR(16) NOT NULL DEFAULT '',
    theme VARCHAR NOT NULL DEFAULT 'light' CHECK (theme IN ('light','dark')),
    logo_media_id UUID REFERENCES media_asset(id) ON DELETE RESTRICT,
    current_payment_config_id UUID REFERENCES portal_payment_config(id) ON DELETE RESTRICT,
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (NOT sales_enabled OR (brand_name <> '' AND whatsapp <> '' AND current_payment_config_id IS NOT NULL))
);

CREATE UNIQUE INDEX platform_product_portal_variant ON platform_product(product_variant_id) WHERE platform = 'portal';
CREATE TABLE platform_product_portal (
    platform_product_id BIGINT PRIMARY KEY REFERENCES platform_product(id) ON DELETE RESTRICT,
    active BOOL NOT NULL DEFAULT false,
    image_media_id UUID REFERENCES media_asset(id) ON DELETE RESTRICT,
    enable_otp BOOL NOT NULL DEFAULT false,
    enable_inbox BOOL NOT NULL DEFAULT false,
    rules TEXT[] NOT NULL DEFAULT '{}',
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE FUNCTION portal_listing_parent() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM platform_product WHERE id=NEW.platform_product_id AND platform='portal' FOR SHARE) THEN
        RAISE EXCEPTION 'portal listing requires portal platform' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER portal_listing_parent_check BEFORE INSERT OR UPDATE ON platform_product_portal
    FOR EACH ROW EXECUTE FUNCTION portal_listing_parent();
CREATE FUNCTION platform_product_keep_platform() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.platform IS DISTINCT FROM OLD.platform THEN
        RAISE EXCEPTION 'platform is immutable' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER platform_product_immutable BEFORE UPDATE ON platform_product
    FOR EACH ROW EXECUTE FUNCTION platform_product_keep_platform();

CREATE TABLE portal_listing_subject (
    platform_product_id BIGINT NOT NULL REFERENCES platform_product_portal(platform_product_id) ON DELETE RESTRICT,
    email_subject_id BIGINT NOT NULL REFERENCES email_subject(id) ON DELETE RESTRICT,
    PRIMARY KEY(platform_product_id,email_subject_id)
);
CREATE TABLE portal_login_step (
    id UUID PRIMARY KEY,
    platform_product_id BIGINT NOT NULL REFERENCES platform_product_portal(platform_product_id) ON DELETE RESTRICT,
    position INT NOT NULL CHECK (position >= 0),
    image_media_id UUID REFERENCES media_asset(id) ON DELETE RESTRICT,
    title VARCHAR(200) NOT NULL CHECK (length(trim(title)) > 0),
    description TEXT NOT NULL CHECK (length(trim(description)) > 0),
    UNIQUE(platform_product_id,position) DEFERRABLE INITIALLY IMMEDIATE
);
CREATE TABLE portal_promo (
    id UUID PRIMARY KEY,
    code VARCHAR(12) NOT NULL UNIQUE CHECK (code ~ '^[A-Z0-9]{3,12}$'),
    active BOOL NOT NULL DEFAULT true,
    platform_product_id BIGINT REFERENCES platform_product_portal(platform_product_id) ON DELETE RESTRICT,
    discount_type VARCHAR NOT NULL CHECK (discount_type IN ('percent','nominal','price')),
    discount_value BIGINT NOT NULL CHECK (discount_value > 0),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (discount_type <> 'percent' OR discount_value < 100)
);

CREATE TABLE portal_checkout (
    id UUID PRIMARY KEY,
    portal_id UUID NOT NULL,
    browser_id UUID NOT NULL,
    client_intent_key VARCHAR(128) NOT NULL,
    intent_hash BYTEA NOT NULL,
    support_reference VARCHAR(64) NOT NULL UNIQUE,
    ap_id VARCHAR(28) NOT NULL UNIQUE CHECK (ap_id ~ '^AP[A-Z2-7]{26}$'),
    listing_id BIGINT NOT NULL REFERENCES platform_product_portal(platform_product_id) ON DELETE RESTRICT,
    product_variant_id BIGINT NOT NULL REFERENCES product_variant(id) ON DELETE RESTRICT,
    customer_name VARCHAR(100) NOT NULL,
    snapshot JSONB NOT NULL CHECK (jsonb_typeof(snapshot) = 'object'),
    quote_hash BYTEA NOT NULL,
    payment_config_id UUID NOT NULL REFERENCES portal_payment_config(id) ON DELETE RESTRICT,
    notipay_scope_id UUID NOT NULL,
    notipay_id VARCHAR(128),
    notipay_reference VARCHAR(128) NOT NULL,
    notipay_idempotency_key VARCHAR(128) NOT NULL,
    notipay_request JSONB NOT NULL CHECK (jsonb_typeof(notipay_request) = 'object'),
    principal BIGINT NOT NULL CHECK (principal > 0),
    unique_code BIGINT CHECK (unique_code >= 0),
    total BIGINT CHECK (total > 0),
    qris_payload TEXT,
    merchant_name TEXT,
    expires_at TIMESTAMPTZ,
    checking_ends_at TIMESTAMPTZ,
    payment_state VARCHAR NOT NULL CHECK (payment_state IN ('creating','creation_unknown','pending','verifying','succeeded','expired','creation_failed')),
    payment_version BIGINT NOT NULL DEFAULT 0 CHECK (payment_version >= 0),
    fulfillment_state VARCHAR NOT NULL DEFAULT 'not_started' CHECK (fulfillment_state IN ('not_started','attempting','ready','failed','unknown')),
    holds_capacity BOOL NOT NULL DEFAULT true,
    attempt_token UUID,
    attempt_started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    last_error_code VARCHAR(100),
    transaction_created_at TIMESTAMPTZ,
    account_user_id BIGINT,
    account_id BIGINT,
    profile_id BIGINT,
    next_action_at TIMESTAMPTZ,
    lease_owner UUID,
    lease_until TIMESTAMPTZ,
    generation BIGINT NOT NULL DEFAULT 0,
    purge_after TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(browser_id,client_intent_key),
    CHECK (total IS NULL OR (unique_code IS NOT NULL AND total = principal + unique_code)),
    CHECK (fulfillment_state <> 'ready' OR (transaction_created_at IS NOT NULL AND account_user_id IS NOT NULL AND account_id IS NOT NULL AND profile_id IS NOT NULL AND total IS NOT NULL AND NOT holds_capacity))
);
CREATE UNIQUE INDEX portal_checkout_payment ON portal_checkout(notipay_scope_id,notipay_id) WHERE notipay_id IS NOT NULL;
CREATE UNIQUE INDEX portal_checkout_active_browser ON portal_checkout(browser_id) WHERE holds_capacity;
CREATE INDEX portal_checkout_due ON portal_checkout(next_action_at,id) WHERE next_action_at IS NOT NULL;
CREATE INDEX portal_checkout_purge ON portal_checkout(purge_after,id);
CREATE INDEX portal_checkout_resume ON portal_checkout(browser_id,created_at);
CREATE INDEX portal_checkout_listing ON portal_checkout(listing_id,created_at);

CREATE TABLE portal_reservation (
    id UUID PRIMARY KEY,
    checkout_id UUID NOT NULL UNIQUE REFERENCES portal_checkout(id) ON DELETE CASCADE,
    profile_id BIGINT REFERENCES account_profile(id) ON DELETE RESTRICT,
    account_id BIGINT REFERENCES account(id) ON DELETE RESTRICT,
    variant_id BIGINT REFERENCES product_variant(id) ON DELETE RESTRICT,
    historical_profile_id BIGINT NOT NULL,
    historical_account_id BIGINT NOT NULL,
    historical_variant_id BIGINT NOT NULL,
    state VARCHAR NOT NULL CHECK (state IN ('held','consumed','released')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at TIMESTAMPTZ,
    reason VARCHAR(100),
    CHECK ((state='held' AND profile_id IS NOT NULL AND account_id IS NOT NULL AND variant_id IS NOT NULL AND ended_at IS NULL)
        OR (state<>'held' AND profile_id IS NULL AND account_id IS NULL AND variant_id IS NULL AND ended_at IS NOT NULL))
);
CREATE INDEX portal_reservation_profile ON portal_reservation(profile_id) WHERE state='held';
CREATE INDEX portal_reservation_variant ON portal_reservation(variant_id) WHERE state='held';

CREATE TABLE portal_access (
    checkout_id UUID PRIMARY KEY REFERENCES portal_checkout(id) ON DELETE CASCADE,
    opened_at TIMESTAMPTZ,
    owner_browser_id UUID,
    access_expires_at TIMESTAMPTZ,
    retention_deadline TIMESTAMPTZ NOT NULL,
    CHECK ((opened_at IS NULL AND owner_browser_id IS NULL AND access_expires_at IS NULL)
        OR (opened_at IS NOT NULL AND owner_browser_id IS NOT NULL AND access_expires_at IS NOT NULL
            AND access_expires_at <= opened_at + INTERVAL '10 minutes' AND access_expires_at <= retention_deadline))
);
CREATE FUNCTION portal_access_keep_owner() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.opened_at IS NOT NULL AND (
        NEW.opened_at IS DISTINCT FROM OLD.opened_at OR
        NEW.owner_browser_id IS DISTINCT FROM OLD.owner_browser_id OR
        NEW.access_expires_at IS NULL OR NEW.access_expires_at > OLD.access_expires_at) THEN
        RAISE EXCEPTION 'portal access cannot be reopened or extended' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER portal_access_immutable BEFORE UPDATE ON portal_access
    FOR EACH ROW EXECUTE FUNCTION portal_access_keep_owner();
CREATE TABLE portal_browser_link (
    checkout_id UUID NOT NULL REFERENCES portal_checkout(id) ON DELETE CASCADE,
    browser_id UUID NOT NULL,
    kind VARCHAR NOT NULL CHECK (kind IN ('buyer','claim')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(checkout_id,browser_id)
);
CREATE TABLE portal_webhook_event (
    event_id VARCHAR(128) PRIMARY KEY,
    checkout_id UUID NOT NULL REFERENCES portal_checkout(id) ON DELETE CASCADE,
    status_version BIGINT NOT NULL CHECK (status_version > 0),
    event_type VARCHAR NOT NULL,
    normalized_payload JSONB NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL,
    received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    processed_at TIMESTAMPTZ,
    last_error_code VARCHAR(100)
);
CREATE TABLE portal_hotp_operation (
    checkout_id UUID NOT NULL REFERENCES portal_checkout(id) ON DELETE CASCADE,
    operation_id UUID NOT NULL,
    request_hash BYTEA NOT NULL,
    otp_id BIGINT NOT NULL,
    consumed_counter BIGINT NOT NULL CHECK (consumed_counter >= 0),
    code_encrypted TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(checkout_id,operation_id)
);

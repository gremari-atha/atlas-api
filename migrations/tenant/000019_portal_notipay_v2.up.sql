-- First deployment uses fresh v2 payment data. Refuse a populated pre-v2
-- checkout table rather than inventing identities or deleting obligations.
ALTER TABLE portal_checkout
    ADD COLUMN notipay_order_id VARCHAR(50) NOT NULL,
    ADD COLUMN provider_error_count INT NOT NULL DEFAULT 0 CHECK (provider_error_count BETWEEN 0 AND 6),
    ADD COLUMN provider_create_fenced BOOL NOT NULL DEFAULT false,
    ADD CONSTRAINT portal_checkout_order_format CHECK (notipay_order_id ~ '^atlas-portal-[0-9a-f]{32}$'),
    ADD CONSTRAINT portal_checkout_order_request CHECK (
        notipay_request ? 'order_id' AND
        jsonb_typeof(notipay_request->'order_id') = 'string' AND
        (notipay_request->>'order_id') IS NOT NULL AND
        notipay_request->>'order_id' = notipay_order_id
    );
CREATE UNIQUE INDEX portal_checkout_order ON portal_checkout(notipay_scope_id,notipay_order_id);

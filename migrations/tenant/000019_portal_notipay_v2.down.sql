DROP INDEX portal_checkout_order;
ALTER TABLE portal_checkout
    DROP CONSTRAINT portal_checkout_order_request,
    DROP CONSTRAINT portal_checkout_order_format,
    DROP COLUMN provider_create_fenced,
    DROP COLUMN provider_error_count,
    DROP COLUMN notipay_order_id;

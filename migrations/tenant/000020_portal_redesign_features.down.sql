ALTER TABLE platform_product_portal
    DROP COLUMN access_window_minutes,
    DROP COLUMN tags,
    DROP COLUMN product_metadata;

ALTER TABLE portal_config
    DROP COLUMN color_theme;

-- Restore the legacy 10-minute constraint without failing rollback on rows
-- whose configured window exceeded 10 minutes; new writes remain constrained.
ALTER TABLE portal_access DROP CONSTRAINT portal_access_check;
ALTER TABLE portal_access ADD CONSTRAINT portal_access_check CHECK (
    (opened_at IS NULL AND owner_browser_id IS NULL AND access_expires_at IS NULL)
    OR (opened_at IS NOT NULL AND owner_browser_id IS NOT NULL AND access_expires_at IS NOT NULL
        AND access_expires_at <= opened_at + INTERVAL '10 minutes'
        AND access_expires_at <= retention_deadline)
) NOT VALID;

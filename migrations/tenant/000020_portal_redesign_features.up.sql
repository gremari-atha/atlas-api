ALTER TABLE portal_config
    ADD COLUMN color_theme VARCHAR NOT NULL DEFAULT 'ocean'
    CHECK (color_theme IN ('ocean','indigo','emerald','amber','rose','graphite'));

-- Access windows are now configured per portal product (1–1440 minutes).
ALTER TABLE portal_access DROP CONSTRAINT portal_access_check;
ALTER TABLE portal_access ADD CONSTRAINT portal_access_check CHECK (
    (opened_at IS NULL AND owner_browser_id IS NULL AND access_expires_at IS NULL)
    OR (opened_at IS NOT NULL AND owner_browser_id IS NOT NULL AND access_expires_at IS NOT NULL
        AND access_expires_at <= opened_at + INTERVAL '1440 minutes'
        AND access_expires_at <= retention_deadline)
);

ALTER TABLE platform_product_portal
    ADD COLUMN product_metadata JSONB NOT NULL DEFAULT '[]'::jsonb
        CHECK (jsonb_typeof(product_metadata) = 'array' AND jsonb_array_length(product_metadata) <= 15),
    ADD COLUMN tags TEXT[] NOT NULL DEFAULT '{}'
        CHECK (cardinality(tags) <= 3),
    ADD COLUMN access_window_minutes INT NOT NULL DEFAULT 10
        CHECK (access_window_minutes BETWEEN 1 AND 1440);

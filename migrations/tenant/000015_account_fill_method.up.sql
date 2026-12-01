ALTER TABLE product_variant
    ADD COLUMN account_fill_method TEXT NOT NULL DEFAULT 'fill-first'
    CONSTRAINT product_variant_account_fill_method_check
    CHECK (account_fill_method IN ('fill-first', 'round-robin'));

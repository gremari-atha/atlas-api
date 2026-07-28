ALTER TABLE master.email_accounts
    ADD COLUMN sync_cursor_updated_at TIMESTAMPTZ;

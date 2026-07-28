ALTER TABLE master.email_accounts
    DROP COLUMN IF EXISTS sync_cursor_updated_at;

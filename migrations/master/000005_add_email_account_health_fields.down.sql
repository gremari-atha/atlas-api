DROP INDEX IF EXISTS master.idx_email_accounts_provider_subscription_id;
DROP INDEX IF EXISTS master.idx_email_accounts_provider_status_expiry;
DROP INDEX IF EXISTS master.idx_email_accounts_normalized_email_provider_status;

ALTER TABLE master.email_accounts
    DROP COLUMN IF EXISTS last_webhook_at,
    DROP COLUMN IF EXISTS last_health_check_at,
    DROP COLUMN IF EXISTS webhook_expires_at,
    DROP COLUMN IF EXISTS sync_cursor,
    DROP COLUMN IF EXISTS provider_user_id,
    DROP COLUMN IF EXISTS provider_subscription_id;

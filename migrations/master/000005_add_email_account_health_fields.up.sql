ALTER TABLE master.email_accounts
    ADD COLUMN provider_subscription_id TEXT,
    ADD COLUMN provider_user_id TEXT,
    ADD COLUMN sync_cursor TEXT,
    ADD COLUMN webhook_expires_at TIMESTAMPTZ,
    ADD COLUMN last_health_check_at TIMESTAMPTZ,
    ADD COLUMN last_webhook_at TIMESTAMPTZ;

DO $$
DECLARE
    account RECORD;
    parsed_credentials JSONB;
    candidate TEXT;
BEGIN
    FOR account IN
        SELECT id, provider, credentials
        FROM master.email_accounts
        WHERE LOWER(provider) IN ('gmail', 'outlook')
          AND NULLIF(BTRIM(credentials), '') IS NOT NULL
    LOOP
        BEGIN
            parsed_credentials := account.credentials::JSONB;
        EXCEPTION WHEN OTHERS THEN
            CONTINUE;
        END;

        IF JSONB_TYPEOF(parsed_credentials) <> 'object' THEN
            CONTINUE;
        END IF;

        IF LOWER(account.provider) = 'gmail' THEN
            candidate := COALESCE(
                NULLIF(parsed_credentials->>'sync_cursor', ''),
                NULLIF(parsed_credentials->>'last_history_id', ''),
                NULLIF(parsed_credentials->>'history_id', ''),
                NULLIF(parsed_credentials->>'historyId', '')
            );

            UPDATE master.email_accounts
            SET sync_cursor = candidate
            WHERE id = account.id AND candidate IS NOT NULL;
        ELSE
            candidate := COALESCE(
                NULLIF(parsed_credentials->>'provider_subscription_id', ''),
                NULLIF(parsed_credentials->>'subscription_id', ''),
                NULLIF(parsed_credentials->>'subscriptionId', '')
            );

            UPDATE master.email_accounts
            SET provider_subscription_id = candidate
            WHERE id = account.id
              AND candidate IS NOT NULL
              AND NOT EXISTS (
                  SELECT 1
                  FROM master.email_accounts existing
                  WHERE existing.id <> account.id
                    AND existing.provider_subscription_id = candidate
              );

            candidate := COALESCE(
                NULLIF(parsed_credentials->>'provider_user_id', ''),
                NULLIF(parsed_credentials->>'microsoft_user_id', ''),
                NULLIF(parsed_credentials->>'user_id', ''),
                NULLIF(parsed_credentials->>'userId', ''),
                NULLIF(parsed_credentials->>'outlook_user_id', '')
            );

            UPDATE master.email_accounts
            SET provider_user_id = candidate
            WHERE id = account.id AND candidate IS NOT NULL;
        END IF;
    END LOOP;
END $$;

CREATE INDEX idx_email_accounts_provider_status_expiry
    ON master.email_accounts(provider, status, webhook_expires_at)
    WHERE webhook_expires_at IS NOT NULL;

CREATE INDEX idx_email_accounts_normalized_email_provider_status
    ON master.email_accounts(LOWER(email), LOWER(provider), status);

CREATE UNIQUE INDEX idx_email_accounts_provider_subscription_id
    ON master.email_accounts(provider_subscription_id)
    WHERE provider_subscription_id IS NOT NULL
      AND provider_subscription_id <> '';

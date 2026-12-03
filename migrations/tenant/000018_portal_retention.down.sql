DROP INDEX IF EXISTS portal_checkout_config_dependency;
DROP INDEX IF EXISTS portal_access_elapsed;
DROP INDEX IF EXISTS portal_hotp_expired_ciphertext;
DROP TRIGGER IF EXISTS portal_checkout_anchor ON portal_checkout;
DROP FUNCTION IF EXISTS portal_checkout_retention_anchor();

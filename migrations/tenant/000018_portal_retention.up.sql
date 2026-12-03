-- Calendar-year bounds are UTC regardless of the session's local/DST timezone.
CREATE FUNCTION portal_checkout_retention_anchor() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.purge_after := ((COALESCE(NEW.transaction_created_at, NEW.created_at) AT TIME ZONE 'UTC') + INTERVAL '1 year') AT TIME ZONE 'UTC';
    RETURN NEW;
END;
$$;
CREATE TRIGGER portal_checkout_anchor BEFORE INSERT OR UPDATE OF transaction_created_at,created_at
ON portal_checkout FOR EACH ROW EXECUTE FUNCTION portal_checkout_retention_anchor();

CREATE INDEX portal_hotp_expired_ciphertext ON portal_hotp_operation(expires_at,checkout_id,operation_id) WHERE code_encrypted<>'';
CREATE INDEX portal_access_elapsed ON portal_access(access_expires_at,checkout_id) WHERE access_expires_at IS NOT NULL;
CREATE INDEX portal_checkout_config_dependency ON portal_checkout(notipay_scope_id,payment_config_id);

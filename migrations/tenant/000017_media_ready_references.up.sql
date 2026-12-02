-- A retiring image must not acquire a reference between marking deleting and
-- removing its file. FOR SHARE conflicts with that state update, unlike the
-- foreign key's key-share lock, and protects all logo/listing/guide writers.
CREATE FUNCTION media_reference_ready() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
DECLARE
    asset_id UUID := (to_jsonb(NEW)->>TG_ARGV[0])::UUID;
BEGIN
    IF asset_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM media_asset WHERE id=asset_id AND state='ready' FOR SHARE
    ) THEN
        RAISE EXCEPTION 'media reference requires ready tenant image' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER portal_logo_ready BEFORE INSERT OR UPDATE OF logo_media_id ON portal_config
    FOR EACH ROW EXECUTE FUNCTION media_reference_ready('logo_media_id');
CREATE TRIGGER portal_listing_image_ready BEFORE INSERT OR UPDATE OF image_media_id ON platform_product_portal
    FOR EACH ROW EXECUTE FUNCTION media_reference_ready('image_media_id');
CREATE TRIGGER portal_step_image_ready BEFORE INSERT OR UPDATE OF image_media_id ON portal_login_step
    FOR EACH ROW EXECUTE FUNCTION media_reference_ready('image_media_id');

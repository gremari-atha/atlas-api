ALTER TABLE email_subject
DROP CONSTRAINT IF EXISTS email_subject_event_context_required;

ALTER TABLE email_subject
ADD CONSTRAINT email_subject_event_context_required
CHECK (
  UPPER(BTRIM(extract_method)) NOT IN ('RAW', 'OTP_EXTRACT', 'NETFLIX_URL_EXTRACT', 'CLAUDE_MAGIC_LINK')
  OR (
    context IS NOT NULL
    AND BTRIM(context) <> ''
    AND BTRIM(context) ~ '^[A-Za-z0-9_-]+$'
  )
) NOT VALID;

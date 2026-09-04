DO $$
BEGIN
    IF to_regclass('master.syslog_ts') IS NOT NULL THEN
        PERFORM remove_retention_policy('master.syslog_ts', if_exists => TRUE);
    END IF;
END
$$;

DROP TABLE IF EXISTS master.syslog_ts;

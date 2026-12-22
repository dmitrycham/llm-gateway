-- Lost: the log of key changes, and the quotas of keys. Revoked keys stay revoked.
-- DROP TABLE fires no triggers, so the append-only guard does not stop it. The table goes
-- first: its triggers depend on the function.
DROP TABLE gateway.key_events;
DROP FUNCTION gateway.reject_key_event_change();
ALTER TABLE gateway.api_keys
    DROP COLUMN quota_full_at,
    DROP COLUMN requests_per_minute;

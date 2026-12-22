-- A request quota per API key and the log of operator changes to keys (LGW-80).

-- The quota is a token bucket whose whole state is one timestamp: quota_full_at is when the
-- bucket is full again, NULL is a full one. requests_per_minute is both the size of the
-- bucket and what it regains in a minute; NULL is the gateway's default
-- (GATEWAY_KEY_REQUESTS_PER_MINUTE). Columns without a default rewrite no rows.
ALTER TABLE gateway.api_keys
    ADD COLUMN requests_per_minute integer
        CONSTRAINT api_keys_requests_per_minute_check CHECK (requests_per_minute BETWEEN 1 AND 100000),
    ADD COLUMN quota_full_at timestamptz;

-- One row per change that an operator makes with `gateway key`. Not in gateway.audit_events:
-- its columns describe a model call. It never holds a key or its hash, and not who ran the
-- command: the gateway does not know that.
CREATE TABLE gateway.key_events (
    id                  uuid PRIMARY KEY,
    workspace_id        uuid NOT NULL,
    application_id      uuid NOT NULL REFERENCES gateway.applications (id),
    key_id              uuid NOT NULL REFERENCES gateway.api_keys (id),
    action              text NOT NULL CHECK (action IN ('key_revoked', 'key_quota_set')),
    -- The new quota of a key_quota_set; NULL there means "back to the default".
    requests_per_minute integer,
    created_at          timestamptz NOT NULL DEFAULT now(),
    CHECK (action = 'key_quota_set' OR requests_per_minute IS NULL)
);

-- They back the foreign keys. A key or an application with events can never be deleted, as
-- with gateway.audit_events: it is revoked or disabled instead.
CREATE INDEX key_events_key_id_idx ON gateway.key_events (key_id);
CREATE INDEX key_events_application_id_idx ON gateway.key_events (application_id);

-- Append-only, as gateway.audit_events (000004, with the limits described there): the
-- service can only add and read rows, and the triggers also stop the owner.
REVOKE UPDATE, DELETE, TRUNCATE ON gateway.key_events FROM gateway_service;

-- Its own function: the message of gateway.reject_audit_change names the other table.
CREATE FUNCTION gateway.reject_key_event_change() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'gateway.key_events is append-only: % is not allowed', TG_OP
        USING ERRCODE = 'restrict_violation';
END;
$$;

CREATE TRIGGER key_events_no_update_delete
    BEFORE UPDATE OR DELETE ON gateway.key_events
    FOR EACH STATEMENT EXECUTE FUNCTION gateway.reject_key_event_change();

CREATE TRIGGER key_events_no_truncate
    BEFORE TRUNCATE ON gateway.key_events
    FOR EACH STATEMENT EXECUTE FUNCTION gateway.reject_key_event_change();

-- Append-only audit log of routing decisions and model calls (LGW-31). Separate from
-- gateway.llm_usage_events, which budget reservation and settlement will update
-- (ADR-003, ADR-009); nothing changes a row here once it is written.

-- No message text, only a hash (spec §9.3). local_only, prompt_version and the retrieved
-- chunk IDs come with the features that produce them. application_id is NULL for
-- internal calls, as in llm_usage_events.
CREATE TABLE gateway.audit_events (
    id             uuid PRIMARY KEY,
    workspace_id   uuid NOT NULL,
    application_id uuid REFERENCES gateway.applications (id),
    request_id     text NOT NULL,
    operation      text NOT NULL,
    -- The route decision: the alias the client asked for and where it went.
    model_alias    text NOT NULL,
    locality       text NOT NULL CHECK (locality IN ('local', 'cloud')),
    provider       text NOT NULL,
    model          text NOT NULL,
    -- NULL for a blocked request: it made no provider attempt.
    attempt        smallint CHECK (attempt >= 1),
    -- The application's policy, recorded even where it does not apply (a local model).
    pii_mode       text NOT NULL CHECK (pii_mode IN ('off', 'redact', 'block')),
    outcome        text NOT NULL CHECK (outcome IN ('success', 'error', 'cancelled', 'blocked')),
    error_code     text,
    -- SHA-256 of the messages as sent to the provider, after redaction; NULL when
    -- nothing was sent (blocked).
    prompt_sha256  bytea CHECK (octet_length(prompt_sha256) = 32),
    created_at     timestamptz NOT NULL DEFAULT now(),
    CHECK ((outcome = 'success') = (error_code IS NULL)),
    CHECK ((outcome = 'blocked') = (attempt IS NULL)),
    CHECK ((outcome = 'blocked') = (prompt_sha256 IS NULL))
);

CREATE INDEX audit_events_workspace_created_idx
    ON gateway.audit_events (workspace_id, created_at);

CREATE INDEX audit_events_request_id_idx ON gateway.audit_events (request_id);

-- Backs the foreign key and per-application queries. An application with audit rows can
-- never be deleted (the rows cannot be changed or removed): it is disabled instead
-- (applications.disabled_at).
CREATE INDEX audit_events_application_id_idx ON gateway.audit_events (application_id);

-- The default privileges of 000001 grant UPDATE and DELETE: take them back, so the
-- service can only add and read rows.
REVOKE UPDATE, DELETE, TRUNCATE ON gateway.audit_events FROM gateway_service;

-- The trigger also stops the owner (migrator), which privileges cannot. Known limit: it
-- guards DML only. The owner can still get round it with DDL: drop or disable the
-- trigger, replace the function, rewrite rows with ALTER COLUMN ... TYPE ... USING, or
-- drop the table. A future backfill migration must disable the trigger on purpose.
-- Closing this needs a separate owner role or shipping the log elsewhere.
CREATE FUNCTION gateway.reject_audit_change() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'gateway.audit_events is append-only: % is not allowed', TG_OP
        USING ERRCODE = 'restrict_violation';
END;
$$;

-- Statement-level: a row-level trigger would not fire for an UPDATE or DELETE that
-- matches no rows, and TRUNCATE only has statement-level triggers.
CREATE TRIGGER audit_events_no_update_delete
    BEFORE UPDATE OR DELETE ON gateway.audit_events
    FOR EACH STATEMENT EXECUTE FUNCTION gateway.reject_audit_change();

CREATE TRIGGER audit_events_no_truncate
    BEFORE TRUNCATE ON gateway.audit_events
    FOR EACH STATEMENT EXECUTE FUNCTION gateway.reject_audit_change();

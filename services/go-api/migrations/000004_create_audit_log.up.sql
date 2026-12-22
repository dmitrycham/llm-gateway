-- Append-only log of what administrators do (spec §8.1, FR-02). IDs only: never an email, a
-- title, a file name or content. IDs are UUIDv7 made by the Go API, so `id` has no default.

CREATE TABLE app.audit_log (
    id uuid PRIMARY KEY,
    -- No foreign keys: the log outlives the users and workspaces that it names.
    workspace_id uuid NOT NULL,
    -- NULL for a command of an operator (create-admin).
    actor_user_id uuid,
    action text NOT NULL CHECK (action ~ '^[a-z_]+\.[a-z_]+$'),
    target_type text NOT NULL CHECK (target_type ~ '^[a-z_]+$'),
    target_id uuid NOT NULL,
    -- NULL when there was no HTTP request.
    request_id uuid,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX audit_log_workspace_created_idx ON app.audit_log (workspace_id, created_at);

-- The default privileges of 000001 grant UPDATE and DELETE: take them back, so the
-- service can only add and read rows.
REVOKE UPDATE, DELETE, TRUNCATE ON app.audit_log FROM app_service;

-- The trigger also stops the owner (migrator), which privileges cannot. Known limit: it
-- guards DML only. The owner can still get round it with DDL: drop or disable the
-- trigger, replace the function, rewrite rows with ALTER COLUMN ... TYPE ... USING, or
-- drop the table. A future backfill migration must disable the trigger on purpose.
CREATE FUNCTION app.reject_audit_change() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'app.audit_log is append-only: % is not allowed', TG_OP
        USING ERRCODE = 'restrict_violation';
END;
$$;

-- Statement-level: a row-level trigger would not fire for an UPDATE or DELETE that
-- matches no rows, and TRUNCATE only has statement-level triggers.
CREATE TRIGGER audit_log_no_update_delete
    BEFORE UPDATE OR DELETE ON app.audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION app.reject_audit_change();

CREATE TRIGGER audit_log_no_truncate
    BEFORE TRUNCATE ON app.audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION app.reject_audit_change();

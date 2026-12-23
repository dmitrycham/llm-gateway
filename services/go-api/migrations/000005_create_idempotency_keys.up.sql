-- Idempotency keys of the admin API (spec §7.5): one row per workspace and key. It holds hashes,
-- a state, IDs and fixed words, never the key, a title, a file name or content. The questions of
-- the widget have their own columns in app.chat_messages.

CREATE TABLE app.idempotency_keys (
    -- The scope of the key. The rows go with the workspace.
    workspace_id uuid NOT NULL REFERENCES app.workspaces (id) ON DELETE CASCADE,
    -- sha256(workspace_id || key). The key itself is never stored.
    key_hash bytea NOT NULL CHECK (octet_length(key_hash) = 32),
    request_hash bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    state text NOT NULL CHECK (state IN ('in_progress', 'completed', 'failed_retryable', 'failed_final')),
    -- The run that holds the key, and until when.
    lease_token uuid,
    locked_until timestamptz,
    -- The answer that a retry gets again.
    response_status smallint,
    response jsonb CHECK (jsonb_typeof(response) = 'object'),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, key_hash),
    CONSTRAINT idempotency_keys_lease_columns CHECK (
        num_nonnulls(lease_token, locked_until) = CASE state WHEN 'in_progress' THEN 2 ELSE 0 END
    ),
    CONSTRAINT idempotency_keys_response_columns CHECK (
        num_nonnulls(response_status, response)
            = CASE WHEN state IN ('completed', 'failed_final') THEN 2 ELSE 0 END
    )
);

-- For the removal of expired keys.
CREATE INDEX idempotency_keys_expires_idx ON app.idempotency_keys (expires_at);

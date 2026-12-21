-- The widget tables (spec §8.1): workspaces, sites, guest sessions and chat messages.
-- IDs are UUIDv7 made by the Go API, so `id` has no default. app_service gets its row access
-- from the default privileges of 000001.

CREATE TABLE app.workspaces (
    id uuid PRIMARY KEY,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
    created_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz
);

CREATE TABLE app.sites (
    id uuid PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES app.workspaces (id),
    -- Public: the widget sends it. The pattern is the one of public.yaml (SiteKey).
    site_key text NOT NULL UNIQUE CHECK (site_key ~ '^[a-z0-9][a-z0-9-]{2,62}$'),
    allowed_origins text[] NOT NULL DEFAULT '{}',
    -- {"max_messages": n}: questions per session. A missing or invalid value means the
    -- default of the Go API.
    session_limits jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(session_limits) = 'object'),
    created_at timestamptz NOT NULL DEFAULT now(),
    -- For the composite foreign key below.
    UNIQUE (id, workspace_id)
);

CREATE TABLE app.visitor_sessions (
    id uuid PRIMARY KEY,
    workspace_id uuid NOT NULL,
    site_id uuid NOT NULL,
    -- SHA-256 of the session token. The token itself is never stored.
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    ip_hash bytea,
    -- Questions asked in the session. A repeated question (same idempotency key) counts once.
    message_count integer NOT NULL DEFAULT 0 CHECK (message_count >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL CHECK (expires_at > created_at),
    -- A session always has the workspace of its site.
    FOREIGN KEY (site_id, workspace_id) REFERENCES app.sites (id, workspace_id),
    UNIQUE (id, workspace_id)
);

CREATE TABLE app.chat_messages (
    -- The message_id of the API.
    id uuid PRIMARY KEY,
    session_id uuid NOT NULL,
    workspace_id uuid NOT NULL,
    role text NOT NULL CHECK (role IN ('user', 'assistant')),
    -- The question or the answer.
    content text NOT NULL,
    status text NOT NULL CHECK (status IN ('accepted', 'completed', 'failed')),
    -- The question that an answer belongs to. UNIQUE: a question has at most one answer.
    reply_to uuid UNIQUE REFERENCES app.chat_messages (id),
    -- Idempotency of a question (ADR-009): sha256(session_id || key), and the hash of the
    -- canonical JSON body.
    idem_key_hash bytea CHECK (octet_length(idem_key_hash) = 32),
    request_hash bytea CHECK (octet_length(request_hash) = 32),
    -- A run of this question is live until then.
    locked_until timestamptz,
    -- Why a question failed: code and HTTP status of the answer, and whether a retry with the
    -- same key can succeed.
    error_code text,
    error_retryable boolean,
    error_status smallint,
    grounding text CHECK (grounding IN ('cited', 'uncited', 'no_answer')),
    -- The cited sources as they were when the answer was generated (FR-04).
    sources jsonb CHECK (jsonb_typeof(sources) = 'array'),
    model_provider text,
    model_name text,
    -- The request that created the row.
    request_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (session_id, workspace_id)
        REFERENCES app.visitor_sessions (id, workspace_id) ON DELETE CASCADE,
    UNIQUE (session_id, idem_key_hash),
    CONSTRAINT chat_messages_role_columns CHECK (
        CASE role
            WHEN 'user' THEN
                idem_key_hash IS NOT NULL
                AND request_hash IS NOT NULL
                AND num_nonnulls(reply_to, grounding, sources, model_provider, model_name) = 0
            WHEN 'assistant' THEN
                status = 'completed'
                AND num_nulls(reply_to, grounding, sources, model_provider, model_name) = 0
                AND num_nonnulls(idem_key_hash, request_hash, locked_until) = 0
            ELSE false
        END
    ),
    -- The error columns are set exactly when the question failed.
    CONSTRAINT chat_messages_error_columns CHECK (
        num_nonnulls(error_code, error_retryable, error_status)
            = CASE status WHEN 'failed' THEN 3 ELSE 0 END
    )
);

-- The history of a session, oldest first.
CREATE INDEX chat_messages_history_idx ON app.chat_messages (session_id, created_at, id);

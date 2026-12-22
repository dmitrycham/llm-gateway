-- Administrators (spec §8.1): users, their workspaces and their login sessions.
-- IDs are UUIDv7 made by the Go API, so `id` has no default. app_service gets its row access
-- from the default privileges of 000001.

CREATE TABLE app.users (
    id uuid PRIMARY KEY,
    -- Printable ASCII in lowercase, normalized by the Go API, so UNIQUE ignores the letter case.
    email text NOT NULL UNIQUE CHECK (email ~ '^[!-~]{3,254}$' AND email = lower(email)),
    password_hash text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    disabled_at timestamptz
);

CREATE TABLE app.workspace_members (
    workspace_id uuid NOT NULL REFERENCES app.workspaces (id),
    user_id uuid NOT NULL REFERENCES app.users (id) ON DELETE CASCADE,
    role text NOT NULL CHECK (role IN ('owner', 'editor')),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, user_id)
);

CREATE INDEX workspace_members_user_idx ON app.workspace_members (user_id);

CREATE TABLE app.admin_sessions (
    id uuid PRIMARY KEY,
    user_id uuid NOT NULL REFERENCES app.users (id) ON DELETE CASCADE,
    -- SHA-256 of the cookie value. The CSRF token is derived from that value, so it is not stored.
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL CHECK (expires_at > created_at)
);

CREATE INDEX admin_sessions_user_idx ON app.admin_sessions (user_id);

-- Application API keys and one usage row per provider attempt (spec §8.1, ADR-013).
-- Grants come from the default privileges of 000001: gateway_service only.

-- Minimal for now: data_policy, allowed_providers, model_aliases and quotas come with the
-- features that read them. No foreign key to app.workspaces: gateway_service sees only
-- gateway.* (spec §8.4).
CREATE TABLE gateway.applications (
    id           uuid PRIMARY KEY,
    workspace_id uuid NOT NULL,
    name         text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    disabled_at  timestamptz
);

-- Only the SHA-256 of a key is stored, never the key itself. key_prefix is the
-- non-secret start of the key, so an operator can tell keys apart.
CREATE TABLE gateway.api_keys (
    id             uuid PRIMARY KEY,
    application_id uuid NOT NULL REFERENCES gateway.applications (id),
    key_prefix     text NOT NULL,
    key_hash       bytea NOT NULL UNIQUE CHECK (octet_length(key_hash) = 32),
    created_at     timestamptz NOT NULL DEFAULT now(),
    last_used_at   timestamptz,
    revoked_at     timestamptz
);

CREATE INDEX api_keys_application_id_idx ON gateway.api_keys (application_id);

-- A subset of the spec columns: tokens, cost and price_id come with budgets (spec §6.3).
-- application_id is NULL for internal calls (Python has no application). model is the
-- provider's model name, so it pairs with model_prices (provider, model) later.
CREATE TABLE gateway.llm_usage_events (
    id             uuid PRIMARY KEY,
    workspace_id   uuid NOT NULL,
    application_id uuid REFERENCES gateway.applications (id),
    request_id     text NOT NULL,
    operation      text NOT NULL,
    provider       text NOT NULL,
    model          text NOT NULL,
    attempt        smallint NOT NULL CHECK (attempt >= 1),
    latency_ms     integer NOT NULL CHECK (latency_ms >= 0),
    outcome        text NOT NULL CHECK (outcome IN ('success', 'error', 'cancelled')),
    error_code     text,
    created_at     timestamptz NOT NULL DEFAULT now(),
    -- Every failed or cancelled attempt names its error; a successful one has none.
    CHECK ((outcome = 'success') = (error_code IS NULL))
);

CREATE INDEX llm_usage_events_workspace_created_idx
    ON gateway.llm_usage_events (workspace_id, created_at);

-- Backs the foreign key: without it, deleting an application scans the whole table.
CREATE INDEX llm_usage_events_application_id_idx
    ON gateway.llm_usage_events (application_id);

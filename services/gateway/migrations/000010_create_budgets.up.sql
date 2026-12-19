-- Budgets with atomic reservations (LGW-59, spec §6.4, §8.1, ADR-003). Grants come from
-- the default privileges of 000001.
--
-- Every attempt on a cloud model reserves its worst-case cost in the period of its scope
-- before the provider call, and settles it in the transaction that writes its usage row.
-- The reservation is a guarded UPDATE of the period row, so concurrent reservations of one
-- period never exceed its limits. A reservation that never settles (a killed request)
-- expires, and the reaper charges its reserved amount.
--
-- Scopes: workspace (monthly) and indexing (monthly, embed_document). site (daily) is in
-- the CHECKs, but nothing reserves it yet: site budgets come with their own ticket.

-- Limits per scope, set by `gateway budget set`. A new period copies them; a scope without
-- a row gets the gateway's defaults (GATEWAY_BUDGET_*).
CREATE TABLE gateway.budget_limits (
    scope_type   text NOT NULL CHECK (scope_type IN ('workspace', 'site', 'indexing')),
    scope_id     uuid NOT NULL,
    limit_usd    numeric(20, 9) CHECK (limit_usd >= 0),
    limit_tokens bigint CHECK (limit_tokens >= 0),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (scope_type, scope_id),
    -- A paid provider with neither limit is a configuration error (spec §6.4).
    CHECK (limit_usd IS NOT NULL OR limit_tokens IS NOT NULL)
);

-- One row per scope and period. spent may exceed the limit (a charged reserved amount is
-- never refunded), so there is no CHECK against it.
CREATE TABLE gateway.budget_periods (
    id              uuid PRIMARY KEY,
    scope_type      text NOT NULL CHECK (scope_type IN ('workspace', 'site', 'indexing')),
    scope_id        uuid NOT NULL,
    -- UTC: the first day of the month (workspace, indexing) or the day (site).
    period_start    date NOT NULL,
    limit_usd       numeric(20, 9) CHECK (limit_usd >= 0),
    limit_tokens    bigint CHECK (limit_tokens >= 0),
    reserved_usd    numeric(20, 9) NOT NULL DEFAULT 0,
    spent_usd       numeric(20, 9) NOT NULL DEFAULT 0,
    reserved_tokens bigint NOT NULL DEFAULT 0,
    spent_tokens    bigint NOT NULL DEFAULT 0,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (scope_type, scope_id, period_start),
    CHECK (reserved_usd >= 0 AND spent_usd >= 0 AND reserved_tokens >= 0 AND spent_tokens >= 0),
    CHECK (limit_usd IS NOT NULL OR limit_tokens IS NOT NULL)
);

-- One row per attempt that reserved and has not settled yet.
CREATE TABLE gateway.budget_reservations (
    id               uuid PRIMARY KEY,
    budget_period_id uuid NOT NULL REFERENCES gateway.budget_periods (id),
    -- What the reaper needs to write the usage row of an attempt that never settled.
    workspace_id     uuid NOT NULL,
    application_id   uuid REFERENCES gateway.applications (id),
    request_id       text NOT NULL,
    operation        text NOT NULL,
    provider         text NOT NULL,
    model            text NOT NULL,
    attempt          smallint NOT NULL CHECK (attempt >= 1),
    price_id         uuid REFERENCES gateway.model_prices (id),
    input_tokens     bigint NOT NULL CHECK (input_tokens >= 0),   -- the estimate
    output_tokens    bigint NOT NULL CHECK (output_tokens >= 0),  -- max output tokens
    amount_tokens    bigint NOT NULL CHECK (amount_tokens >= 0),
    -- NULL when the model has no price: only the token limit applies (spec §6.4).
    amount_usd       numeric(20, 9) CHECK (amount_usd >= 0),
    created_at       timestamptz NOT NULL DEFAULT now(),
    expires_at       timestamptz NOT NULL
);

-- The reaper's scan.
CREATE INDEX budget_reservations_expires_at_idx ON gateway.budget_reservations (expires_at);
-- Backs the foreign key.
CREATE INDEX budget_reservations_budget_period_id_idx
    ON gateway.budget_reservations (budget_period_id);

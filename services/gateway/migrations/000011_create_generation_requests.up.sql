-- Generation results with a lease per idempotency key (LGW-60, ADR-009, spec §7.6, §8.1).
-- Grants come from the default privileges of 000001.
--
-- A keyed generate claims its row (processing, with a new lease_token) before the provider
-- call, and stores the outcome in the transaction that writes the attempt's usage row. Only
-- the holder of lease_token may store it (fencing). A retry with the same key and request
-- hash gets the stored outcome without a provider call.
--
-- result and client_metadata are json, not jsonb: jsonb rejects the escape \u0000, which is
-- valid in both, so an answer that is already paid for could fail to store. The gateway
-- never queries inside them.
CREATE TABLE gateway.generation_requests (
    workspace_id    uuid NOT NULL,
    idem_hash       bytea NOT NULL CHECK (octet_length(idem_hash) = 32),
    request_hash    bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    state           text NOT NULL CHECK (state IN ('processing', 'completed', 'failed')),
    -- Only a failure can be retryable: the next generate with the key takes it over.
    retryable       boolean NOT NULL DEFAULT false,
    lease_token     uuid,
    lease_until     timestamptz,
    attempts        integer NOT NULL CHECK (attempts >= 1),
    result          json,
    client_metadata json,
    error_code      text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    expires_at      timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, idem_hash),
    CHECK ((state = 'processing') = (lease_token IS NOT NULL)),
    CHECK ((state = 'processing') = (lease_until IS NOT NULL)),
    CHECK ((state = 'completed') = (result IS NOT NULL)),
    CHECK ((state = 'failed') = (error_code IS NOT NULL)),
    CHECK (state = 'completed' OR client_metadata IS NULL),
    CHECK (state = 'failed' OR NOT retryable)
);

-- The cleanup's scan.
CREATE INDEX generation_requests_expires_at_idx ON gateway.generation_requests (expires_at);

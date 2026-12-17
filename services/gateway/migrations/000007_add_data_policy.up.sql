-- Data policy of each application (LGW-58, spec §6.5, §8.1).
--
-- data_policy local_only keeps every request of the application on local models: no
-- cloud model is called, not even as a fallback. allowed_providers limits the providers
-- by name; NULL means every provider. Existing applications get the defaults,
-- cloud_allowed and NULL, so they keep today's behaviour. A constant default rewrites no
-- rows in PostgreSQL 18.
--
-- The provider names are those of catalog.PolicyProviders: the spec's three providers
-- and the mock (development and tests).
ALTER TABLE gateway.applications
    ADD COLUMN data_policy text NOT NULL DEFAULT 'cloud_allowed'
        CONSTRAINT applications_data_policy_check
        CHECK (data_policy IN ('cloud_allowed', 'local_only')),
    ADD COLUMN allowed_providers text[]
        CONSTRAINT applications_allowed_providers_check
        CHECK (allowed_providers IS NULL OR (
            array_ndims(allowed_providers) = 1
            AND cardinality(allowed_providers) > 0
            AND array_position(allowed_providers, NULL) IS NULL
            AND allowed_providers <@ ARRAY['anthropic', 'ollama', 'openai', 'mock']::text[]));

-- The data policy in force for each attempt or blocked request: true for local_only.
-- NULL for rows written before this migration. The append-only triggers of
-- gateway.audit_events fire on UPDATE, DELETE and TRUNCATE only, and a column without a
-- default rewrites no row, so adding it is allowed.
ALTER TABLE gateway.audit_events
    ADD COLUMN local_only boolean;

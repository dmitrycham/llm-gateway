-- Token counts of every provider attempt (LGW-56). Cost and price_id come with budgets
-- (LGW-59).
--
-- The counts are what the provider reported. Zeros with usage_source 'unknown' mean "not
-- reported", never a count of zero (ADR-013); 'estimated' marks counts the gateway made up
-- itself (the mock). input_tokens excludes the cache tokens: the total input is
-- input_tokens + cache_write_tokens + cache_read_tokens (spec §6.3), because the provider
-- bills the three at different prices.
--
-- Rows written before this migration get the defaults: zeros and 'unknown'. A constant
-- default rewrites no rows in PostgreSQL 18, and DDL fires no DML triggers.
ALTER TABLE gateway.llm_usage_events
    ADD COLUMN input_tokens integer NOT NULL DEFAULT 0
        CONSTRAINT llm_usage_events_input_tokens_check CHECK (input_tokens >= 0),
    ADD COLUMN output_tokens integer NOT NULL DEFAULT 0
        CONSTRAINT llm_usage_events_output_tokens_check CHECK (output_tokens >= 0),
    ADD COLUMN cache_write_tokens integer NOT NULL DEFAULT 0
        CONSTRAINT llm_usage_events_cache_write_tokens_check CHECK (cache_write_tokens >= 0),
    ADD COLUMN cache_read_tokens integer NOT NULL DEFAULT 0
        CONSTRAINT llm_usage_events_cache_read_tokens_check CHECK (cache_read_tokens >= 0),
    ADD COLUMN usage_source text NOT NULL DEFAULT 'unknown'
        CONSTRAINT llm_usage_events_usage_source_check
        CHECK (usage_source IN ('provider', 'estimated', 'unknown'));

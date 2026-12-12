-- Dropping a column drops its CHECK constraint too.
ALTER TABLE gateway.llm_usage_events
    DROP COLUMN usage_source,
    DROP COLUMN cache_read_tokens,
    DROP COLUMN cache_write_tokens,
    DROP COLUMN output_tokens,
    DROP COLUMN input_tokens;

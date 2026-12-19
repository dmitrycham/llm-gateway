-- The rows with outcome 'unknown' are lost: the old CHECK does not allow them. Only the
-- reservation reaper writes them, and no audit event references them.
DELETE FROM gateway.llm_usage_events WHERE outcome = 'unknown';
ALTER TABLE gateway.llm_usage_events DROP CONSTRAINT llm_usage_events_outcome_check;
ALTER TABLE gateway.llm_usage_events ADD CONSTRAINT llm_usage_events_outcome_check
    CHECK (outcome IN ('success', 'error', 'cancelled'));
-- Dropping a column drops its CHECK and its foreign key too.
ALTER TABLE gateway.llm_usage_events
    DROP COLUMN price_id,
    DROP COLUMN estimated_cost_usd;

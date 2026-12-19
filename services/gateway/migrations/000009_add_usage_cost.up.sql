-- The cost of every provider attempt and the price it was computed with (LGW-59, spec §6.3,
-- §6.4, §8.1).
--
-- estimated_cost_usd and price_id are NULL when the model has no price row (an unknown
-- price), and on every row written before this migration. A column without a default
-- rewrites no rows. No index on price_id, unlike the other foreign key of 000002: price
-- rows are never deleted, so nothing looks usage rows up by it.
ALTER TABLE gateway.llm_usage_events
    ADD COLUMN estimated_cost_usd numeric(20, 9)
        CONSTRAINT llm_usage_events_estimated_cost_usd_check CHECK (estimated_cost_usd >= 0),
    ADD COLUMN price_id uuid REFERENCES gateway.model_prices (id);

-- outcome 'unknown' is an attempt that the reservation reaper settled: its request ended
-- without recording it (spec §6.4 step 5). llm_usage_events_outcome_check is the name
-- PostgreSQL gave the inline column CHECK of 000002 (<table>_<column>_check).
ALTER TABLE gateway.llm_usage_events DROP CONSTRAINT llm_usage_events_outcome_check;
ALTER TABLE gateway.llm_usage_events ADD CONSTRAINT llm_usage_events_outcome_check
    CHECK (outcome IN ('success', 'error', 'cancelled', 'unknown'));

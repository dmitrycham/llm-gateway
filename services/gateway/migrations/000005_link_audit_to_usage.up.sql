-- Link each audit event to the usage row of its provider attempt (LGW-48). request_id
-- comes from the client's X-Request-ID, so two requests can share it, together with
-- attempt; only a direct key pairs the rows for sure. store.RecordAttempt writes both
-- rows in one transaction and fills it in. A blocked request has no usage row: NULL.

-- Lock the tables in the order store.RecordAttempt writes them: usage row first, then
-- audit row. ADD COLUMN ... REFERENCES alone would lock audit_events first and then
-- llm_usage_events, and deadlock with an attempt being recorded meanwhile. The file runs
-- as one implicit transaction (golang-migrate, multi-statement mode off), so the lock is
-- held to the end.
LOCK TABLE gateway.llm_usage_events IN SHARE ROW EXCLUSIVE MODE;

-- ADD COLUMN without a default rewrites no rows, and DDL fires no DML triggers, so the
-- append-only trigger of 000004 stays enabled.
--
-- Known consequence: a usage row that an audit row references can never be deleted (the
-- audit row cannot change). Budget settlement only updates usage rows; a future
-- retention job for gateway.llm_usage_events must take this into account.
ALTER TABLE gateway.audit_events
    ADD COLUMN usage_event_id uuid REFERENCES gateway.llm_usage_events (id);

-- Backs the foreign key, and allows one audit event per usage row. NULLs (blocked
-- requests) do not conflict with each other.
CREATE UNIQUE INDEX audit_events_usage_event_id_idx
    ON gateway.audit_events (usage_event_id);

-- NOT VALID: rows written before this migration have NULL even when they are not
-- blocked. New rows are checked; the constraint is never validated, because the old rows
-- cannot be updated.
--
-- Deploy order: stop the gateway before this migration runs, and start the gateway
-- built with it afterwards (Compose: `docker compose stop gateway`, then `up`). An older
-- gateway still serving would write attempts without usage_event_id; this CHECK rejects
-- them, and RecordAttempt then rolls back the usage row as well.
ALTER TABLE gateway.audit_events
    ADD CONSTRAINT audit_events_usage_event_check
    CHECK ((outcome = 'blocked') = (usage_event_id IS NULL)) NOT VALID;

-- DDL only: the append-only triggers guard UPDATE, DELETE and TRUNCATE, not ALTER TABLE.
ALTER TABLE gateway.audit_events DROP CONSTRAINT audit_events_usage_event_check;
DROP INDEX gateway.audit_events_usage_event_id_idx;
ALTER TABLE gateway.audit_events DROP COLUMN usage_event_id;

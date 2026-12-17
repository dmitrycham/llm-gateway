-- Dropping a column drops its CHECK constraint too.
ALTER TABLE gateway.audit_events DROP COLUMN local_only;
ALTER TABLE gateway.applications
    DROP COLUMN allowed_providers,
    DROP COLUMN data_policy;

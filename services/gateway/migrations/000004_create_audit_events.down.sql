-- DROP TABLE fires no row or statement triggers, so the append-only guard does not
-- stop it. The table goes first: its triggers depend on the function.
DROP TABLE gateway.audit_events;
DROP FUNCTION gateway.reject_audit_change();

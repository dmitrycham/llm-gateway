-- DROP TABLE fires no row or statement triggers, so the append-only guard does not
-- stop it. The table goes first: its triggers depend on the function.
DROP TABLE app.audit_log;
DROP FUNCTION app.reject_audit_change();

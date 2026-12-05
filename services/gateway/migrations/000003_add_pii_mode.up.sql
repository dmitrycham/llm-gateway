-- Personal-data policy for cloud models (LGW-30, ADR-016).

-- The default is redact, so an application created without a choice never sends the
-- detected values to a cloud provider. Existing rows get the default too.
ALTER TABLE gateway.applications
    ADD COLUMN pii_mode text NOT NULL DEFAULT 'redact'
        CHECK (pii_mode IN ('off', 'redact', 'block'));

-- Counts of replaced values by type, never the values: {"email": 2, "card": 1}.
-- NULL means redaction did not apply (a local model or pii_mode off); {} means it
-- applied and found nothing.
ALTER TABLE gateway.llm_usage_events
    ADD COLUMN pii_redactions jsonb
        CHECK (pii_redactions IS NULL OR jsonb_typeof(pii_redactions) = 'object');

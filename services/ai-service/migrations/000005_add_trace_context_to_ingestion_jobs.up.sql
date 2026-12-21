-- The context of the transaction that created the job (ADR-011): the worker starts its spans
-- from traceparent and logs request_id, so an indexing run joins the upload's trace. NULL for
-- jobs from before this migration. No CHECK: the reader tolerates every value.
ALTER TABLE ai.ingestion_jobs
    ADD COLUMN traceparent text,
    ADD COLUMN request_id  text;

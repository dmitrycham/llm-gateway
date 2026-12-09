-- The indexing queue (ADR-002, spec §8.3): a job row is inserted in the same transaction
-- as its document version, so a committed version always has a job and a rolled-back one
-- never does. Workers claim jobs with FOR UPDATE SKIP LOCKED under a lease, and every
-- status change is fenced by the claim's lease_token. The queue code is
-- ai_service.queue.
--
-- Not under RLS (spec §8.5): a worker claims the next job of any workspace, then sets
-- app.workspace_id from the job before it touches the search tables. Grants come from the
-- default privileges of 000001.
CREATE TABLE ai.ingestion_jobs (
    id            uuid PRIMARY KEY,
    workspace_id  uuid NOT NULL,
    document_id   uuid NOT NULL,
    version_id    uuid NOT NULL,
    -- embed_profile (spec §8.2) and purge come with the features that create them.
    kind          text NOT NULL DEFAULT 'index' CHECK (kind IN ('index')),
    status        text NOT NULL DEFAULT 'queued'
        CHECK (status IN ('queued', 'processing', 'retry_wait', 'completed', 'failed', 'dead')),
    -- Counts claims: the claim increments it, so a job that crashes its worker every time
    -- still reaches max_attempts. No default for max_attempts: the queue code passes it.
    attempts      integer NOT NULL DEFAULT 0,
    max_attempts  integer NOT NULL CHECK (max_attempts >= 1),
    run_after     timestamptz NOT NULL DEFAULT now(),
    -- Diagnostics only: fencing uses lease_token (spec §8.3).
    locked_by     text,
    lease_token   uuid,
    locked_until  timestamptz,
    heartbeat_at  timestamptz,
    error_code    text,
    error_message text,
    created_at    timestamptz NOT NULL DEFAULT now(),
    finished_at   timestamptz,
    CHECK (attempts BETWEEN 0 AND max_attempts),
    -- A claimed job always has a lease that fencing and the reaper can check.
    CHECK (status <> 'processing' OR (lease_token IS NOT NULL AND locked_until IS NOT NULL)),
    CHECK ((status IN ('completed', 'failed', 'dead')) = (finished_at IS NOT NULL)),
    CHECK (status NOT IN ('failed', 'dead') OR error_code IS NOT NULL),
    -- The job's workspace and document are its version's own. Foreign key checks bypass
    -- RLS, so a worker without app.workspace_id can still write a job row.
    FOREIGN KEY (version_id, workspace_id) REFERENCES ai.document_versions (id, workspace_id),
    FOREIGN KEY (version_id, document_id) REFERENCES ai.document_versions (id, document_id)
);

-- The claim: the oldest job that is due (spec §8.3).
CREATE INDEX ingestion_jobs_claim_idx
    ON ai.ingestion_jobs (created_at)
    WHERE status IN ('queued', 'retry_wait');

-- The reaper: processing jobs whose lease has expired.
CREATE INDEX ingestion_jobs_lease_idx
    ON ai.ingestion_jobs (locked_until)
    WHERE status = 'processing';

-- Backs the foreign keys when a version is purged.
CREATE INDEX ingestion_jobs_version_id_idx ON ai.ingestion_jobs (version_id);

-- At most one active job per version and kind: two workers must never index the same
-- version at once. A failed version is retried by a new job (not a new upload, because
-- of UNIQUE (document_id, content_hash)), which this allows once the old job has ended.
CREATE UNIQUE INDEX ingestion_jobs_one_active_per_version_idx
    ON ai.ingestion_jobs (version_id, kind)
    WHERE status IN ('queued', 'processing', 'retry_wait');

-- Search tables of the ai schema (spec §8.1, §8.2) under Row-Level Security (ADR-008).
-- Grants come from the default privileges of 000001: ai_service and ai_worker only,
-- read-only on ai.embedding_profiles (below).
-- The queue (ai.ingestion_jobs), the profile migration state (ai.workspace_index_state)
-- and ai.outbox come with the features that need them. No foreign key to
-- app.workspaces: the ai roles see only ai.* (spec §8.4).

-- Global, not per workspace, so no RLS. id is a smallint because search queries and the
-- partial ANN indexes use it as a literal (spec §8.2).
CREATE TABLE ai.embedding_profiles (
    id                  smallint PRIMARY KEY,
    provider            text NOT NULL,
    model               text NOT NULL,
    -- pgvector's limit for the vector type.
    dimensions          integer NOT NULL CHECK (dimensions BETWEEN 1 AND 16000),
    version             text NOT NULL,
    distance            text NOT NULL DEFAULT 'cosine' CHECK (distance IN ('cosine')),
    -- Per profile: distance scales differ between models (ADR-007).
    relevance_threshold double precision NOT NULL,
    -- exact: no ANN index, fine for small data; ann: a per-profile HNSW index (ADR-007).
    search_mode         text NOT NULL DEFAULT 'exact' CHECK (search_mode IN ('exact', 'ann')),
    created_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider, model, version)
);

-- A profile is registered by a migration or an ops command as migrator (spec §8.2), not
-- by the services: a service bug must not change the index compatibility of every
-- workspace. The services only read it.
REVOKE INSERT, UPDATE, DELETE ON ai.embedding_profiles FROM ai_service, ai_worker;

-- fts_config is text from a fixed list, not regconfig: pg_upgrade refuses databases with
-- regconfig columns (it stores an object id), which would block an in-place major
-- upgrade of the CloudNativePG cluster. Another language needs a migration here and in
-- the ai.chunks.tsv expression.
CREATE TABLE ai.documents (
    id                uuid PRIMARY KEY,
    workspace_id      uuid NOT NULL,
    title             text NOT NULL,
    source_uri        text,
    active_version_id uuid,
    fts_config        text NOT NULL DEFAULT 'russian'
        CHECK (fts_config IN ('russian', 'english', 'simple')),
    created_at        timestamptz NOT NULL DEFAULT now(),
    deleted_at        timestamptz,
    -- Target of the composite foreign keys that keep workspace_id consistent below.
    UNIQUE (id, workspace_id)
);

CREATE TABLE ai.document_versions (
    id           uuid PRIMARY KEY,
    document_id  uuid NOT NULL,
    workspace_id uuid NOT NULL,
    version      integer NOT NULL CHECK (version >= 1),
    -- SHA-256 of the source file: re-uploading the same file is a duplicate.
    content_hash bytea NOT NULL CHECK (octet_length(content_hash) = 32),
    storage_path text NOT NULL,
    state        text NOT NULL DEFAULT 'pending'
        CHECK (state IN ('pending', 'indexing', 'indexed', 'superseded', 'failed')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (document_id, version),
    UNIQUE (document_id, content_hash),
    UNIQUE (id, workspace_id),
    -- Target of ai.documents' active-version key.
    UNIQUE (id, document_id),
    FOREIGN KEY (document_id, workspace_id) REFERENCES ai.documents (id, workspace_id)
);

-- The active version must be one of the document's own versions. Added here because the
-- two tables reference each other. A NULL active_version_id (nothing indexed yet) is
-- not checked (MATCH SIMPLE).
ALTER TABLE ai.documents
    ADD CONSTRAINT documents_active_version_fkey
    FOREIGN KEY (active_version_id, id) REFERENCES ai.document_versions (id, document_id);

-- Search joins on it (spec §8.2), and it backs the foreign key above.
CREATE INDEX documents_active_version_id_idx ON ai.documents (active_version_id);

-- fts_config is copied from the document when the chunk is written: a generated column
-- can read only its own row. tsv picks the configuration with a CASE of literals because
-- a generated column needs an immutable expression, and a text-to-regconfig cast is not
-- (it depends on search_path). Search builds the query with fts_config::regconfig.
CREATE TABLE ai.chunks (
    id           uuid PRIMARY KEY,
    version_id   uuid NOT NULL,
    workspace_id uuid NOT NULL,
    chunk_index  integer NOT NULL CHECK (chunk_index >= 0),
    content      text NOT NULL,
    token_count  integer NOT NULL CHECK (token_count >= 0),
    fts_config   text NOT NULL CHECK (fts_config IN ('russian', 'english', 'simple')),
    tsv          tsvector GENERATED ALWAYS AS (
        CASE fts_config
            WHEN 'russian' THEN to_tsvector('pg_catalog.russian', content)
            WHEN 'english' THEN to_tsvector('pg_catalog.english', content)
            WHEN 'simple' THEN to_tsvector('pg_catalog.simple', content)
        END
    ) STORED,
    metadata     jsonb NOT NULL DEFAULT '{}',
    UNIQUE (version_id, chunk_index),
    -- Target of ai.chunk_embeddings' key: the embedding's version and workspace are its
    -- chunk's own.
    UNIQUE (id, version_id, workspace_id),
    FOREIGN KEY (version_id, workspace_id) REFERENCES ai.document_versions (id, workspace_id)
);

CREATE INDEX chunks_tsv_idx ON ai.chunks USING gin (tsv);

-- embedding has no fixed dimension: each profile has its own, and an ANN index is a
-- per-profile partial index on embedding::vector(N), created CONCURRENTLY when the
-- profile switches to ann (spec §8.2). Exact search needs none. The schema does not
-- check the dimension against the profile: the writer must, and a search that casts to
-- vector(N) fails on a mismatch.
CREATE TABLE ai.chunk_embeddings (
    chunk_id     uuid NOT NULL,
    profile_id   smallint NOT NULL REFERENCES ai.embedding_profiles (id),
    workspace_id uuid NOT NULL,
    version_id   uuid NOT NULL,
    embedding    public.vector NOT NULL,
    PRIMARY KEY (chunk_id, profile_id),
    -- One key, not one per parent: version_id must be the chunk's own version, so a
    -- purge by version_id finds exactly that version's embeddings. The chunk's key
    -- already ties the version to the workspace.
    FOREIGN KEY (chunk_id, version_id, workspace_id)
        REFERENCES ai.chunks (id, version_id, workspace_id)
);

-- The exact-search filter (spec §8.2).
CREATE INDEX chunk_embeddings_workspace_profile_idx
    ON ai.chunk_embeddings (workspace_id, profile_id);
-- The purge of a superseded version deletes by it.
CREATE INDEX chunk_embeddings_version_id_idx ON ai.chunk_embeddings (version_id);

-- Row-Level Security as the second line of defence against a missing workspace filter
-- (ADR-008). FORCE applies it to the owner too. current_setting without missing_ok
-- raises when the setting was never made, and ''::uuid raises after it ended: a
-- query without the setting fails as soon as it checks a row, instead of returning
-- another workspace's rows. A query that reads no rows at all (an empty table) returns
-- nothing without an error; it has nothing to leak either.
ALTER TABLE ai.documents ENABLE ROW LEVEL SECURITY;
ALTER TABLE ai.documents FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ai.documents
    USING (workspace_id = current_setting('app.workspace_id')::uuid)
    WITH CHECK (workspace_id = current_setting('app.workspace_id')::uuid);

ALTER TABLE ai.document_versions ENABLE ROW LEVEL SECURITY;
ALTER TABLE ai.document_versions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ai.document_versions
    USING (workspace_id = current_setting('app.workspace_id')::uuid)
    WITH CHECK (workspace_id = current_setting('app.workspace_id')::uuid);

ALTER TABLE ai.chunks ENABLE ROW LEVEL SECURITY;
ALTER TABLE ai.chunks FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ai.chunks
    USING (workspace_id = current_setting('app.workspace_id')::uuid)
    WITH CHECK (workspace_id = current_setting('app.workspace_id')::uuid);

ALTER TABLE ai.chunk_embeddings ENABLE ROW LEVEL SECURITY;
ALTER TABLE ai.chunk_embeddings FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ai.chunk_embeddings
    USING (workspace_id = current_setting('app.workspace_id')::uuid)
    WITH CHECK (workspace_id = current_setting('app.workspace_id')::uuid);

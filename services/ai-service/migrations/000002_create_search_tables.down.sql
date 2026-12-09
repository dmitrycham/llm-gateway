-- Reverse foreign-key order. Policies and indexes go with their tables.
DROP TABLE ai.chunk_embeddings;
DROP TABLE ai.chunks;
-- ai.documents and ai.document_versions reference each other.
ALTER TABLE ai.documents DROP CONSTRAINT documents_active_version_fkey;
DROP TABLE ai.document_versions;
DROP TABLE ai.documents;
DROP TABLE ai.embedding_profiles;

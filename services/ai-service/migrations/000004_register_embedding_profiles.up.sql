-- The embedding profiles of the gateway's two providers (spec §8.2). The models and the
-- dimensions are the gateway's defaults (GATEWAY_EMBEDDING_MODEL and
-- GATEWAY_EMBEDDING_DIMENSIONS); another model or dimension needs a profile of its own.
-- The worker finds its profile by provider and compares every gateway answer with it.
--
-- relevance_threshold is NOT NULL, and nothing reads it yet: 0 is a placeholder. The
-- search task measures the real value for each model and sets it.
INSERT INTO ai.embedding_profiles
    (id, provider, model, dimensions, version, relevance_threshold)
VALUES
    (1, 'mock', 'embed', 768, '1', 0),
    (2, 'ollama', 'nomic-embed-text', 768, '1', 0);

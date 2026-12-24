-- tsv is built from the content with spaces instead of `/` and `:`. The parser of PostgreSQL can
-- make one token of words that these signs join (it reads them as a file path or a URL), so tsv
-- of `P-409/P-410` did not have `P-410`, and a search for that code missed the chunk (ADR-007).
--
-- The query of the full-text channel (search_codes in answering/store.py) must use the same
-- translate: change both together.
--
-- SET EXPRESSION exists since PostgreSQL 17. It computes tsv of all chunks again and rebuilds
-- its index: the table is rewritten under an ACCESS EXCLUSIVE lock, so searches and indexing
-- wait. That is fine for the small data of today (1.3 s for 5000 chunks in a trial).
--
-- The CASE of literals is the one of 000002, where its reason is.
ALTER TABLE ai.chunks ALTER COLUMN tsv SET EXPRESSION AS (
    CASE fts_config
        WHEN 'russian' THEN to_tsvector('pg_catalog.russian', translate(content, '/:', '  '))
        WHEN 'english' THEN to_tsvector('pg_catalog.english', translate(content, '/:', '  '))
        WHEN 'simple' THEN to_tsvector('pg_catalog.simple', translate(content, '/:', '  '))
    END
);

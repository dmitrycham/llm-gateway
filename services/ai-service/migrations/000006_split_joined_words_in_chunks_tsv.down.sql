-- The expression of 000002. It rewrites the table under an ACCESS EXCLUSIVE lock, as the up
-- migration does.
ALTER TABLE ai.chunks ALTER COLUMN tsv SET EXPRESSION AS (
    CASE fts_config
        WHEN 'russian' THEN to_tsvector('pg_catalog.russian', content)
        WHEN 'english' THEN to_tsvector('pg_catalog.english', content)
        WHEN 'simple' THEN to_tsvector('pg_catalog.simple', content)
    END
);

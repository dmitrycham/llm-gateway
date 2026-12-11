-- Deletes EVERY vector, of all workspaces and all profiles. The chunks stay, and only
-- indexing the documents again brings the vectors back.
--
-- The vectors must go first: the foreign key blocks the DELETE of a profile that any of
-- them uses. TRUNCATE and not DELETE: FORCE ROW LEVEL SECURITY binds migrator, the owner,
-- too, so a DELETE without app.workspace_id raises, and with it deletes only one
-- workspace's rows. TRUNCATE is not subject to row policies.
TRUNCATE ai.chunk_embeddings;
DELETE FROM ai.embedding_profiles WHERE id IN (1, 2);

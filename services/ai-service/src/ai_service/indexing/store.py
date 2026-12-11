"""All SQL of the indexing pipeline, on the search tables of the ai schema.

Every function runs in the caller's ``workspace_transaction(conn, job.workspace_id)`` and
opens none. Every query also filters by ``workspace_id``: RLS is the safety net, not the
filter (ADR-008). Vectors and chunks go in as bind parameters, never into the SQL.
"""

import uuid
from collections.abc import Sequence
from dataclasses import dataclass, field
from typing import Final

from psycopg.rows import class_row, tuple_row

from ai_service.indexing.chunker import Chunk
from ai_service.queue import Job
from ai_service.worker.handler import Conn

_LOAD_VERSION: Final = """
SELECT v.content_hash, v.storage_path, d.fts_config, d.deleted_at IS NOT NULL AS deleted
FROM ai.document_versions v
JOIN ai.documents d ON d.id = v.document_id AND d.workspace_id = v.workspace_id
WHERE v.id = %(version_id)s
  AND v.document_id = %(document_id)s
  AND v.workspace_id = %(workspace_id)s
"""

# Two rows are enough to see that the provider does not decide the profile.
_LOAD_PROFILES: Final = """
SELECT id, provider, model, dimensions
FROM ai.embedding_profiles
WHERE provider = %s
LIMIT 2
"""

_MARK_INDEXING: Final = """
UPDATE ai.document_versions SET state = 'indexing'
WHERE id = %(version_id)s AND workspace_id = %(workspace_id)s AND state = 'pending'
"""

_HAS_CHUNKS: Final = """
SELECT EXISTS (
    SELECT 1 FROM ai.chunks
    WHERE version_id = %(version_id)s AND workspace_id = %(workspace_id)s
)
"""

_LOCK_VERSION: Final = """
SELECT 1 FROM ai.document_versions
WHERE id = %(version_id)s AND workspace_id = %(workspace_id)s
FOR UPDATE
"""

_INSERT_CHUNK: Final = """
INSERT INTO ai.chunks
    (id, version_id, workspace_id, chunk_index, content, token_count, fts_config)
VALUES (%s, %s, %s, %s, %s, %s, %s)
"""

_CHUNKS_TO_EMBED: Final = """
SELECT c.id, c.content
FROM ai.chunks c
WHERE c.version_id = %(version_id)s
  AND c.workspace_id = %(workspace_id)s
  AND NOT EXISTS (
      SELECT 1 FROM ai.chunk_embeddings e
      WHERE e.chunk_id = c.id
        AND e.profile_id = %(profile_id)s
        AND e.workspace_id = %(workspace_id)s
  )
ORDER BY c.chunk_index
LIMIT %(limit)s
"""

# ON CONFLICT: for a short time an attempt that lost its lease can run next to the new one.
# Both embed the same chunks with the same model, so either vector is right.
_INSERT_EMBEDDING: Final = """
INSERT INTO ai.chunk_embeddings (chunk_id, profile_id, workspace_id, version_id, embedding)
VALUES (%s, %s, %s, %s, %s::public.vector)
ON CONFLICT (chunk_id, profile_id) DO NOTHING
"""

_LOCK_LIVE_DOCUMENT: Final = """
SELECT active_version_id
FROM ai.documents
WHERE id = %(document_id)s AND workspace_id = %(workspace_id)s AND deleted_at IS NULL
FOR UPDATE
"""

_IS_NEWER: Final = """
SELECT active.version > own.version
FROM ai.document_versions active
JOIN ai.document_versions own
  ON own.document_id = active.document_id AND own.workspace_id = active.workspace_id
WHERE active.id = %(active_version_id)s
  AND own.id = %(version_id)s
  AND own.workspace_id = %(workspace_id)s
"""

_SET_ACTIVE_VERSION: Final = """
UPDATE ai.documents SET active_version_id = %(version_id)s
WHERE id = %(document_id)s AND workspace_id = %(workspace_id)s
"""

_SET_STATE: Final = """
UPDATE ai.document_versions SET state = %(state)s
WHERE id = %(version_id)s AND workspace_id = %(workspace_id)s
"""


@dataclass(frozen=True, slots=True)
class SourceVersion:
    content_hash: bytes
    storage_path: str = field(repr=False)
    fts_config: str
    # The document's deletion: a version has none of its own.
    deleted: bool


@dataclass(frozen=True, slots=True)
class EmbeddingProfile:
    id: int
    provider: str
    model: str
    dimensions: int


@dataclass(frozen=True, slots=True)
class StoredChunk:
    id: uuid.UUID
    content: str = field(repr=False)


async def load_version(conn: Conn, job: Job) -> SourceVersion:
    async with conn.cursor(row_factory=class_row(SourceVersion)) as cur:
        await cur.execute(_LOAD_VERSION, _ids(job))
        version = await cur.fetchone()
    if version is None:
        # The job's foreign keys point at both rows.
        raise RuntimeError(f"job {job.id}: its document version is not in its workspace")
    return version


async def load_profile(conn: Conn, provider: str) -> EmbeddingProfile | None:
    """Return the provider's only profile; None if it has none or several."""
    async with conn.cursor(row_factory=class_row(EmbeddingProfile)) as cur:
        await cur.execute(_LOAD_PROFILES, (provider,))
        profiles = await cur.fetchall()
    return profiles[0] if len(profiles) == 1 else None


async def mark_indexing(conn: Conn, job: Job) -> None:
    """Move a pending version to ``indexing``; any other state stays."""
    await conn.execute(_MARK_INDEXING, _ids(job))


async def has_chunks(conn: Conn, job: Job) -> bool:
    """Whether the version is chunked. ``insert_chunks`` writes all of its chunks or none."""
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(_HAS_CHUNKS, _ids(job))
        row = await cur.fetchone()
    return row is not None and row[0] is True


async def insert_chunks(conn: Conn, job: Job, chunks: Sequence[Chunk], *, fts_config: str) -> bool:
    """Insert all chunks of the version, unless it has some. False: it had.

    Two attempts can get here at once, and during a rolling update with different chunkers.
    ``ON CONFLICT DO NOTHING`` could then mix two results. With the version row locked, the
    second attempt waits, sees the chunks of the first, and drops its own.
    """
    await conn.execute(_LOCK_VERSION, _ids(job))
    # A statement of its own: its snapshot is taken after the wait for the lock.
    if await has_chunks(conn, job):
        return False
    rows = [
        (
            uuid.uuid4(),
            job.version_id,
            job.workspace_id,
            index,
            chunk.content,
            chunk.token_count,
            fts_config,
        )
        for index, chunk in enumerate(chunks)
    ]
    async with conn.cursor() as cur:
        await cur.executemany(_INSERT_CHUNK, rows)
    return True


async def chunks_to_embed(
    conn: Conn, job: Job, *, profile_id: int, limit: int
) -> list[StoredChunk]:
    """Return the version's next chunks that have no embedding for the profile."""
    async with conn.cursor(row_factory=class_row(StoredChunk)) as cur:
        await cur.execute(_CHUNKS_TO_EMBED, {**_ids(job), "profile_id": profile_id, "limit": limit})
        return await cur.fetchall()


async def insert_embeddings(
    conn: Conn,
    job: Job,
    *,
    profile_id: int,
    chunks: Sequence[StoredChunk],
    vectors: Sequence[Sequence[float]],
) -> None:
    """Save ``vectors[i]`` for ``chunks[i]``; the caller checked them against the profile."""
    rows = [
        (chunk.id, profile_id, job.workspace_id, job.version_id, _vector_text(vector))
        for chunk, vector in zip(chunks, vectors, strict=True)
    ]
    async with conn.cursor() as cur:
        await cur.executemany(_INSERT_EMBEDDING, rows)


async def activate(conn: Conn, job: Job) -> None:
    """Make the version the document's active one, unless it is too late for that (spec §8.2).

    The document's row lock puts the activations and the deletion of a document in order.
    """
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(_LOCK_LIVE_DOCUMENT, _ids(job))
        document = await cur.fetchone()
    if document is None:
        # Deleted before or during the indexing.
        await _set_state(conn, job, job.version_id, "superseded")
        return
    active_version_id: uuid.UUID | None = document[0]
    if active_version_id == job.version_id:
        # A second job for the active version. "Not older than the active one" would be true
        # here too, and would take the document out of the search.
        await _set_state(conn, job, job.version_id, "indexed")
        return
    if active_version_id is not None:
        if await _is_newer(conn, job, active_version_id):
            await _set_state(conn, job, job.version_id, "superseded")
            return
        await _set_state(conn, job, active_version_id, "superseded")
    await conn.execute(_SET_ACTIVE_VERSION, _ids(job))
    await _set_state(conn, job, job.version_id, "indexed")


async def _is_newer(conn: Conn, job: Job, active_version_id: uuid.UUID) -> bool:
    """Whether the active version has a higher number than the job's version.

    Not a join in the locking query: after a wait for the lock, PostgreSQL re-reads only the
    locked row. The join would still hold the version that was active before the wait, and
    an older version could replace the newer one that was activated meanwhile.
    """
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(_IS_NEWER, {**_ids(job), "active_version_id": active_version_id})
        row = await cur.fetchone()
    if row is None:
        raise RuntimeError(f"job {job.id}: the document's active version was not found")
    newer: bool = row[0]
    return newer


async def _set_state(conn: Conn, job: Job, version_id: uuid.UUID, state: str) -> None:
    await conn.execute(
        _SET_STATE, {"version_id": version_id, "workspace_id": job.workspace_id, "state": state}
    )


def _ids(job: Job) -> dict[str, object]:
    return {
        "workspace_id": job.workspace_id,
        "document_id": job.document_id,
        "version_id": job.version_id,
    }


def _vector_text(vector: Sequence[float]) -> str:
    """pgvector's input format. repr is the shortest text that gives the same float back."""
    return f"[{','.join(map(repr, vector))}]"

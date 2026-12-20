"""All SQL of a document upload.

Every function runs in the caller's ``workspace_transaction(conn, workspace_id)`` and opens
none. Every query also filters by ``workspace_id``: RLS is the safety net, not the filter
(ADR-008).

``lock_workspace`` comes first and puts the uploads of a workspace in order, so the reads after
it see everything that earlier uploads committed. Only an upload adds a version, changes its
number, or takes it out of ``failed``, so these stay as read until the commit. The worker can
still move a version between the other states.
"""

import uuid
from dataclasses import dataclass, field
from typing import Final, Literal

from psycopg.rows import class_row, tuple_row

from ai_service.worker.handler import Conn

type VersionState = Literal["pending", "indexing", "indexed", "superseded", "failed"]

# A statement of its own. In READ COMMITTED the next statement takes its snapshot after the
# wait for the lock, and so sees the rows of the upload that held it.
_LOCK_WORKSPACE: Final = """
SELECT pg_advisory_xact_lock(hashtextextended('upload:' || %(workspace_id)s::uuid::text, 0))
"""

_LOCK_LIVE_DOCUMENT: Final = """
SELECT 1 FROM ai.documents
WHERE id = %(document_id)s AND workspace_id = %(workspace_id)s AND deleted_at IS NULL
FOR UPDATE
"""

# FOR UPDATE: it waits for a worker that is ending the version's job, and reads the result.
_LOCK_VERSION_BY_HASH: Final = """
SELECT id, document_id, version AS number, state, storage_path
FROM ai.document_versions
WHERE document_id = %(document_id)s
  AND workspace_id = %(workspace_id)s
  AND content_hash = %(content_hash)s
FOR UPDATE
"""

# A superseded version does not count: its content is not searchable any more. A failed one
# counts only if a new job can still make it the active version of its document.
_FIND_DOCUMENT_BY_HASH: Final = """
SELECT v.document_id
FROM ai.document_versions v
JOIN ai.documents d ON d.id = v.document_id AND d.workspace_id = v.workspace_id
WHERE v.workspace_id = %(workspace_id)s
  AND v.content_hash = %(content_hash)s
  AND d.deleted_at IS NULL
  AND (
      v.state IN ('indexed', 'indexing', 'pending')
      OR (
          v.state = 'failed'
          AND %(include_failed)s
          AND NOT EXISTS (
              SELECT 1 FROM ai.document_versions newer
              WHERE newer.document_id = v.document_id
                AND newer.workspace_id = v.workspace_id
                AND newer.version > v.version
          )
      )
  )
ORDER BY array_position(ARRAY['indexed', 'indexing', 'pending', 'failed'], v.state),
         v.created_at, v.id
LIMIT 1
"""

_LATEST_NUMBER: Final = """
SELECT coalesce(max(version), 0)
FROM ai.document_versions
WHERE document_id = %(document_id)s AND workspace_id = %(workspace_id)s
"""

_NEWEST_JOB: Final = """
SELECT id
FROM ai.ingestion_jobs
WHERE version_id = %(version_id)s AND workspace_id = %(workspace_id)s
ORDER BY created_at DESC, id
LIMIT 1
"""

# ai.ingestion_jobs is not under RLS, so here the filter is the only protection.
_COUNT_ACTIVE_JOBS: Final = """
SELECT count(*)
FROM ai.ingestion_jobs
WHERE workspace_id = %(workspace_id)s AND status IN ('queued', 'processing', 'retry_wait')
"""

_INSERT_DOCUMENT: Final = """
INSERT INTO ai.documents (id, workspace_id, title)
VALUES (%(document_id)s, %(workspace_id)s, %(title)s)
"""

_INSERT_VERSION: Final = """
INSERT INTO ai.document_versions
    (id, document_id, workspace_id, version, content_hash, storage_path)
VALUES
    (%(version_id)s, %(document_id)s, %(workspace_id)s, %(number)s, %(content_hash)s,
     %(storage_path)s)
"""

_RESTART_VERSION: Final = """
UPDATE ai.document_versions
SET state = 'pending', version = %(number)s, storage_path = %(storage_path)s
WHERE id = %(version_id)s AND workspace_id = %(workspace_id)s AND state = 'failed'
"""


@dataclass(frozen=True, slots=True)
class Version:
    id: uuid.UUID
    document_id: uuid.UUID
    number: int
    state: VersionState
    storage_path: str = field(repr=False)


async def lock_workspace(conn: Conn, workspace_id: uuid.UUID) -> None:
    """Wait for the workspace's other uploads, and hold them off until the transaction ends."""
    await conn.execute(_LOCK_WORKSPACE, {"workspace_id": workspace_id})


async def lock_live_document(conn: Conn, workspace_id: uuid.UUID, document_id: uuid.UUID) -> bool:
    """Lock the document. False: there is none in the workspace, or it is deleted."""
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(
            _LOCK_LIVE_DOCUMENT, {"workspace_id": workspace_id, "document_id": document_id}
        )
        return await cur.fetchone() is not None


async def lock_version_by_hash(
    conn: Conn, workspace_id: uuid.UUID, document_id: uuid.UUID, content_hash: bytes
) -> Version | None:
    """Lock and return the document's version with this content, in any state."""
    async with conn.cursor(row_factory=class_row(Version)) as cur:
        await cur.execute(
            _LOCK_VERSION_BY_HASH,
            {
                "workspace_id": workspace_id,
                "document_id": document_id,
                "content_hash": content_hash,
            },
        )
        return await cur.fetchone()


async def find_document_by_hash(
    conn: Conn, workspace_id: uuid.UUID, content_hash: bytes, *, include_failed: bool
) -> uuid.UUID | None:
    """Return the live document whose version with this content is the best one to reuse.

    It locks nothing: lock the document, then read its version again.
    """
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(
            _FIND_DOCUMENT_BY_HASH,
            {
                "workspace_id": workspace_id,
                "content_hash": content_hash,
                "include_failed": include_failed,
            },
        )
        row = await cur.fetchone()
    if row is None:
        return None
    document_id: uuid.UUID = row[0]
    return document_id


async def latest_number(conn: Conn, workspace_id: uuid.UUID, document_id: uuid.UUID) -> int:
    """Return the document's highest version number, 0 without any version."""
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(
            _LATEST_NUMBER, {"workspace_id": workspace_id, "document_id": document_id}
        )
        row = await cur.fetchone()
    number: int = row[0] if row is not None else 0
    return number


async def newest_job(conn: Conn, workspace_id: uuid.UUID, version_id: uuid.UUID) -> uuid.UUID:
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(_NEWEST_JOB, {"workspace_id": workspace_id, "version_id": version_id})
        row = await cur.fetchone()
    if row is None:
        # A version is always committed together with its job.
        raise RuntimeError(f"version {version_id} has no indexing job")
    job_id: uuid.UUID = row[0]
    return job_id


async def count_active_jobs(conn: Conn, workspace_id: uuid.UUID) -> int:
    async with conn.cursor(row_factory=tuple_row) as cur:
        await cur.execute(_COUNT_ACTIVE_JOBS, {"workspace_id": workspace_id})
        row = await cur.fetchone()
    count: int = row[0] if row is not None else 0
    return count


async def insert_document(
    conn: Conn, workspace_id: uuid.UUID, document_id: uuid.UUID, *, title: str
) -> None:
    await conn.execute(
        _INSERT_DOCUMENT,
        {"workspace_id": workspace_id, "document_id": document_id, "title": title},
    )


async def insert_version(
    conn: Conn,
    workspace_id: uuid.UUID,
    document_id: uuid.UUID,
    version_id: uuid.UUID,
    *,
    number: int,
    content_hash: bytes,
    storage_path: str,
) -> None:
    await conn.execute(
        _INSERT_VERSION,
        {
            "workspace_id": workspace_id,
            "document_id": document_id,
            "version_id": version_id,
            "number": number,
            "content_hash": content_hash,
            "storage_path": storage_path,
        },
    )


async def restart_version(
    conn: Conn, workspace_id: uuid.UUID, version_id: uuid.UUID, *, number: int, storage_path: str
) -> None:
    """Make a failed version pending again, with a new file. Its chunks and embeddings stay."""
    await conn.execute(
        _RESTART_VERSION,
        {
            "workspace_id": workspace_id,
            "version_id": version_id,
            "number": number,
            "storage_path": storage_path,
        },
    )

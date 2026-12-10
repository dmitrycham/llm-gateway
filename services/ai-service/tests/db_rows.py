"""Row helpers shared by the `db` tests: a document, its version and its job in ai.*.

Documents and versions are under RLS (ADR-008): call ``insert_document`` and
``insert_version`` inside ``workspace_transaction(conn, workspace_id)`` for the row's own
workspace. The helpers below them open that transaction themselves.
"""

import secrets
import uuid
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from typing import Any

from psycopg import AsyncConnection
from psycopg.rows import TupleRow, dict_row

from ai_service import queue
from ai_service.db import workspace_transaction
from ai_service.queue import QueueConfig

type Conn = AsyncConnection[TupleRow]
type ConnectFactory = Callable[[], Awaitable[Conn]]

JOB_CONFIG = QueueConfig(max_attempts=3)


@dataclass(frozen=True)
class Version:
    workspace_id: uuid.UUID
    document_id: uuid.UUID
    version_id: uuid.UUID


async def insert_document(
    conn: Conn,
    *,
    document_id: uuid.UUID,
    workspace_id: uuid.UUID,
    fts_config: str = "english",
) -> None:
    await conn.execute(
        "INSERT INTO ai.documents (id, workspace_id, title, fts_config) VALUES (%s, %s, %s, %s)",
        (document_id, workspace_id, "title", fts_config),
    )


async def insert_version(
    conn: Conn,
    *,
    version_id: uuid.UUID,
    document_id: uuid.UUID,
    workspace_id: uuid.UUID,
    version: int = 1,
    content_hash: bytes | None = None,
    state: str = "pending",
) -> None:
    await conn.execute(
        "INSERT INTO ai.document_versions"
        " (id, document_id, workspace_id, version, content_hash, storage_path, state)"
        " VALUES (%s, %s, %s, %s, %s, %s, %s)",
        (
            version_id,
            document_id,
            workspace_id,
            version,
            secrets.token_bytes(32) if content_hash is None else content_hash,
            f"test/{version_id}",
            state,
        ),
    )


async def seed_version(service: Conn, *, state: str = "pending") -> Version:
    v = Version(uuid.uuid4(), uuid.uuid4(), uuid.uuid4())
    async with workspace_transaction(service, v.workspace_id):
        await insert_document(service, document_id=v.document_id, workspace_id=v.workspace_id)
        await insert_version(
            service,
            version_id=v.version_id,
            document_id=v.document_id,
            workspace_id=v.workspace_id,
            state=state,
        )
    return v


async def enqueue(service: Conn, v: Version, config: QueueConfig = JOB_CONFIG) -> uuid.UUID:
    async with workspace_transaction(service, v.workspace_id):
        return await queue.enqueue(
            service,
            workspace_id=v.workspace_id,
            document_id=v.document_id,
            version_id=v.version_id,
            config=config,
        )


async def seed_job(
    service: Conn, *, state: str = "pending", config: QueueConfig = JOB_CONFIG
) -> tuple[Version, uuid.UUID]:
    v = await seed_version(service, state=state)
    return v, await enqueue(service, v, config)


async def job_row(db: Conn, job_id: uuid.UUID) -> dict[str, Any]:
    async with db.cursor(row_factory=dict_row) as cur:
        await cur.execute("SELECT * FROM ai.ingestion_jobs WHERE id = %s", (job_id,))
        row = await cur.fetchone()
    assert row is not None, f"job {job_id} does not exist"
    return row


async def version_state(service: Conn, v: Version) -> str:
    async with workspace_transaction(service, v.workspace_id):
        cur = await service.execute(
            "SELECT state FROM ai.document_versions WHERE id = %s", (v.version_id,)
        )
        row = await cur.fetchone()
    assert row is not None
    state: str = row[0]
    return state

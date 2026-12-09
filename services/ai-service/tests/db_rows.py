"""Row helpers shared by the `db` tests: a document and its version in ai.*.

Both tables are under RLS (ADR-008): call these inside
``workspace_transaction(conn, workspace_id)`` for the row's own workspace.
"""

import secrets
import uuid
from collections.abc import Awaitable, Callable

from psycopg import AsyncConnection
from psycopg.rows import TupleRow

type Conn = AsyncConnection[TupleRow]
type ConnectFactory = Callable[[], Awaitable[Conn]]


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

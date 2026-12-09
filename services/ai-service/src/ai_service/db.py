"""Database access to the ai schema under Row-Level Security (ADR-008).

Every read and write of ``ai.*`` goes through :func:`workspace_transaction`. The RLS
policies on the search tables compare each row with ``app.workspace_id``, and a
transaction without that setting fails instead of returning rows.
"""

import uuid
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager

from psycopg import AsyncConnection
from psycopg.pq import TransactionStatus


@asynccontextmanager
async def workspace_transaction[Row](
    conn: AsyncConnection[Row], workspace_id: uuid.UUID
) -> AsyncIterator[AsyncConnection[Row]]:
    """Run one transaction scoped to ``workspace_id`` and yield the connection.

    Commits when the block ends and rolls back if it raises. The connection must be
    idle: inside an already open transaction ``conn.transaction()`` is only a
    savepoint, and the setting would outlive this block.
    """
    status = conn.info.transaction_status
    if status != TransactionStatus.IDLE:
        raise RuntimeError(f"workspace_transaction needs an idle connection, got {status.name}")
    async with conn.transaction():
        # is_local=true ends the setting with the transaction, so a pooled connection
        # never carries this workspace into the next request. Never a plain SET: it
        # lasts for the whole session (ADR-008). set_config, unlike SET LOCAL, takes a
        # bind parameter.
        await conn.execute("SELECT set_config('app.workspace_id', %s, true)", (str(workspace_id),))
        yield conn

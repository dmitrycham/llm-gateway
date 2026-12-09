"""workspace_transaction without a database: what it checks and the order of its calls.

The behaviour against PostgreSQL (RLS, the setting ending with the transaction) is in
test_db_search_tables.py, which runs under `make test-db`.
"""

import uuid
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from typing import Any, cast

import pytest
from psycopg import AsyncConnection
from psycopg.pq import TransactionStatus

from ai_service.db import workspace_transaction

WORKSPACE = uuid.UUID("00000000-0000-0000-0000-0000000000aa")


class _FakeInfo:
    def __init__(self, status: TransactionStatus) -> None:
        self.transaction_status = status


class _FakeConnection:
    """Records, in order, the transaction and statements workspace_transaction runs."""

    def __init__(self, status: TransactionStatus = TransactionStatus.IDLE) -> None:
        self.info = _FakeInfo(status)
        self.events: list[str] = []
        self.executed: list[tuple[str, tuple[object, ...]]] = []

    @asynccontextmanager
    async def transaction(self) -> AsyncIterator[None]:
        self.events.append("begin")
        try:
            yield
        except BaseException:
            self.events.append("rollback")
            raise
        self.events.append("commit")

    async def execute(self, query: str, params: tuple[object, ...]) -> None:
        self.events.append("execute")
        self.executed.append((query, params))


def _as_conn(fake: _FakeConnection) -> AsyncConnection[Any]:
    return cast(AsyncConnection[Any], fake)


@pytest.mark.parametrize(
    "status",
    [
        TransactionStatus.ACTIVE,
        TransactionStatus.INTRANS,
        TransactionStatus.INERROR,
        TransactionStatus.UNKNOWN,
    ],
    ids=lambda s: s.name,
)
async def test_refuses_connection_that_is_not_idle(status: TransactionStatus) -> None:
    fake = _FakeConnection(status)

    with pytest.raises(RuntimeError, match=status.name):
        async with workspace_transaction(_as_conn(fake), WORKSPACE):
            pytest.fail("the block must not run on a busy connection")

    # Nothing reached the connection: no savepoint, no setting that would outlive the block.
    assert fake.events == []
    assert fake.executed == []


async def test_sets_workspace_locally_inside_transaction_and_yields_connection() -> None:
    fake = _FakeConnection()
    conn = _as_conn(fake)

    async with workspace_transaction(conn, WORKSPACE) as yielded:
        assert yielded is conn
        fake.events.append("body")

    assert fake.events == ["begin", "execute", "body", "commit"]
    assert len(fake.executed) == 1
    query, params = fake.executed[0]
    # is_local=true: the setting ends with the transaction (ADR-008).
    assert "set_config('app.workspace_id', %s, true)" in query
    assert params == (str(WORKSPACE),)


async def test_exception_in_block_rolls_back_and_propagates() -> None:
    fake = _FakeConnection()

    class BoomError(Exception):
        pass

    boom = BoomError()
    with pytest.raises(BoomError) as exc_info:
        async with workspace_transaction(_as_conn(fake), WORKSPACE):
            raise boom

    assert exc_info.value is boom
    assert fake.events == ["begin", "execute", "rollback"]

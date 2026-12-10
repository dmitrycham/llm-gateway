"""In-memory stand-ins for the queue functions, the connection and the job handler.

``FakeDatabase`` replaces ``ai_service.queue`` and psycopg's connect as the worker sees
them. The real ``workspace_transaction`` runs on the fake connection, so the transaction
of every call is known. Like the real queue, the fakes refuse a call in the wrong
transaction state. What the SQL does is covered by tests/test_db_worker.py.
"""

import asyncio
import itertools
import uuid
from collections import deque
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import asynccontextmanager
from dataclasses import dataclass
from types import SimpleNamespace
from typing import cast

import pytest
from psycopg import AsyncConnection
from psycopg.pq import TransactionStatus

from ai_service import queue
from ai_service.queue import Job, QueueConfig, ReapResult
from ai_service.worker import runner
from ai_service.worker.handler import Activate, Conn

# The calls that belong to the end of a job.
ENDING = frozenset({"complete", "activate", "retry", "fail", "commit", "rollback"})


# More calls than any test makes. A loop that never waits does not move the virtual clock,
# so no time limit would end it.
MAX_CALLS = 10_000


@dataclass(frozen=True)
class Delay:
    """A step that answers with the default after ``seconds`` of virtual time."""

    seconds: float


# Longer than any time limit of the worker.
HANG = Delay(86_400.0)


class Script[T]:
    """What successive calls do: the added steps in order, then ``default`` forever."""

    def __init__(self, default: T) -> None:
        self.default: T | BaseException | Delay = default
        self._answer = default
        self._steps: deque[T | BaseException | Delay] = deque()

    def then(self, *steps: T | BaseException | Delay) -> None:
        self._steps.extend(steps)

    async def run(self) -> T:
        step = self._steps.popleft() if self._steps else self.default
        if isinstance(step, BaseException):
            raise step
        if isinstance(step, Delay):
            await asyncio.sleep(step.seconds)
            return self._answer
        return step


@dataclass(frozen=True)
class Call:
    name: str
    at: float
    # The transaction it ran in, None outside one, and that transaction's workspace.
    transaction: int | None
    workspace: str | None
    job: Job | None = None
    error_code: str | None = None
    error_message: str | None = None
    heartbeats_in_flight: int = 0


class FakeConnection:
    def __init__(self, database: "FakeDatabase") -> None:
        self._database = database
        self.transaction_id: int | None = None
        self.workspace: str | None = None

    @property
    def info(self) -> SimpleNamespace:
        idle = self.transaction_id is None
        return SimpleNamespace(
            transaction_status=TransactionStatus.IDLE if idle else TransactionStatus.INTRANS
        )

    @asynccontextmanager
    async def transaction(self) -> AsyncIterator[None]:
        self.transaction_id = self._database.next_transaction_id()
        try:
            try:
                yield
                await self._database.commits.run()
            except BaseException:
                self._database.record("rollback", self)
                raise
            self._database.record("commit", self)
        finally:
            self.transaction_id = None
            self.workspace = None

    async def execute(self, query: str, params: tuple[str, ...]) -> None:
        assert "set_config('app.workspace_id', %s, true)" in query
        self.workspace = params[0]

    async def close(self) -> None:
        self._database.open_connections.remove(self)


class FakeDatabase:
    def __init__(self) -> None:
        self.calls: list[Call] = []
        self.jobs: deque[Job] = deque()
        self.open_connections: list[FakeConnection] = []
        self.conninfos: set[str] = set()

        self.connects = Script(None)
        self.claims = Script(None)
        self.heartbeats = Script(True)
        self.reaps = Script(ReapResult(retried=0, dead=0))
        self.completes = Script(True)
        self.activations = Script(None)
        self.commits = Script(None)
        self.retries = Script[str | None]("retry_wait")
        self.fails = Script(True)

        self._transaction_ids = itertools.count(1)
        self._heartbeats_in_flight = 0
        self._changed = asyncio.Event()

    def install(self, monkeypatch: pytest.MonkeyPatch) -> None:
        for name in ("claim", "heartbeat", "reap", "complete", "retry", "fail"):
            monkeypatch.setattr(queue, name, getattr(self, name))
        monkeypatch.setattr(runner, "AsyncConnection", SimpleNamespace(connect=self.connect))

    # --- What the tests read -----------------------------------------------------------

    def times(self, name: str) -> list[float]:
        return [call.at for call in self.calls if call.name == name]

    def only(self, name: str) -> Call:
        found = [call for call in self.calls if call.name == name]
        assert len(found) == 1, f"{name}: {found}"
        return found[0]

    def ending(self) -> list[str]:
        """The names of every call that belongs to the end of a job, in order."""
        return [call.name for call in self.calls if call.name in ENDING]

    async def until(self, name: str, count: int = 1) -> None:
        """Wait for the ``count``-th call; the time limit is the one of ``run_worker``."""
        while len(self.times(name)) < count:
            self._changed.clear()
            await self._changed.wait()

    # --- Called by the fakes -----------------------------------------------------------

    def next_transaction_id(self) -> int:
        return next(self._transaction_ids)

    def record(
        self,
        name: str,
        conn: FakeConnection | None,
        job: Job | None = None,
        *,
        error_code: str | None = None,
        error_message: str | None = None,
    ) -> None:
        assert len(self.calls) < MAX_CALLS, "the worker calls the database without a pause"
        self.calls.append(
            Call(
                name,
                at=asyncio.get_running_loop().time(),
                transaction=None if conn is None else conn.transaction_id,
                workspace=None if conn is None else conn.workspace,
                job=job,
                error_code=error_code,
                error_message=error_message,
                heartbeats_in_flight=self._heartbeats_in_flight,
            )
        )
        self._changed.set()

    # --- psycopg -----------------------------------------------------------------------

    async def connect(
        self, conninfo: str, *, autocommit: bool, application_name: str
    ) -> FakeConnection:
        # Without autocommit, the first statement would leave a transaction open.
        assert autocommit, application_name
        self.conninfos.add(conninfo)
        await self.connects.run()
        conn = FakeConnection(self)
        self.open_connections.append(conn)
        return conn

    # --- ai_service.queue --------------------------------------------------------------

    async def claim(
        self, conn: FakeConnection, *, worker_id: str, config: QueueConfig
    ) -> Job | None:
        assert conn.transaction_id is None
        assert worker_id
        self.record("claim", conn)
        await self.claims.run()
        return self.jobs.popleft() if self.jobs else None

    async def heartbeat(self, conn: FakeConnection, job: Job, *, config: QueueConfig) -> bool:
        assert conn.transaction_id is None
        self._heartbeats_in_flight += 1
        self.record("heartbeat", conn, job)
        try:
            return await self.heartbeats.run()
        finally:
            self._heartbeats_in_flight -= 1

    async def reap(self, conn: FakeConnection, *, config: QueueConfig) -> ReapResult:
        assert conn.transaction_id is None
        self.record("reap", conn)
        return await self.reaps.run()

    async def complete(self, conn: FakeConnection, job: Job) -> bool:
        _require_job_transaction(conn, job)
        self.record("complete", conn, job)
        return await self.completes.run()

    async def retry(
        self,
        conn: FakeConnection,
        job: Job,
        *,
        error_code: str,
        error_message: str,
        config: QueueConfig,
    ) -> str | None:
        _require_job_transaction(conn, job)
        self.record("retry", conn, job, error_code=error_code, error_message=error_message)
        return await self.retries.run()

    async def fail(
        self, conn: FakeConnection, job: Job, *, error_code: str, error_message: str
    ) -> bool:
        _require_job_transaction(conn, job)
        self.record("fail", conn, job, error_code=error_code, error_message=error_message)
        return await self.fails.run()

    # --- The job's last step -----------------------------------------------------------

    async def activate(self, conn: Conn) -> None:
        """What a handler returns: records itself with its transaction."""
        self.record("activate", cast(FakeConnection, conn))
        await self.activations.run()


def _require_job_transaction(conn: FakeConnection, job: Job) -> None:
    assert conn.transaction_id is not None
    assert conn.workspace == str(job.workspace_id)


class FakeHandler:
    """A JobHandler around ``process(job)`` that records its jobs and cancellations."""

    def __init__(self, process: Callable[[Job], Awaitable[Activate]]) -> None:
        self._process = process
        self.jobs: list[Job] = []
        self.cancelled_at: list[float] = []

    async def process(self, conn: AsyncConnection[tuple[object, ...]], job: Job) -> Activate:
        # Its own connection, outside any transaction.
        assert conn.info.transaction_status == TransactionStatus.IDLE
        self.jobs.append(job)
        try:
            return await self._process(job)
        except asyncio.CancelledError:
            self.cancelled_at.append(asyncio.get_running_loop().time())
            raise


class StuckHandler(FakeHandler):
    """Ignores every cancellation of its first job until ``release``; later jobs succeed.

    Released, the first job raises ``error``, or succeeds if there is none. Use it through
    the ``stuck_handler`` fixture, which releases it: it would outlive its test.
    """

    def __init__(self, database: FakeDatabase) -> None:
        super().__init__(self._ignore_cancellation)
        self._database = database
        self.error: BaseException | None = None
        self.started = asyncio.Event()
        self.release = asyncio.Event()
        self.ended = asyncio.Event()

    async def _ignore_cancellation(self, job: Job) -> Activate:
        if job != self.jobs[0]:
            return self._database.activate
        self.started.set()
        while not self.release.is_set():
            try:
                await self.release.wait()
            except asyncio.CancelledError:
                self.cancelled_at.append(asyncio.get_running_loop().time())
        self.ended.set()
        if self.error is not None:
            raise self.error
        return self._database.activate


def gaps(times: list[float]) -> list[float]:
    """The time between successive calls."""
    return [later - earlier for earlier, later in itertools.pairwise(times)]


def make_job(*, attempts: int = 1, max_attempts: int = 5) -> Job:
    return Job(
        id=uuid.uuid4(),
        workspace_id=uuid.uuid4(),
        document_id=uuid.uuid4(),
        version_id=uuid.uuid4(),
        kind="index",
        attempts=attempts,
        max_attempts=max_attempts,
        lease_token=uuid.uuid4(),
    )

"""ai_service.queue without a database: QueueConfig validation and the connection guards.

The queue itself (claim, leases, fencing, the reaper, the table's constraints) runs
against PostgreSQL in test_db_queue.py under `make test-db`.
"""

import uuid
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import asynccontextmanager
from datetime import timedelta
from typing import Any, cast

import pytest
from psycopg import AsyncConnection
from psycopg.pq import TransactionStatus

from ai_service import queue
from ai_service.queue import MAX_BACKOFF_CAP, Job, QueueConfig

CONFIG = QueueConfig()
JOB = Job(
    id=uuid.UUID("00000000-0000-0000-0000-0000000000a1"),
    workspace_id=uuid.UUID("00000000-0000-0000-0000-0000000000a2"),
    document_id=uuid.UUID("00000000-0000-0000-0000-0000000000a3"),
    version_id=uuid.UUID("00000000-0000-0000-0000-0000000000a4"),
    kind="index",
    attempts=1,
    max_attempts=5,
    lease_token=uuid.UUID("00000000-0000-0000-0000-0000000000a5"),
)


# --- QueueConfig -----------------------------------------------------------------------


def test_default_config_is_valid() -> None:
    config = QueueConfig()

    assert config.lease_duration > timedelta(0)
    assert 2 * config.heartbeat_interval <= config.lease_duration
    assert config.max_attempts >= 1
    assert timedelta(0) < config.backoff_base <= config.backoff_cap


# One constructor per duration field: QueueConfig(**{name: value}) defeats type checking.
DURATION_FIELDS: dict[str, Callable[[timedelta], QueueConfig]] = {
    "lease_duration": lambda value: QueueConfig(lease_duration=value),
    "heartbeat_interval": lambda value: QueueConfig(heartbeat_interval=value),
    "backoff_base": lambda value: QueueConfig(backoff_base=value),
    "backoff_cap": lambda value: QueueConfig(backoff_cap=value),
}


@pytest.mark.parametrize("field", DURATION_FIELDS)
@pytest.mark.parametrize("value", [timedelta(0), timedelta(seconds=-1)], ids=["zero", "negative"])
def test_rejects_non_positive_duration(field: str, value: timedelta) -> None:
    with pytest.raises(ValueError, match=f"{field} must be positive"):
        DURATION_FIELDS[field](value)


@pytest.mark.parametrize("max_attempts", [0, -1])
def test_rejects_max_attempts_below_one(max_attempts: int) -> None:
    with pytest.raises(ValueError, match="max_attempts must be at least 1"):
        QueueConfig(max_attempts=max_attempts)


@pytest.mark.parametrize("max_attempts", [101, 1000])
def test_rejects_max_attempts_above_one_hundred(max_attempts: int) -> None:
    with pytest.raises(
        ValueError, match=rf"^max_attempts must be at most 100, got {max_attempts}$"
    ):
        QueueConfig(max_attempts=max_attempts)


def test_accepts_one_hundred_attempts() -> None:
    assert QueueConfig(max_attempts=100).max_attempts == 100


def test_accepts_a_single_attempt() -> None:
    assert QueueConfig(max_attempts=1).max_attempts == 1


def test_rejects_heartbeat_interval_above_half_the_lease() -> None:
    with pytest.raises(ValueError, match="heartbeat_interval must be at most half"):
        QueueConfig(
            lease_duration=timedelta(seconds=60),
            heartbeat_interval=timedelta(seconds=30, microseconds=1),
        )


def test_accepts_heartbeat_interval_of_exactly_half_the_lease() -> None:
    config = QueueConfig(
        lease_duration=timedelta(seconds=60), heartbeat_interval=timedelta(seconds=30)
    )

    assert config.heartbeat_interval * 2 == config.lease_duration


def test_rejects_backoff_base_above_cap() -> None:
    with pytest.raises(ValueError, match="backoff_base must not exceed backoff_cap"):
        QueueConfig(backoff_base=timedelta(minutes=2), backoff_cap=timedelta(minutes=1))


def test_accepts_backoff_base_equal_to_cap() -> None:
    config = QueueConfig(backoff_base=timedelta(minutes=1), backoff_cap=timedelta(minutes=1))

    assert config.backoff_base == config.backoff_cap


def test_rejects_backoff_cap_above_the_maximum() -> None:
    with pytest.raises(ValueError, match="backoff_cap must be at most"):
        QueueConfig(backoff_cap=timedelta(days=365, microseconds=1))


def test_accepts_backoff_cap_of_exactly_the_maximum() -> None:
    year = timedelta(days=365)

    assert QueueConfig(backoff_cap=year).backoff_cap == year


@pytest.mark.parametrize(
    ("base", "cap", "expected"),
    [
        (timedelta(minutes=1), timedelta(minutes=1), 0),
        (timedelta(seconds=10), timedelta(minutes=10), 6),
        (timedelta(hours=1), timedelta(hours=3), 2),
        # An exact power of two: 2^1 reaches the cap, so 1, not 2.
        (timedelta(hours=3), timedelta(hours=6), 1),
        (timedelta(seconds=1), timedelta(seconds=64), 6),
        (timedelta(microseconds=1), MAX_BACKOFF_CAP, 45),
    ],
    ids=["base-equals-cap", "defaults", "1h-3h", "3h-6h", "1s-64s", "widest"],
)
def test_backoff_max_exponent_is_the_smallest_that_reaches_the_cap(
    base: timedelta, cap: timedelta, expected: int
) -> None:
    exponent = QueueConfig(backoff_base=base, backoff_cap=cap).backoff_max_exponent

    assert exponent == expected
    # Smallest: one step less stays below the cap; and the uncapped product stays below
    # 2 * backoff_cap, which is what keeps the SQL interval in range.
    assert base * 2**exponent >= cap
    assert exponent == 0 or base * 2 ** (exponent - 1) < cap
    assert base * 2**exponent < 2 * cap


# --- Connection guards -----------------------------------------------------------------


class _FakeInfo:
    def __init__(self, status: TransactionStatus) -> None:
        self.transaction_status = status


class _FakeConnection:
    """Records every use: a guard must refuse before anything reaches the connection."""

    def __init__(self, status: TransactionStatus) -> None:
        self.info = _FakeInfo(status)
        self.events: list[str] = []

    @asynccontextmanager
    async def transaction(self) -> AsyncIterator[None]:
        self.events.append("transaction")
        yield

    def cursor(self, *args: object, **kwargs: object) -> None:
        self.events.append("cursor")
        raise AssertionError("the guard let the call reach a cursor")

    async def execute(self, *args: object, **kwargs: object) -> None:
        self.events.append("execute")
        raise AssertionError("the guard let the call reach execute")


type QueueCall = Callable[[AsyncConnection[Any]], Awaitable[object]]


async def _enqueue(conn: AsyncConnection[Any]) -> object:
    return await queue.enqueue(
        conn,
        workspace_id=JOB.workspace_id,
        document_id=JOB.document_id,
        version_id=JOB.version_id,
        config=CONFIG,
    )


async def _complete(conn: AsyncConnection[Any]) -> object:
    return await queue.complete(conn, JOB)


async def _retry(conn: AsyncConnection[Any]) -> object:
    return await queue.retry(conn, JOB, error_code="e", error_message="m", config=CONFIG)


async def _fail(conn: AsyncConnection[Any]) -> object:
    return await queue.fail(conn, JOB, error_code="e", error_message="m")


async def _claim(conn: AsyncConnection[Any]) -> object:
    return await queue.claim(conn, worker_id="w", config=CONFIG)


async def _heartbeat(conn: AsyncConnection[Any]) -> object:
    return await queue.heartbeat(conn, JOB, config=CONFIG)


async def _reap(conn: AsyncConnection[Any]) -> object:
    return await queue.reap(conn, config=CONFIG)


IN_CALLERS_TRANSACTION: list[tuple[str, QueueCall]] = [
    ("enqueue", _enqueue),
    ("complete", _complete),
    ("retry", _retry),
    ("fail", _fail),
]
ON_IDLE_CONNECTION: list[tuple[str, QueueCall]] = [
    ("claim", _claim),
    ("heartbeat", _heartbeat),
    ("reap", _reap),
]


def _call_id(case: tuple[str, QueueCall]) -> str:
    return case[0]


def _status_id(status: TransactionStatus) -> str:
    return status.name


@pytest.mark.parametrize("case", IN_CALLERS_TRANSACTION, ids=_call_id)
@pytest.mark.parametrize(
    "status",
    [
        TransactionStatus.IDLE,
        TransactionStatus.ACTIVE,
        TransactionStatus.INERROR,
        TransactionStatus.UNKNOWN,
    ],
    ids=_status_id,
)
async def test_refuses_connection_outside_an_open_transaction(
    case: tuple[str, QueueCall], status: TransactionStatus
) -> None:
    name, call = case
    fake = _FakeConnection(status)

    with pytest.raises(RuntimeError, match=rf"^{name} runs in the caller's .*{status.name}$"):
        await call(cast(AsyncConnection[Any], fake))

    assert fake.events == []


@pytest.mark.parametrize("case", ON_IDLE_CONNECTION, ids=_call_id)
@pytest.mark.parametrize(
    "status",
    [
        TransactionStatus.INTRANS,
        TransactionStatus.ACTIVE,
        TransactionStatus.INERROR,
        TransactionStatus.UNKNOWN,
    ],
    ids=_status_id,
)
async def test_refuses_connection_that_is_not_idle(
    case: tuple[str, QueueCall], status: TransactionStatus
) -> None:
    name, call = case
    fake = _FakeConnection(status)

    # Inside an open transaction its own transaction would only be a savepoint.
    with pytest.raises(RuntimeError, match=rf"^{name} needs an idle connection.*{status.name}$"):
        await call(cast(AsyncConnection[Any], fake))

    assert fake.events == []

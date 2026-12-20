"""The connection pool in the app: its start-up, its readiness check and its shutdown."""

from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from typing import Any, cast

import psycopg
import pytest
from fastapi import FastAPI
from psycopg_pool import AsyncConnectionPool, PoolTimeout

from ai_service.api import app as app_module
from ai_service.api import create_app
from ai_service.api.health import ReadinessChecks, checks_from_settings, pool_check, tcp_check
from ai_service.api.settings import Settings
from ai_service.worker.handler import Conn
from uploads.fakes import FakeDb

from .conftest import ClientFactory
from .test_health import constant

# Nothing listens there: connecting fails at once, without a name lookup.
UNREACHABLE = "postgres://ai_service@127.0.0.1:1/llm"


async def test_the_app_starts_while_the_database_is_down(make_client: ClientFactory) -> None:
    settings = Settings(
        database_url=UNREACHABLE,
        gateway_host="127.0.0.1",
        gateway_port=1,
        readiness_timeout_s=0.5,
    )
    app = create_app(settings)

    async with app.router.lifespan_context(app), make_client(app) as client:
        live = await client.get("/internal/health/live")
        ready = await client.get("/internal/health/ready")

    assert live.status_code == 200
    assert ready.status_code == 503
    assert ready.json()["checks"]["postgres"] == "fail"


async def test_the_pool_is_opened_without_waiting_and_closed_at_shutdown(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    events: list[str] = []

    class RecordingPool:
        check_connection = staticmethod(AsyncConnectionPool.check_connection)

        def __init__(self, url: str, **kwargs: Any) -> None:  # noqa: ANN401
            events.append("created")
            self.url, self.kwargs = url, kwargs

        async def open(self, *args: Any, **kwargs: Any) -> None:  # noqa: ANN401
            events.append(f"open {args} {kwargs}")

        async def close(self) -> None:
            events.append("close")

    monkeypatch.setattr(app_module, "AsyncConnectionPool", RecordingPool)
    app = create_app(Settings(database_url=UNREACHABLE, db_pool_max_size=7))

    assert events == ["created"]
    async with app.router.lifespan_context(app):
        assert events == ["created", "open () {}"]
    assert events[-1] == "close"


async def test_the_pool_is_built_from_the_settings(monkeypatch: pytest.MonkeyPatch) -> None:
    seen: dict[str, Any] = {}

    class RecordingPool:
        check_connection = staticmethod(AsyncConnectionPool.check_connection)

        def __init__(self, url: str, **kwargs: Any) -> None:  # noqa: ANN401
            seen.update(url=url, **kwargs)

    monkeypatch.setattr(app_module, "AsyncConnectionPool", RecordingPool)

    create_app(Settings(database_url=UNREACHABLE, db_pool_max_size=7))

    assert seen["url"] == UNREACHABLE
    assert (seen["min_size"], seen["max_size"], seen["open"]) == (1, 7, False)
    assert seen["check"] is AsyncConnectionPool.check_connection
    assert seen["kwargs"]["autocommit"] is True
    assert seen["timeout"] == app_module.POOL_TIMEOUT_S
    assert seen["reconnect_timeout"] == app_module.POOL_RECONNECT_TIMEOUT_S


async def test_without_a_url_there_is_no_pool_and_the_check_is_tcp(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    created: list[object] = []
    monkeypatch.setattr(app_module, "AsyncConnectionPool", lambda *a, **k: created.append(a))
    settings = Settings()

    create_app(settings)

    assert created == []
    checks = checks_from_settings(settings, cast("Any", None))
    assert checks.postgres.__qualname__.startswith(tcp_check.__name__)


async def test_with_a_pool_the_check_is_a_query() -> None:
    database = FakeDb()
    checks = checks_from_settings(Settings(), cast("Any", None), database.pool())

    assert checks.postgres.__qualname__.startswith(pool_check.__name__)


class QueryPool:
    """A pool whose connection runs ``execute``, or fails to be taken."""

    def __init__(self, *, take_error: BaseException | None = None) -> None:
        self.take_error = take_error
        self.queries: list[str] = []

    @asynccontextmanager
    async def connection(self) -> AsyncIterator["QueryPool"]:
        if self.take_error is not None:
            raise self.take_error
        yield self

    async def execute(self, query: str) -> None:
        self.queries.append(query)


async def test_pool_check_runs_select_1() -> None:
    pool = QueryPool()

    assert await pool_check(cast("AsyncConnectionPool[Conn]", pool))() is True
    assert pool.queries == ["SELECT 1"]


@pytest.mark.parametrize(
    "error",
    [psycopg.OperationalError("down"), PoolTimeout("no connection")],
    ids=["operational-error", "pool-timeout"],
)
async def test_pool_check_fails_when_the_database_is_down(error: BaseException) -> None:
    pool = QueryPool(take_error=error)

    assert await pool_check(cast("AsyncConnectionPool[Conn]", pool))() is False


async def test_a_failing_pool_makes_the_app_not_ready(make_client: ClientFactory) -> None:
    pool = QueryPool(take_error=psycopg.OperationalError("down"))
    checks = ReadinessChecks(
        postgres=pool_check(cast("AsyncConnectionPool[Conn]", pool)), gateway=constant(True)
    )
    app: FastAPI = create_app(Settings(), checks)

    async with make_client(app) as client:
        ready = await client.get("/internal/health/ready")

    assert ready.status_code == 503
    assert ready.json()["checks"] == {"postgres": "fail", "gateway": "ok"}

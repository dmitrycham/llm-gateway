"""Shared fixtures for ai-service tests."""

import os
import uuid
from collections.abc import AsyncIterator

import psycopg
import pytest

from ai_service.gateway import CallContext, FakeGatewayClient
from db_rows import Conn, ConnectFactory
from db_settings import DatabaseSettings, load_database_settings

FROZEN_NOW = 1_000.0


@pytest.fixture
def workspace_id() -> uuid.UUID:
    return uuid.UUID("00000000-0000-0000-0000-000000000001")


@pytest.fixture
def frozen_clock(monkeypatch: pytest.MonkeyPatch) -> float:
    """Freeze the gateway clock and return the frozen ``monotonic()`` value.

    Patch the module attribute, not ``time.monotonic``: asyncio uses the latter.
    """
    monkeypatch.setattr("ai_service.gateway.models.monotonic", lambda: FROZEN_NOW)
    return FROZEN_NOW


@pytest.fixture
def call_context(workspace_id: uuid.UUID, frozen_clock: float) -> CallContext:
    # Depends on frozen_clock so the deadline is created and read with the same clock,
    # whatever order a test requests fixtures in. Otherwise a real-clock deadline read
    # against the frozen clock leaves days of budget and hides deadline regressions.
    del frozen_clock
    return CallContext.with_timeout(workspace_id, "req-1", timeout_s=30.0)


@pytest.fixture
def fake_client() -> FakeGatewayClient:
    return FakeGatewayClient()


# --- PostgreSQL, for the tests marked `db` ----------------------------------------------


@pytest.fixture
def database_settings() -> DatabaseSettings:
    return load_database_settings(os.environ)


@pytest.fixture
async def service(database_settings: DatabaseSettings) -> AsyncIterator[Conn]:
    """An ai_service connection: the upload side."""
    conn = await psycopg.AsyncConnection.connect(database_settings.url)
    yield conn
    await conn.close()


@pytest.fixture
async def connect_worker(database_settings: DatabaseSettings) -> AsyncIterator[ConnectFactory]:
    """Open ai_worker connections; all of them are closed after the test."""
    opened: list[Conn] = []

    async def open_connection() -> Conn:
        conn = await psycopg.AsyncConnection.connect(
            database_settings.worker_url, password=database_settings.worker_password
        )
        opened.append(conn)
        return conn

    yield open_connection
    for conn in opened:
        await conn.close()


@pytest.fixture
async def db(database_settings: DatabaseSettings) -> AsyncIterator[Conn]:
    """migrator in autocommit: reads and adjusts job rows outside the code under test."""
    conn = await psycopg.AsyncConnection.connect(
        database_settings.migrator_url,
        password=database_settings.migrator_password,
        autocommit=True,
    )
    yield conn
    await conn.close()


@pytest.fixture
async def empty_queue(db: Conn) -> AsyncIterator[None]:
    # claim is not scoped to a workspace: a job left by another test or run would be
    # claimed instead of this test's own.
    await db.execute("DELETE FROM ai.ingestion_jobs")
    yield
    await db.execute("DELETE FROM ai.ingestion_jobs")

"""Fixtures for HTTP API tests."""

import os
from collections.abc import AsyncIterator, Callable
from pathlib import Path
from typing import Any

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from ai_service.api import create_app
from ai_service.api.health import ReadinessChecks
from ai_service.api.settings import Settings
from uploads.fakes import FakeDb


@pytest.fixture(autouse=True)
def no_service_environment(monkeypatch: pytest.MonkeyPatch) -> None:
    """No AI_SERVICE_* setting of the machine: `Settings()` reads the environment."""
    for name in list(os.environ):
        if name.startswith("AI_SERVICE_"):
            monkeypatch.delenv(name)


async def _passing() -> bool:
    return True


@pytest.fixture
def checks() -> ReadinessChecks:
    return ReadinessChecks(postgres=_passing, gateway=_passing)


@pytest.fixture
def app(checks: ReadinessChecks) -> FastAPI:
    return create_app(Settings(), checks)


ClientFactory = Callable[[FastAPI], AsyncClient]


@pytest.fixture
def make_client() -> ClientFactory:
    # raise_app_exceptions=False: ServerErrorMiddleware re-raises after sending the 500,
    # and the test needs the response, as a real server would send it.
    def make(app: FastAPI) -> AsyncClient:
        transport = ASGITransport(app=app, raise_app_exceptions=False)
        return AsyncClient(transport=transport, base_url="http://test")

    return make


@pytest.fixture
async def client(app: FastAPI, make_client: ClientFactory) -> AsyncIterator[AsyncClient]:
    async with make_client(app) as ac:
        yield ac


UPLOAD_TOKEN = "upload-token-marker"  # noqa: S105
DATABASE_URL = "postgres://ai_service@db.test:5432/llm"


@pytest.fixture
def fake_db(monkeypatch: pytest.MonkeyPatch) -> FakeDb:
    database = FakeDb()
    database.install(monkeypatch)
    return database


@pytest.fixture
def docs_dir(tmp_path: Path) -> Path:
    directory = tmp_path / "documents"
    directory.mkdir()
    return directory


@pytest.fixture
def make_upload_app(
    fake_db: FakeDb, docs_dir: Path, checks: ReadinessChecks
) -> Callable[..., FastAPI]:
    """Build the app with real files under ``docs_dir`` and the fake database."""

    def make(**overrides: Any) -> FastAPI:  # noqa: ANN401
        values: dict[str, Any] = {
            "database_url": DATABASE_URL,
            "documents_dir": docs_dir,
            "internal_api_token": UPLOAD_TOKEN,
            **overrides,
        }
        return create_app(Settings(**values), checks, pool=fake_db.pool())

    return make


@pytest.fixture
def upload_app(make_upload_app: Callable[..., FastAPI]) -> FastAPI:
    return make_upload_app()

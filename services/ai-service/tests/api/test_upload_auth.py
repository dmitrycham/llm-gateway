"""The service token of ``/internal/v1/*``: it comes before everything else."""

import logging
from collections.abc import Callable
from pathlib import Path

import pytest
from fastapi import FastAPI

from ai_service.api import create_app
from ai_service.api.health import ReadinessChecks
from ai_service.api.settings import Settings
from uploads.fakes import FakeDb

from .conftest import UPLOAD_TOKEN, ClientFactory
from .upload_http import (
    URL,
    CountingBody,
    error_of,
    files_under,
    headers,
    post,
    upload_body,
)

MakeApp = Callable[..., FastAPI]


def assert_unauthenticated(response_status: int, response_headers: dict[str, str]) -> None:
    assert response_status == 401
    assert response_headers["www-authenticate"] == "Bearer"


@pytest.mark.parametrize(
    "authorization",
    [
        None,
        "Bearer wrong-token",
        f"Bearer {UPLOAD_TOKEN}x",
        f"Bearer {UPLOAD_TOKEN[:-1]}",
        f"Basic {UPLOAD_TOKEN}",
        UPLOAD_TOKEN,
        "Bearer",
        "Bearer ",
        "Bearer tøken",
    ],
    ids=[
        "missing",
        "wrong",
        "longer",
        "shorter",
        "basic",
        "no-scheme",
        "no-token",
        "empty-token",
        "non-ascii",
    ],
)
async def test_a_missing_or_wrong_token_is_401(
    upload_app: FastAPI,
    make_client: ClientFactory,
    docs_dir: Path,
    authorization: str | None,
) -> None:
    request_headers = headers(token=None)
    if authorization is not None:
        # latin-1, the encoding of an HTTP header, so that a non-ASCII value can be sent.
        request_headers["Authorization"] = authorization
    encoded = [(k.encode("latin-1"), v.encode("latin-1")) for k, v in request_headers.items()]

    async with make_client(upload_app) as client:
        response = await client.post(URL, content=upload_body(), headers=encoded)

    assert_unauthenticated(response.status_code, dict(response.headers))
    error = error_of(response)
    assert (error["code"], error["retryable"]) == ("unauthenticated", False)
    # Neither the token that was sent nor the configured one comes back.
    assert UPLOAD_TOKEN not in response.text


async def test_a_streaming_body_is_not_read_without_the_token(
    upload_app: FastAPI, make_client: ClientFactory, docs_dir: Path
) -> None:
    body = CountingBody([upload_body()[:20]] * 5)

    async with make_client(upload_app) as client:
        response = await post(client, body, token="wrong-token")  # noqa: S106

    assert response.status_code == 401
    assert body.consumed == 0


async def test_a_bad_token_wins_over_bad_headers_and_a_bad_body(
    upload_app: FastAPI, make_client: ClientFactory
) -> None:
    bad = {
        "X-Request-ID": "not-an-id",
        "X-Request-Deadline-Ms": "never",
        "Content-Type": "application/json",
        "Authorization": "Bearer wrong-token",
    }

    async with make_client(upload_app) as client:
        response = await client.post(URL, content=b"{", headers=bad)
        invalid_workspace = await client.post(
            "/internal/v1/workspaces/not-a-uuid/documents", content=b"{", headers=bad
        )

    assert response.status_code == 401
    assert invalid_workspace.status_code == 401


async def test_the_right_token_with_the_same_bad_headers_is_400(
    upload_app: FastAPI, make_client: ClientFactory
) -> None:
    async with make_client(upload_app) as client:
        response = await client.post(
            URL,
            content=b"{",
            headers={"Authorization": f"Bearer {UPLOAD_TOKEN}", "X-Request-ID": "not-an-id"},
        )

    assert response.status_code == 400


async def test_without_a_configured_token_every_request_is_401(
    make_upload_app: MakeApp, make_client: ClientFactory
) -> None:
    app = make_upload_app(internal_api_token=None, documents_dir=None, database_url=None)

    async with make_client(app) as client:
        response = await post(client, upload_body())
        with_empty = await post(client, upload_body(), token="")

    assert response.status_code == 401
    assert with_empty.status_code == 401


async def test_an_empty_token_variable_counts_as_unset(
    monkeypatch: pytest.MonkeyPatch, make_client: ClientFactory
) -> None:
    monkeypatch.setenv("AI_SERVICE_INTERNAL_API_TOKEN", "")

    async def passing() -> bool:
        return True

    app = create_app(Settings(), ReadinessChecks(postgres=passing, gateway=passing))
    async with make_client(app) as client:
        response = await post(client, upload_body(), token="")

    assert response.status_code == 401


async def test_the_start_without_a_token_warns_once(
    make_upload_app: MakeApp, caplog: pytest.LogCaptureFixture
) -> None:
    app = make_upload_app(internal_api_token=None, documents_dir=None, database_url=None)
    caplog.set_level(logging.WARNING)

    async with app.router.lifespan_context(app):
        pass

    warnings = [r for r in caplog.records if "INTERNAL_API_TOKEN" in r.getMessage()]
    assert len(warnings) == 1
    assert "every /internal/v1/* request is 401" in warnings[0].getMessage()


async def test_the_start_with_a_token_does_not_warn(
    upload_app: FastAPI, caplog: pytest.LogCaptureFixture
) -> None:
    caplog.set_level(logging.WARNING)

    async with upload_app.router.lifespan_context(upload_app):
        pass

    assert "INTERNAL_API_TOKEN" not in caplog.text


async def test_health_needs_no_token(upload_app: FastAPI, make_client: ClientFactory) -> None:
    async with make_client(upload_app) as client:
        live = await client.get("/internal/health/live")
        ready = await client.get("/internal/health/ready")

    assert live.status_code == 200
    assert ready.status_code == 200


async def test_a_refused_request_leaves_nothing(
    upload_app: FastAPI, make_client: ClientFactory, fake_db: FakeDb, docs_dir: Path
) -> None:
    async with make_client(upload_app) as client:
        await post(client, upload_body(), token="wrong-token")  # noqa: S106

    assert fake_db.connections == 0
    assert files_under(docs_dir) == []

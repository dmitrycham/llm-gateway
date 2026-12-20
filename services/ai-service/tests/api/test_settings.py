"""The settings of the API: defaults, limits, the upload group, and no secret in any output."""

from pathlib import Path

import pytest
from pydantic import SecretStr, ValidationError

from ai_service.api.settings import Settings

# Not real secrets: markers to search for in every output.
TOKEN = "token-marker-value"  # noqa: S105
PASSWORD = "password-marker-value"  # noqa: S105
URL = "postgres://ai_service@db.test:5432/llm"

DATABASE_URL = "AI_SERVICE_DATABASE_URL"
DOCUMENTS_DIR = "AI_SERVICE_DOCUMENTS_DIR"
TOKEN_VARIABLE = "AI_SERVICE_INTERNAL_API_TOKEN"  # noqa: S105
UPLOAD = {DATABASE_URL: URL, DOCUMENTS_DIR: "/data/documents", TOKEN_VARIABLE: TOKEN}


def load(monkeypatch: pytest.MonkeyPatch, **environ: str) -> Settings:
    for name, value in environ.items():
        monkeypatch.setenv(name, value)
    return Settings()


def refused(monkeypatch: pytest.MonkeyPatch, **environ: str) -> str:
    """Return the text of the start-up error, which reaches the log."""
    with pytest.raises(ValidationError) as raised:
        load(monkeypatch, **environ)
    return str(raised.value)


def test_nothing_set_is_valid_and_has_no_upload(monkeypatch: pytest.MonkeyPatch) -> None:
    # The schema export and the k3s pods start like this.
    settings = load(monkeypatch)

    assert settings.database_url is None
    assert settings.documents_dir is None
    assert settings.internal_api_token is None
    assert settings.db_pool_max_size == 20
    assert settings.max_deadline_ms == 60_000
    assert settings.upload_max_bytes == 10 * 1024 * 1024
    assert settings.upload_max_active_jobs == 3


def test_every_value_is_read_from_its_variable(monkeypatch: pytest.MonkeyPatch) -> None:
    settings = load(
        monkeypatch,
        **UPLOAD,
        AI_SERVICE_DB_POOL_MAX_SIZE="7",
        AI_SERVICE_MAX_DEADLINE_MS="1500",
        AI_SERVICE_UPLOAD_MAX_BYTES="2048",
        AI_SERVICE_UPLOAD_MAX_ACTIVE_JOBS="5",
    )

    assert settings.database_url == URL
    assert settings.documents_dir == Path("/data/documents")
    assert settings.internal_api_token is not None
    assert settings.internal_api_token.get_secret_value() == TOKEN
    assert settings.db_pool_max_size == 7
    assert settings.max_deadline_ms == 1500
    assert settings.upload_max_bytes == 2048
    assert settings.upload_max_active_jobs == 5


@pytest.mark.parametrize(
    "variable",
    [
        "AI_SERVICE_DB_POOL_MAX_SIZE",
        "AI_SERVICE_MAX_DEADLINE_MS",
        "AI_SERVICE_UPLOAD_MAX_BYTES",
        "AI_SERVICE_UPLOAD_MAX_ACTIVE_JOBS",
    ],
)
@pytest.mark.parametrize("value", ["0", "-1", "many", "1.5"])
def test_a_limit_below_one_or_not_a_number_is_refused(
    monkeypatch: pytest.MonkeyPatch, variable: str, value: str
) -> None:
    message = refused(monkeypatch, **{variable: value})

    assert variable.removeprefix("AI_SERVICE_").lower() in message


@pytest.mark.parametrize("variable", [DOCUMENTS_DIR, TOKEN_VARIABLE, DATABASE_URL])
def test_the_directory_without_the_url_or_the_token_stops_the_start(
    monkeypatch: pytest.MonkeyPatch, variable: str
) -> None:
    environ = {name: value for name, value in UPLOAD.items() if name != variable}
    if variable == DOCUMENTS_DIR:
        # Without the directory nothing else is required.
        assert load(monkeypatch, **environ).documents_dir is None
        return

    message = refused(monkeypatch, **environ)

    assert variable.removeprefix("AI_SERVICE_").lower() in message
    assert TOKEN not in message


@pytest.mark.parametrize("variable", [DOCUMENTS_DIR, TOKEN_VARIABLE])
def test_an_empty_directory_or_token_means_unset(
    monkeypatch: pytest.MonkeyPatch, variable: str
) -> None:
    environ = {name: value for name, value in UPLOAD.items() if name != variable}
    # An empty directory would be the working directory; an empty token would match an empty one.
    monkeypatch.setenv(variable, "")
    if variable == DOCUMENTS_DIR:
        settings = load(monkeypatch, **environ)
        assert settings.documents_dir is None
    else:
        settings = load(monkeypatch, **{DATABASE_URL: URL})
        assert settings.internal_api_token is None


def test_an_empty_directory_with_the_token_and_url_is_valid(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    settings = load(monkeypatch, **{**UPLOAD, DOCUMENTS_DIR: ""})

    assert settings.documents_dir is None


def test_an_empty_token_with_a_directory_stops_the_start(monkeypatch: pytest.MonkeyPatch) -> None:
    message = refused(monkeypatch, **{**UPLOAD, TOKEN_VARIABLE: ""})

    assert "internal_api_token" in message


@pytest.mark.parametrize(
    "token",
    ["has space", "tab\there", "line\nbreak", "tøken", "токен"],
    ids=["space", "tab", "newline", "latin", "cyrillic"],
)
def test_a_token_that_a_header_cannot_carry_is_refused_without_quoting_it(
    monkeypatch: pytest.MonkeyPatch, token: str
) -> None:
    message = refused(monkeypatch, **{TOKEN_VARIABLE: token})

    assert "internal_api_token must be printable ASCII without spaces" in message
    assert token not in message


@pytest.mark.parametrize(
    "url",
    [
        f"postgres://user:{PASSWORD}@@host/db",
        f"postgres://user:pa@{PASSWORD}@host/db",
        f"not a url {PASSWORD}",
    ],
    ids=["double-at", "at-in-password", "not-a-url"],
)
def test_a_bad_url_is_refused_without_quoting_it(monkeypatch: pytest.MonkeyPatch, url: str) -> None:
    message = refused(monkeypatch, **{DATABASE_URL: url})

    assert PASSWORD not in message
    assert "database_url" in message


def test_an_empty_url_is_refused(monkeypatch: pytest.MonkeyPatch) -> None:
    assert "database_url" in refused(monkeypatch, **{DATABASE_URL: ""})


def test_a_token_with_a_nul_is_refused_without_quoting_it() -> None:
    # Not through the environment, which cannot hold a NUL.
    with pytest.raises(ValidationError) as raised:
        Settings(internal_api_token=SecretStr(f"{TOKEN}\x00"))

    assert "internal_api_token must be printable ASCII without spaces" in str(raised.value)
    assert TOKEN not in str(raised.value)


def test_the_url_and_the_token_are_in_no_repr_or_dump(monkeypatch: pytest.MonkeyPatch) -> None:
    url = f"postgres://ai_service:{PASSWORD}@db.test:5432/llm"
    settings = load(monkeypatch, **{**UPLOAD, DATABASE_URL: url})

    for text in (repr(settings), str(settings)):
        assert TOKEN not in text
        assert PASSWORD not in text
        assert "db.test" not in text
    # A dump masks the token as well; the URL is the caller's to keep out of logs.
    assert TOKEN not in str(settings.model_dump())
    assert TOKEN not in settings.model_dump_json()

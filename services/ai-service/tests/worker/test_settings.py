"""WorkerSettings: defaults, limits, and no URL or password in an error or a repr."""

from pathlib import Path

import pytest
from pydantic import ValidationError

from ai_service.queue import QueueConfig
from ai_service.worker.settings import WorkerSettings

PASSWORD = "not-a-real-password"  # noqa: S105
URL = "postgres://ai_worker@db.test:5432/llm"
URL_WITH_PASSWORD = f"postgres://ai_worker:{PASSWORD}@db.test:5432/llm"

URL_VARIABLE = "AI_SERVICE_DATABASE_URL"
# Every duration that must be above zero.
POSITIVE = (
    "AI_SERVICE_QUEUE_LEASE_S",
    "AI_SERVICE_QUEUE_HEARTBEAT_S",
    "AI_SERVICE_QUEUE_BACKOFF_BASE_S",
    "AI_SERVICE_QUEUE_BACKOFF_CAP_S",
    "AI_SERVICE_WORKER_POLL_INTERVAL_S",
    "AI_SERVICE_WORKER_REAP_INTERVAL_S",
)
SHUTDOWN_TIMEOUT = "AI_SERVICE_WORKER_SHUTDOWN_TIMEOUT_S"

TOKEN = "token-marker"  # noqa: S105
DOCUMENTS_DIR = "AI_SERVICE_DOCUMENTS_DIR"
GATEWAY_TOKEN = "AI_SERVICE_GATEWAY_SERVICE_TOKEN"  # noqa: S105
PROVIDER = "AI_SERVICE_EMBEDDING_PROVIDER"
CHUNK_MAX = "AI_SERVICE_CHUNK_MAX_TOKENS"
CHUNK_OVERLAP = "AI_SERVICE_CHUNK_OVERLAP_TOKENS"
# Everything a worker with a job handler needs.
INDEXING = {DOCUMENTS_DIR: "/data/documents", GATEWAY_TOKEN: TOKEN, PROVIDER: "mock"}


def load(monkeypatch: pytest.MonkeyPatch, **environ: str) -> WorkerSettings:
    for name, value in {URL_VARIABLE: URL, **environ}.items():
        monkeypatch.setenv(name, value)
    return WorkerSettings()


def field_of(variable: str) -> str:
    return variable.removeprefix("AI_SERVICE_").lower()


def test_defaults(monkeypatch: pytest.MonkeyPatch) -> None:
    settings = load(monkeypatch)

    assert settings.database_url == URL
    # The queue's own defaults, so both modules describe one behaviour.
    assert settings.queue_config == QueueConfig()
    assert settings.worker_poll_interval_s == 1.0
    assert settings.worker_reap_interval_s == 30.0
    assert settings.worker_shutdown_timeout_s == 20.0


def test_reads_every_value_from_the_environment(monkeypatch: pytest.MonkeyPatch) -> None:
    values = dict(zip(POSITIVE, ("60", "5", "2", "40", "0.5", "7"), strict=True))

    settings = load(monkeypatch, **values, **{SHUTDOWN_TIMEOUT: "3.5"})

    config = settings.queue_config
    assert config.lease_duration.total_seconds() == 60
    assert config.heartbeat_interval.total_seconds() == 5
    assert config.backoff_base.total_seconds() == 2
    assert config.backoff_cap.total_seconds() == 40
    assert settings.worker_poll_interval_s == 0.5
    assert settings.worker_reap_interval_s == 7
    assert settings.worker_shutdown_timeout_s == 3.5


def test_rejects_a_missing_database_url() -> None:
    with pytest.raises(ValidationError, match="database_url") as caught:
        WorkerSettings()

    assert [error["type"] for error in caught.value.errors()] == ["missing"]


def test_rejects_an_empty_database_url(monkeypatch: pytest.MonkeyPatch) -> None:
    with pytest.raises(ValidationError, match="database_url"):
        load(monkeypatch, **{URL_VARIABLE: ""})


@pytest.mark.parametrize(
    "url",
    [
        f"postgres://ai_worker:{PASSWORD}%zz@db.test:5432/llm",
        f"postgres://ai_worker:{PASSWORD}@db.test:5432/llm?no_such_option=1",
        f"host=db.test user=ai_worker password={PASSWORD} no_such_option=1",
        # It parses, with the host SECOND@db.invalid: connection errors would quote that.
        "postgres://ai_worker:FIRST@SECOND@db.invalid:5432/llm",
        # These parse too: the host is SECOND or ai_worker, the rest is the port or the database.
        "postgres://ai_worker:FIRST@SECOND/THIRD@db.invalid:5432/llm",
        "postgres://ai_worker:FIRST@SECOND:THIRD@db.invalid:5432/llm",
        "postgres://ai_worker:FIRST/SECOND@db.invalid:5432/llm",
        "postgres://ai_worker:FIRST/@SECOND@db.invalid:5432/llm",
    ],
    ids=[
        "percent-encoding",
        "unknown-option",
        "unknown-keyword",
        "unescaped-at",
        "unescaped-at-slash",
        "unescaped-at-colon",
        "unescaped-slash",
        "unescaped-slash-at",
    ],
)
def test_rejects_a_malformed_database_url_without_showing_it(
    monkeypatch: pytest.MonkeyPatch, url: str
) -> None:
    with pytest.raises(ValidationError, match="database_url") as caught:
        load(monkeypatch, **{URL_VARIABLE: url})

    # libpq quotes the part it cannot parse.
    parts = (PASSWORD, "%zz", "no_such_option", "ai_worker", "db.test", "5432")
    for text in (str(caught.value), repr(caught.value)):
        for part in (*parts, "FIRST", "SECOND", "THIRD", "db.invalid"):
            assert part not in text


@pytest.mark.parametrize(
    "url",
    [
        f"{URL}?sslmode=verify-full&sslrootcert=/etc/postgres-ca/ca.crt&connect_timeout=3",
        f"{URL}?sslmode=disable&connect_timeout=3",
        # A password with its special characters encoded.
        "postgres://ai_worker:p%40ss%25@db.test/llm",
        "postgres://ai_worker:FIRST%40SECOND@db.invalid:5432/llm",
        "postgres://ai_worker:FIRST%2FSECOND@db.invalid:5432/llm",
        # libpq reads these two as part of the password without an escape.
        "postgres://ai_worker:FIRST:SECOND@db.invalid:5432/llm",
        "postgres://ai_worker:FIRST?SECOND@db.invalid:5432/llm",
        "host=db.test user=ai_worker dbname=llm",
    ],
    ids=[
        "chart",
        "compose",
        "encoded-password",
        "encoded-at",
        "encoded-slash",
        "colon",
        "question-mark",
        "keywords",
    ],
)
def test_accepts_a_valid_database_url(monkeypatch: pytest.MonkeyPatch, url: str) -> None:
    assert load(monkeypatch, **{URL_VARIABLE: url}).database_url == url


@pytest.mark.parametrize("variable", POSITIVE)
@pytest.mark.parametrize("value", ["0", "-1", "inf", "nan", "86401"])
def test_rejects_an_unusable_duration(
    monkeypatch: pytest.MonkeyPatch, variable: str, value: str
) -> None:
    with pytest.raises(ValidationError, match=field_of(variable)):
        load(monkeypatch, **{variable: value})


@pytest.mark.parametrize("value", ["-0.1", "inf", "nan", "86401"])
def test_rejects_an_unusable_shutdown_timeout(monkeypatch: pytest.MonkeyPatch, value: str) -> None:
    with pytest.raises(ValidationError, match=field_of(SHUTDOWN_TIMEOUT)):
        load(monkeypatch, **{SHUTDOWN_TIMEOUT: value})


def test_accepts_a_zero_shutdown_timeout(monkeypatch: pytest.MonkeyPatch) -> None:
    assert load(monkeypatch, **{SHUTDOWN_TIMEOUT: "0"}).worker_shutdown_timeout_s == 0


def test_rejects_a_heartbeat_above_half_the_lease_at_construction(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    with pytest.raises(ValidationError, match="heartbeat_interval must be at most half"):
        load(monkeypatch, AI_SERVICE_QUEUE_LEASE_S="10", AI_SERVICE_QUEUE_HEARTBEAT_S="5.1")


def test_accepts_a_heartbeat_of_exactly_half_the_lease(monkeypatch: pytest.MonkeyPatch) -> None:
    settings = load(monkeypatch, AI_SERVICE_QUEUE_LEASE_S="10", AI_SERVICE_QUEUE_HEARTBEAT_S="5")

    assert settings.queue_heartbeat_s == 5


def test_rejects_a_backoff_base_above_the_cap(monkeypatch: pytest.MonkeyPatch) -> None:
    with pytest.raises(ValidationError, match="backoff_base must not exceed backoff_cap"):
        load(monkeypatch, AI_SERVICE_QUEUE_BACKOFF_BASE_S="601")


@pytest.mark.parametrize(
    "environ",
    [
        {"AI_SERVICE_QUEUE_LEASE_S": "0"},
        {"AI_SERVICE_QUEUE_LEASE_S": "10", "AI_SERVICE_QUEUE_HEARTBEAT_S": "9"},
    ],
    # The second fails in the model validator, whose input is the whole model.
    ids=["field", "model"],
)
def test_validation_error_never_shows_the_url(
    monkeypatch: pytest.MonkeyPatch, environ: dict[str, str]
) -> None:
    with pytest.raises(ValidationError) as caught:
        load(monkeypatch, **{URL_VARIABLE: URL_WITH_PASSWORD}, **environ)

    for text in (str(caught.value), repr(caught.value)):
        assert PASSWORD not in text
        assert "db.test" not in text


def test_repr_never_shows_the_url(monkeypatch: pytest.MonkeyPatch) -> None:
    settings = load(monkeypatch, **{URL_VARIABLE: URL_WITH_PASSWORD})

    for text in (str(settings), repr(settings)):
        assert "queue_lease_s" in text
        assert PASSWORD not in text
        assert "db.test" not in text


# --- The indexing pipeline -------------------------------------------------------------


def test_indexing_defaults(monkeypatch: pytest.MonkeyPatch) -> None:
    settings = load(monkeypatch)

    assert settings.documents_dir is None
    assert settings.gateway_service_token is None
    assert settings.embedding_provider is None
    assert settings.gateway_url == "http://gateway:8081"
    assert settings.embedding_batch_size == 64
    assert settings.embedding_timeout_s == 60
    assert settings.chunk_max_tokens == 500
    assert settings.chunk_overlap_tokens == 80


def test_reads_the_indexing_settings_from_the_environment(monkeypatch: pytest.MonkeyPatch) -> None:
    environ = {
        "AI_SERVICE_GATEWAY_HOST": "gateway.test",
        "AI_SERVICE_GATEWAY_PORT": "9000",
        "AI_SERVICE_EMBEDDING_BATCH_SIZE": "8",
        "AI_SERVICE_EMBEDDING_TIMEOUT_S": "2.5",
        CHUNK_MAX: "200",
        CHUNK_OVERLAP: "0",
    }

    settings = load(monkeypatch, **INDEXING, **environ)

    assert settings.documents_dir == Path("/data/documents")
    assert settings.gateway_service_token is not None
    assert settings.gateway_service_token.get_secret_value() == TOKEN
    assert settings.embedding_provider == "mock"
    assert settings.gateway_url == "http://gateway.test:9000"
    assert settings.embedding_batch_size == 8
    assert settings.embedding_timeout_s == 2.5
    assert settings.chunk_max_tokens == 200
    assert settings.chunk_overlap_tokens == 0


def test_embedding_provider_is_lower_cased(monkeypatch: pytest.MonkeyPatch) -> None:
    # The gateway accepts LLM_PROVIDER=MOCK, and Compose passes the same value to the worker.
    settings = load(monkeypatch, **{**INDEXING, PROVIDER: "MOCK"})

    assert settings.embedding_provider == "mock"


def test_empty_documents_dir_is_unset(monkeypatch: pytest.MonkeyPatch) -> None:
    # Not the working directory, and nothing else is required then.
    assert load(monkeypatch, **{DOCUMENTS_DIR: ""}).documents_dir is None


@pytest.mark.parametrize("variable", [GATEWAY_TOKEN, PROVIDER])
@pytest.mark.parametrize("empty", [False, True], ids=["missing", "empty"])
def test_documents_dir_requires_the_token_and_the_provider(
    monkeypatch: pytest.MonkeyPatch, variable: str, empty: bool
) -> None:
    environ = {name: value for name, value in INDEXING.items() if name != variable}
    if empty:
        environ[variable] = ""

    with pytest.raises(ValidationError, match=f"{field_of(variable)} is required") as caught:
        load(monkeypatch, **environ)

    assert TOKEN not in str(caught.value)


@pytest.mark.parametrize(
    "token",
    [f"{TOKEN} x", f"{TOKEN}\n", f"{TOKEN}\tx", f"{TOKEN}ж"],
    ids=["space", "newline", "tab", "non-ascii"],
)
def test_rejects_a_token_that_no_header_can_carry_without_showing_it(
    monkeypatch: pytest.MonkeyPatch, token: str
) -> None:
    with pytest.raises(ValidationError, match="gateway_service_token must be") as caught:
        load(monkeypatch, **{**INDEXING, GATEWAY_TOKEN: token})

    for text in (str(caught.value), repr(caught.value)):
        assert TOKEN not in text


@pytest.mark.parametrize(
    "environ",
    [
        {CHUNK_MAX: "100", CHUNK_OVERLAP: "100"},
        {CHUNK_MAX: "100", CHUNK_OVERLAP: "101"},
        # The default overlap is 80.
        {CHUNK_MAX: "80"},
    ],
    ids=["equal", "above", "default-overlap"],
)
def test_rejects_an_overlap_that_is_not_below_the_maximum(
    monkeypatch: pytest.MonkeyPatch, environ: dict[str, str]
) -> None:
    with pytest.raises(ValidationError, match="chunk_overlap_tokens must be below"):
        load(monkeypatch, **environ)


@pytest.mark.parametrize(
    ("variable", "value"),
    [
        ("AI_SERVICE_GATEWAY_PORT", "0"),
        ("AI_SERVICE_GATEWAY_PORT", "65536"),
        ("AI_SERVICE_EMBEDDING_BATCH_SIZE", "0"),
        # The margin alone takes 2s: the gateway would get no time.
        ("AI_SERVICE_EMBEDDING_TIMEOUT_S", "2"),
        ("AI_SERVICE_EMBEDDING_TIMEOUT_S", "inf"),
        ("AI_SERVICE_EMBEDDING_TIMEOUT_S", "nan"),
        (CHUNK_MAX, "0"),
        (CHUNK_OVERLAP, "-1"),
    ],
)
def test_rejects_an_unusable_indexing_value(
    monkeypatch: pytest.MonkeyPatch, variable: str, value: str
) -> None:
    with pytest.raises(ValidationError, match=field_of(variable)):
        load(monkeypatch, **{variable: value})


def test_token_is_never_shown(monkeypatch: pytest.MonkeyPatch) -> None:
    settings = load(monkeypatch, **INDEXING)

    for text in (str(settings), repr(settings)):
        assert "gateway_service_token" in text
        assert TOKEN not in text

    # The error of a model validator, whose input is the whole model.
    with pytest.raises(ValidationError) as caught:
        load(monkeypatch, **INDEXING, **{CHUNK_MAX: "80"})
    for text in (str(caught.value), repr(caught.value)):
        assert TOKEN not in text

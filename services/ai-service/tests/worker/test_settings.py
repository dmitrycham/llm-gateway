"""WorkerSettings: defaults, limits, and no URL or password in an error or a repr."""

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

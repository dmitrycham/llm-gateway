"""When the `db` tests skip, when they fail, and that the passwords stay hidden."""

import pytest

from db_settings import (
    MIGRATOR_PASSWORD,
    MIGRATOR_URL,
    REQUIRE_DB,
    URL,
    WORKER_PASSWORD,
    WORKER_URL,
    DatabaseSettings,
    load_database_settings,
)

FULL = {
    URL: "postgres://ai_service@db:5432/llm?sslmode=disable",
    MIGRATOR_URL: "postgres://migrator@db:5432/llm?sslmode=disable",
    MIGRATOR_PASSWORD: "not-a-real-password",
    WORKER_URL: "postgres://ai_worker@db:5432/llm?sslmode=disable",
    WORKER_PASSWORD: "not-a-real-worker-password",
}


@pytest.mark.parametrize("require", [None, "1"], ids=["optional", "required"])
def test_returns_settings_when_all_variables_are_set(require: str | None) -> None:
    environ = dict(FULL) if require is None else {**FULL, REQUIRE_DB: require}

    assert load_database_settings(environ) == DatabaseSettings(
        url=FULL[URL],
        migrator_url=FULL[MIGRATOR_URL],
        migrator_password=FULL[MIGRATOR_PASSWORD],
        worker_url=FULL[WORKER_URL],
        worker_password=FULL[WORKER_PASSWORD],
    )


@pytest.mark.parametrize(
    ("unset", "require"),
    [
        ([URL, MIGRATOR_URL, MIGRATOR_PASSWORD, WORKER_URL, WORKER_PASSWORD], None),
        ([MIGRATOR_URL, MIGRATOR_PASSWORD, WORKER_URL, WORKER_PASSWORD], None),
        ([MIGRATOR_PASSWORD], None),
        ([WORKER_URL, WORKER_PASSWORD], None),
        ([WORKER_PASSWORD], None),
        ([URL], "0"),
    ],
    ids=[
        "none-set",
        "only-ai-service",
        "no-migrator-password",
        "no-worker",
        "no-worker-password",
        "require-0",
    ],
)
def test_skips_when_a_variable_is_missing(unset: list[str], require: str | None) -> None:
    environ = {name: value for name, value in FULL.items() if name not in unset}
    if require is not None:
        environ[REQUIRE_DB] = require

    with pytest.raises(pytest.skip.Exception) as exc_info:
        load_database_settings(environ)
    for name in unset:
        assert name in str(exc_info.value)


@pytest.mark.parametrize(
    "unset",
    [
        [URL, MIGRATOR_URL, MIGRATOR_PASSWORD, WORKER_URL, WORKER_PASSWORD],
        [MIGRATOR_URL],
        [MIGRATOR_PASSWORD],
        [WORKER_URL],
        [WORKER_PASSWORD],
    ],
    ids=[
        "none-set",
        "no-migrator-url",
        "no-migrator-password",
        "no-worker-url",
        "no-worker-password",
    ],
)
def test_fails_when_a_variable_is_missing_and_db_is_required(unset: list[str]) -> None:
    environ = {name: value for name, value in FULL.items() if name not in unset}
    environ[REQUIRE_DB] = "1"

    with pytest.raises(pytest.fail.Exception) as exc_info:
        load_database_settings(environ)
    for name in unset:
        assert name in str(exc_info.value)


@pytest.mark.parametrize("name", [MIGRATOR_PASSWORD, WORKER_PASSWORD])
def test_empty_variable_counts_as_missing(name: str) -> None:
    with pytest.raises(pytest.skip.Exception, match=name):
        load_database_settings({**FULL, name: ""})


@pytest.mark.parametrize("name", [MIGRATOR_PASSWORD, WORKER_PASSWORD])
def test_repr_hides_passwords(name: str) -> None:
    settings = load_database_settings(FULL)

    assert FULL[name] not in repr(settings)
    assert FULL[name] not in str(settings)

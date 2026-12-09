"""Connection settings of the `db` tests, from the environment scripts/test-db.sh sets.

Without a database the tests skip, so `make test-py` and CI stay green. test-db.sh sets
AI_SERVICE_TEST_REQUIRE_DB=1: there a missing variable is a broken setup, and a skip
would hide that no DB test ran.
"""

from collections.abc import Mapping
from dataclasses import dataclass, field

import pytest

URL = "AI_SERVICE_TEST_DATABASE_URL"
MIGRATOR_URL = "AI_SERVICE_TEST_MIGRATOR_DATABASE_URL"
WORKER_URL = "AI_SERVICE_TEST_WORKER_DATABASE_URL"
# The names of the variables, not passwords.
MIGRATOR_PASSWORD = "AI_SERVICE_TEST_MIGRATOR_PASSWORD"  # noqa: S105
WORKER_PASSWORD = "AI_SERVICE_TEST_WORKER_PASSWORD"  # noqa: S105
REQUIRED = (URL, MIGRATOR_URL, MIGRATOR_PASSWORD, WORKER_URL, WORKER_PASSWORD)
REQUIRE_DB = "AI_SERVICE_TEST_REQUIRE_DB"


@dataclass(frozen=True)
class DatabaseSettings:
    url: str
    migrator_url: str
    # Not in the URL: PGPASSWORD holds the ai_service password. repr=False keeps it out
    # of pytest output, which prints fixture values in tracebacks.
    migrator_password: str = field(repr=False)
    # ai_worker, the indexing worker's role: the queue tests claim, heartbeat and reap
    # as it. Its password is passed like the migrator one, for the same reason.
    worker_url: str
    worker_password: str = field(repr=False)


def load_database_settings(environ: Mapping[str, str]) -> DatabaseSettings:
    """Return the settings, or skip the test (fail it under REQUIRE_DB) if one is unset."""
    missing = [name for name in REQUIRED if not environ.get(name)]
    if missing:
        message = f"{', '.join(missing)} not set (make test-db sets them)"
        if environ.get(REQUIRE_DB, "") not in ("", "0"):
            pytest.fail(f"{REQUIRE_DB} is set, but {message}", pytrace=False)
        pytest.skip(message)
    return DatabaseSettings(
        url=environ[URL],
        migrator_url=environ[MIGRATOR_URL],
        migrator_password=environ[MIGRATOR_PASSWORD],
        worker_url=environ[WORKER_URL],
        worker_password=environ[WORKER_PASSWORD],
    )

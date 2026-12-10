"""Worker settings, read from environment variables with the ``AI_SERVICE_`` prefix."""

from datetime import timedelta
from typing import Annotated, Self

from psycopg import ProgrammingError
from psycopg.conninfo import conninfo_to_dict
from pydantic import Field, field_validator, model_validator
from pydantic_settings import BaseSettings, SettingsConfigDict

from ai_service.queue import QueueConfig

DAY_S = 86_400.0

type Seconds = Annotated[float, Field(gt=0, le=DAY_S, allow_inf_nan=False)]


class WorkerSettings(BaseSettings):
    # No env_file, as in ai_service.api.settings. hide_input_in_errors: a start-up error
    # goes to the log, and a URL may hold a password although it should not.
    model_config = SettingsConfigDict(
        env_prefix="AI_SERVICE_", frozen=True, hide_input_in_errors=True
    )

    # Connects as ai_worker. No password in the URL: libpq reads PGPASSWORD.
    database_url: str = Field(min_length=1, repr=False)

    # max_attempts is not here: only enqueue uses it, and the worker never enqueues.
    queue_lease_s: Seconds = 300.0
    queue_heartbeat_s: Seconds = 30.0
    queue_backoff_base_s: Seconds = 10.0
    queue_backoff_cap_s: Seconds = 600.0

    worker_poll_interval_s: Seconds = 1.0
    worker_reap_interval_s: Seconds = 30.0
    # How long a running job may go on after SIGTERM. The grace periods in compose.yaml
    # and the Helm chart (_helpers.tpl) are built on it.
    worker_shutdown_timeout_s: float = Field(default=20.0, ge=0, le=DAY_S, allow_inf_nan=False)

    @field_validator("database_url")
    @classmethod
    def _database_url_parses(cls, value: str) -> str:
        # Here and not at the first connect: libpq quotes the broken part of the URL in its
        # message, and the loops would log it on every try.
        try:
            fields = conninfo_to_dict(value)
        except ProgrammingError:
            raise ValueError("not a valid PostgreSQL connection URL") from None
        # With an unescaped "@", "/" or ":" in the password, libpq takes part of it for the
        # host, port or database name, and connection errors quote those. The "@" that was
        # meant to end the password then always lands in one of the other fields.
        if any("@" in str(v) for k, v in fields.items() if k not in ("user", "password")):
            raise ValueError("unexpected '@': percent-encode the user and the password")
        return value

    @property
    def queue_config(self) -> QueueConfig:
        return QueueConfig(
            lease_duration=timedelta(seconds=self.queue_lease_s),
            heartbeat_interval=timedelta(seconds=self.queue_heartbeat_s),
            backoff_base=timedelta(seconds=self.queue_backoff_base_s),
            backoff_cap=timedelta(seconds=self.queue_backoff_cap_s),
        )

    @model_validator(mode="after")
    def _queue_config_is_valid(self) -> Self:
        # QueueConfig checks the values against each other; fail at start-up, not at use.
        _ = self.queue_config
        return self

"""Service settings, read from environment variables with the ``AI_SERVICE_`` prefix."""

from pathlib import Path
from typing import Self

from pydantic import Field, SecretStr, ValidationInfo, field_validator, model_validator
from pydantic_settings import BaseSettings, SettingsConfigDict

from ai_service.settings_checks import check_database_url, check_header_token


class Settings(BaseSettings):
    # No env_file on purpose: Compose and Helm pass the environment; a stray dotenv file
    # must never change how the service runs. hide_input_in_errors: a start-up error goes to
    # the log, and a URL may hold a password although it should not.
    model_config = SettingsConfigDict(
        env_prefix="AI_SERVICE_", frozen=True, hide_input_in_errors=True
    )

    postgres_host: str = "postgres"
    postgres_port: int = Field(default=5432, ge=1, le=65535)
    # Internal listener of the Go Gateway (gateway.yaml, :8081).
    gateway_host: str = "gateway"
    gateway_port: int = Field(default=8081, ge=1, le=65535)
    # Redis is optional (spec 9.3): unset means no query cache and no readiness check.
    redis_host: str | None = None
    redis_port: int = Field(default=6379, ge=1, le=65535)
    readiness_timeout_s: float = Field(default=1.0, gt=0, le=10)

    # Connects as ai_service. No password in the URL: libpq reads PGPASSWORD. Unset means no
    # connection pool, as in the k3s pods and the schema export.
    database_url: str | None = Field(default=None, min_length=1, repr=False)
    db_pool_max_size: int = Field(default=20, ge=1)
    # Root of the source files, the volume shared with ai-worker. Unset: uploads are refused.
    documents_dir: Path | None = None
    # What callers send to /internal/v1/*. Not the gateway's token: a caller of ai-service
    # must not get access to the gateway with it. Unset: every call is 401.
    internal_api_token: SecretStr | None = None
    max_deadline_ms: int = Field(default=60_000, ge=1)
    upload_max_bytes: int = Field(default=10 * 1024 * 1024, ge=1)
    # Active indexing jobs per workspace.
    upload_max_active_jobs: int = Field(default=3, ge=1)

    # What ai-service sends to the gateway: its GATEWAY_SERVICE_TOKEN. Unset: no answers, and
    # chat/generate is 503.
    gateway_service_token: SecretStr | None = None
    # Picks the embedding profile, and must be the gateway's LLM_PROVIDER.
    embedding_provider: str | None = None
    # Most chunks in the prompt. At most 10: the source map must fit the gateway's limit of
    # 16 KiB, and a source with the longest title takes about 1.4 KiB of it.
    context_top_n: int = Field(default=6, ge=1, le=10)
    # Estimated tokens of all chunks together.
    context_max_tokens: int = Field(default=3000, ge=1)
    history_max_messages: int = Field(default=6, ge=0)
    answer_max_output_tokens: int = Field(default=800, ge=1)

    @field_validator(
        "documents_dir",
        "internal_api_token",
        "gateway_service_token",
        "embedding_provider",
        mode="before",
    )
    @classmethod
    def _empty_is_unset(cls, value: object) -> object:
        # Path("") would be the working directory, and an empty token would match an empty one.
        return None if value == "" else value

    @field_validator("embedding_provider")
    @classmethod
    def _embedding_provider_is_lower_case(cls, value: str | None) -> str | None:
        # The gateway lower-cases LLM_PROVIDER too, and Compose passes one value to both.
        return None if value is None else value.lower()

    @field_validator("database_url")
    @classmethod
    def _database_url_parses(cls, value: str | None) -> str | None:
        return None if value is None else check_database_url(value)

    @field_validator("internal_api_token", "gateway_service_token")
    @classmethod
    def _token_fits_a_header(
        cls, value: SecretStr | None, info: ValidationInfo
    ) -> SecretStr | None:
        if value is not None:
            check_header_token(info.field_name or "the token", value.get_secret_value())
        return value

    @property
    def gateway_url(self) -> str:
        return f"http://{self.gateway_host}:{self.gateway_port}"

    @model_validator(mode="after")
    def _uploads_have_their_settings(self) -> Self:
        if self.documents_dir is None:
            return self
        if self.database_url is None:
            raise ValueError("documents_dir is set, so database_url is required")
        if self.internal_api_token is None:
            raise ValueError("documents_dir is set, so internal_api_token is required")
        return self

    @model_validator(mode="after")
    def _answers_have_their_settings(self) -> Self:
        if self.gateway_service_token is None:
            return self
        if self.database_url is None:
            raise ValueError("gateway_service_token is set, so database_url is required")
        if self.internal_api_token is None:
            raise ValueError("gateway_service_token is set, so internal_api_token is required")
        if self.embedding_provider is None:
            raise ValueError("gateway_service_token is set, so embedding_provider is required")
        return self

"""The settings of the answers (chat/generate): defaults, limits, the group, and no secret."""

import pytest
from pydantic import ValidationError

from ai_service.api.settings import Settings

# Not real secrets: markers to search for in every output.
TOKEN = "token-marker-value"  # noqa: S105
GATEWAY_TOKEN = "gateway-token-marker"  # noqa: S105
URL = "postgres://ai_service@db.test:5432/llm"

DATABASE_URL = "AI_SERVICE_DATABASE_URL"
TOKEN_VARIABLE = "AI_SERVICE_INTERNAL_API_TOKEN"  # noqa: S105
GATEWAY_TOKEN_VARIABLE = "AI_SERVICE_GATEWAY_SERVICE_TOKEN"  # noqa: S105
PROVIDER = "AI_SERVICE_EMBEDDING_PROVIDER"
ANSWERS = {
    DATABASE_URL: URL,
    TOKEN_VARIABLE: TOKEN,
    GATEWAY_TOKEN_VARIABLE: GATEWAY_TOKEN,
    PROVIDER: "mock",
}


def load(monkeypatch: pytest.MonkeyPatch, **environ: str) -> Settings:
    for name, value in environ.items():
        monkeypatch.setenv(name, value)
    return Settings()


def refused(monkeypatch: pytest.MonkeyPatch, **environ: str) -> str:
    """Return the text of the start-up error, which reaches the log."""
    with pytest.raises(ValidationError) as raised:
        load(monkeypatch, **environ)
    return str(raised.value)


def test_the_answer_settings_have_their_defaults(monkeypatch: pytest.MonkeyPatch) -> None:
    settings = load(monkeypatch, **ANSWERS)

    assert settings.gateway_service_token is not None
    assert settings.gateway_service_token.get_secret_value() == GATEWAY_TOKEN
    assert settings.embedding_provider == "mock"
    assert settings.context_top_n == 6
    assert settings.context_max_tokens == 3000
    assert settings.history_max_messages == 6
    assert settings.answer_max_output_tokens == 800


def test_without_the_gateway_token_nothing_of_the_answers_is_required(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    settings = load(monkeypatch)

    assert settings.gateway_service_token is None
    assert settings.embedding_provider is None


def test_every_answer_value_is_read_from_its_variable(monkeypatch: pytest.MonkeyPatch) -> None:
    settings = load(
        monkeypatch,
        **ANSWERS,
        AI_SERVICE_CONTEXT_TOP_N="9",
        AI_SERVICE_CONTEXT_MAX_TOKENS="1234",
        AI_SERVICE_HISTORY_MAX_MESSAGES="2",
        AI_SERVICE_ANSWER_MAX_OUTPUT_TOKENS="321",
    )

    assert settings.context_top_n == 9
    assert settings.context_max_tokens == 1234
    assert settings.history_max_messages == 2
    assert settings.answer_max_output_tokens == 321


@pytest.mark.parametrize(
    ("variable", "value", "valid"),
    [
        ("AI_SERVICE_CONTEXT_TOP_N", "0", False),
        ("AI_SERVICE_CONTEXT_TOP_N", "1", True),
        ("AI_SERVICE_CONTEXT_TOP_N", "10", True),
        # The source map must fit the gateway's limit of 16 KiB.
        ("AI_SERVICE_CONTEXT_TOP_N", "11", False),
        ("AI_SERVICE_CONTEXT_TOP_N", "many", False),
        ("AI_SERVICE_CONTEXT_MAX_TOKENS", "0", False),
        ("AI_SERVICE_CONTEXT_MAX_TOKENS", "1", True),
        ("AI_SERVICE_HISTORY_MAX_MESSAGES", "-1", False),
        ("AI_SERVICE_HISTORY_MAX_MESSAGES", "0", True),
        ("AI_SERVICE_ANSWER_MAX_OUTPUT_TOKENS", "0", False),
        ("AI_SERVICE_ANSWER_MAX_OUTPUT_TOKENS", "1", True),
        ("AI_SERVICE_ANSWER_MAX_OUTPUT_TOKENS", "1.5", False),
    ],
)
def test_the_limits_of_the_answer_values(
    monkeypatch: pytest.MonkeyPatch, variable: str, value: str, valid: bool
) -> None:
    environ = {**ANSWERS, variable: value}

    if valid:
        load(monkeypatch, **environ)
    else:
        assert variable.removeprefix("AI_SERVICE_").lower() in refused(monkeypatch, **environ)


@pytest.mark.parametrize("variable", [DATABASE_URL, TOKEN_VARIABLE, PROVIDER])
def test_the_gateway_token_without_the_rest_stops_the_start(
    monkeypatch: pytest.MonkeyPatch, variable: str
) -> None:
    environ = {name: value for name, value in ANSWERS.items() if name != variable}

    message = refused(monkeypatch, **environ)

    assert variable.removeprefix("AI_SERVICE_").lower() in message
    assert GATEWAY_TOKEN not in message
    assert TOKEN not in message


def test_an_empty_gateway_token_means_unset(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv(GATEWAY_TOKEN_VARIABLE, "")

    settings = load(
        monkeypatch, **{k: v for k, v in ANSWERS.items() if k != GATEWAY_TOKEN_VARIABLE}
    )

    assert settings.gateway_service_token is None


def test_an_empty_provider_is_unset_so_the_gateway_token_stops_the_start(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv(PROVIDER, "")

    message = refused(monkeypatch, **{k: v for k, v in ANSWERS.items() if k != PROVIDER})

    assert "embedding_provider" in message


def test_an_empty_provider_without_the_gateway_token_is_valid(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv(PROVIDER, "")

    assert load(monkeypatch).embedding_provider is None


@pytest.mark.parametrize(("value", "expected"), [("MOCK", "mock"), ("Ollama", "ollama")])
def test_the_provider_is_lower_cased_like_the_gateways(
    monkeypatch: pytest.MonkeyPatch, value: str, expected: str
) -> None:
    assert load(monkeypatch, **{**ANSWERS, PROVIDER: value}).embedding_provider == expected


@pytest.mark.parametrize(
    "token",
    ["has space", "tab\there", "line\nbreak", "tøken", "токен"],
    ids=["space", "tab", "newline", "latin", "cyrillic"],
)
def test_a_gateway_token_that_a_header_cannot_carry_is_refused_without_quoting_it(
    monkeypatch: pytest.MonkeyPatch, token: str
) -> None:
    message = refused(monkeypatch, **{**ANSWERS, GATEWAY_TOKEN_VARIABLE: token})

    assert "gateway_service_token must be printable ASCII without spaces" in message
    assert token not in message


def test_the_gateway_token_is_in_no_repr_dump_or_error(monkeypatch: pytest.MonkeyPatch) -> None:
    settings = load(monkeypatch, **ANSWERS)

    for text in (repr(settings), str(settings), str(settings.model_dump())):
        assert GATEWAY_TOKEN not in text
    assert GATEWAY_TOKEN not in settings.model_dump_json()
    assert settings.gateway_url == "http://gateway:8081"

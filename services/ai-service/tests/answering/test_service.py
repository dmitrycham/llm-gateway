"""``AnswerService``: the steps of one answer, with a fake pool, a fake store and a fake gateway."""

import uuid
from typing import Any

import pytest

from ai_service.answering.service import (
    AnswerError,
    AnswerService,
    EmbeddingProfileError,
    Question,
    Tokens,
)
from ai_service.gateway import (
    CallContext,
    ChatMessage,
    ChatRequest,
    ChatResult,
    EmbedRequest,
    GatewayError,
    GatewayTimeoutError,
    IdempotencyHashes,
    LookupRequest,
    Operation,
    Usage,
)
from ai_service.gateway.fake import FAKE_ANSWER, FAKE_CHAT_MODEL, FAKE_PROVIDER

from .fakes import DIMENSIONS, PROFILE, Env, found, make_env

SITE = uuid.UUID("00000000-0000-0000-0000-0000000000a5")
KEY_HASH = "a" * 64
REQUEST_HASH = "b" * 64
MESSAGE = "How long does the refund take?"


@pytest.fixture
def env(monkeypatch: pytest.MonkeyPatch) -> Env:
    return make_env(monkeypatch)


def service(env: Env, **changes: Any) -> AnswerService:  # noqa: ANN401
    values: dict[str, Any] = {
        "provider": PROFILE.provider,
        "top_n": 6,
        "context_max_tokens": 3000,
        "max_output_tokens": 800,
        **changes,
    }
    return AnswerService(env.pool.as_pool(), env.gateway, **values)


def question(
    context: CallContext, *, message: str = MESSAGE, history: list[ChatMessage] | None = None
) -> Question:
    return Question(
        context=context,
        site_id=SITE,
        idempotency=IdempotencyHashes(key_hash=KEY_HASH, request_hash=REQUEST_HASH),
        message=message,
        history=history or [],
    )


def source_map_of(*numbers: int) -> dict[str, Any]:
    return {
        "sources": {
            f"S{i}": {
                "document_id": str(uuid.UUID(int=n)),
                "version_id": str(uuid.UUID(int=n + 100)),
                "chunk_id": str(uuid.UUID(int=n + 200)),
                "title_at_generation": f"Title {n}",
            }
            for i, n in enumerate(numbers, start=1)
        }
    }


def stored_result(**changes: Any) -> ChatResult:  # noqa: ANN401
    values: dict[str, Any] = {
        "content": "Stored answer [S1].",
        "provider": "stored-provider",
        "model": "stored-model",
        "usage": Usage(input_tokens=30, output_tokens=5, cache_write_tokens=2, cache_read_tokens=3),
        "usage_source": "provider",
        "finish_reason": "stop",
        "latency_ms": 12,
        "replayed": True,
        "client_metadata": source_map_of(9),
        **changes,
    }
    return ChatResult(**values)


# --- The flow --------------------------------------------------------------------------


async def test_a_new_answer_calls_lookup_then_embed_then_generate(
    env: Env, call_context: CallContext
) -> None:
    answer = await service(env).answer(question(call_context))

    assert [type(call) for call in env.gateway.calls] == [LookupRequest, EmbedRequest, ChatRequest]
    assert answer.checked.grounding == "cited"
    assert answer.checked.text == FAKE_ANSWER
    (citation,) = answer.checked.citations
    chunk = found()
    assert citation.label == "S1"
    assert (citation.source.document_id, citation.source.version_id) == (
        chunk.document_id,
        chunk.version_id,
    )
    assert citation.source.chunk_id == chunk.chunk_id
    assert citation.source.title_at_generation == "Return policy"
    assert (answer.replayed, answer.provider, answer.model) == (
        False,
        FAKE_PROVIDER,
        FAKE_CHAT_MODEL,
    )
    assert answer.finish_reason == "stop"
    assert answer.sources == 1


async def test_lookup_and_generate_carry_the_hashes_the_site_and_the_source_map(
    env: Env, call_context: CallContext
) -> None:
    await service(env, max_output_tokens=321).answer(question(call_context))

    lookup, embed, chat = env.gateway.calls
    assert isinstance(lookup, LookupRequest)
    assert lookup.idempotency == IdempotencyHashes(key_hash=KEY_HASH, request_hash=REQUEST_HASH)
    assert isinstance(embed, EmbedRequest)
    assert embed.operation == Operation.EMBED_QUERY
    assert embed.texts == [MESSAGE]
    assert isinstance(chat, ChatRequest)
    assert chat.operation == Operation.GENERATE
    assert chat.site_id == SITE
    assert chat.idempotency == lookup.idempotency
    assert chat.max_output_tokens == 321
    assert chat.temperature is None
    chunk = found()
    assert chat.client_metadata == {
        "sources": {
            "S1": {
                "document_id": str(chunk.document_id),
                "version_id": str(chunk.version_id),
                "chunk_id": str(chunk.chunk_id),
                "title_at_generation": "Return policy",
            }
        }
    }
    assert [m.role for m in chat.messages] == ["system", "user"]
    assert "[S1] Return policy\nRefunds." in chat.messages[-1].content
    # One deadline for all calls.
    assert lookup.context == embed.context == chat.context == call_context


async def test_the_search_uses_the_profile_the_vector_and_the_workspace(
    env: Env, call_context: CallContext, workspace_id: uuid.UUID
) -> None:
    await service(env, top_n=4).answer(question(call_context))

    (search,) = env.store.searches
    embed = env.gateway.requests_of(EmbedRequest)[0]
    expected_vector = (await env.gateway.embed(embed)).vectors[0]
    assert search.profile_id == PROFILE.id
    assert search.query == expected_vector
    assert search.limit == 4
    assert search.workspace == str(workspace_id)
    assert env.store.profile_workspaces == [str(workspace_id)]


async def test_usage_of_a_new_answer_adds_the_embedding_and_the_generation(
    env: Env, call_context: CallContext
) -> None:
    answer = await service(env).answer(question(call_context))

    chat = env.gateway.requests_of(ChatRequest)[0]
    generated = sum(len(m.content.split()) for m in chat.messages)
    embedded = len(MESSAGE.split())
    assert answer.answer_usage.input_tokens == generated
    assert answer.request_usage == Tokens(generated + embedded, answer.answer_usage.output_tokens)
    assert answer.answer_usage.output_tokens > 0


async def test_the_latencies_of_a_new_answer_are_measured(
    env: Env, call_context: CallContext
) -> None:
    answer = await service(env).answer(question(call_context))

    assert answer.retrieval_ms >= 0
    assert answer.llm_ms >= 0


# --- The same request again -----------------------------------------------------------


async def test_the_same_request_again_is_replayed_without_another_model_call(
    env: Env, call_context: CallContext
) -> None:
    first = await service(env).answer(question(call_context))
    env.gateway.calls.clear()

    again = await service(env).answer(question(call_context))

    assert [type(call) for call in env.gateway.calls] == [LookupRequest]
    assert env.pool.opened == 2
    assert len(env.store.searches) == 1
    assert again.replayed is True
    assert again.checked == first.checked
    assert again.request_usage == Tokens()
    assert again.answer_usage == first.answer_usage
    assert (again.retrieval_ms, again.llm_ms) == (0, 0)


async def test_a_lookup_hit_takes_its_citations_from_the_stored_source_map(
    env: Env, call_context: CallContext
) -> None:
    env.gateway.stored = stored_result()

    answer = await service(env).answer(question(call_context))

    assert [type(call) for call in env.gateway.calls] == [LookupRequest]
    assert env.pool.opened == 0
    assert env.store.searches == []
    (citation,) = answer.checked.citations
    assert citation.source.document_id == uuid.UUID(int=9)
    assert citation.source.title_at_generation == "Title 9"
    assert answer.checked.text == "Stored answer [S1]."
    assert (answer.provider, answer.model) == ("stored-provider", "stored-model")
    assert answer.replayed is True
    assert answer.request_usage == Tokens()
    # The whole input: the cached parts too (spec 6.3).
    assert answer.answer_usage == Tokens(30 + 2 + 3, 5)


async def test_a_late_replay_is_checked_against_the_source_map_of_its_answer(
    env: Env, call_context: CallContext
) -> None:
    # Another request stored its answer between our lookup and our generation.
    env.gateway.chat_changes = {
        "replayed": True,
        "content": "Theirs [S2] and [S1].",
        "client_metadata": source_map_of(5, 6),
        "usage": Usage(input_tokens=50, output_tokens=7),
    }

    answer = await service(env).answer(question(call_context))

    assert [(c.label, c.source.document_id) for c in answer.checked.citations] == [
        ("S2", uuid.UUID(int=6)),
        ("S1", uuid.UUID(int=5)),
    ]
    assert answer.sources == 2
    assert answer.replayed is True
    # The embedding only: the generation was paid for by the other request.
    assert answer.request_usage == Tokens(len(MESSAGE.split()), 0)
    assert answer.answer_usage == Tokens(50, 7)


async def test_a_label_of_our_own_search_is_unknown_in_a_late_replay(
    env: Env, call_context: CallContext
) -> None:
    env.gateway.chat_changes = {
        "replayed": True,
        "content": "Theirs [S2].",
        "client_metadata": source_map_of(5),
    }

    answer = await service(env).answer(question(call_context))

    assert answer.checked.citations == ()
    assert answer.checked.grounding == "uncited"
    assert answer.checked.text == "Theirs."


# --- The search text -------------------------------------------------------------------


async def test_the_search_text_without_history_is_the_message(
    env: Env, call_context: CallContext
) -> None:
    await service(env).answer(question(call_context))

    assert env.gateway.requests_of(EmbedRequest)[0].texts == [MESSAGE]


async def test_the_search_text_with_history_adds_the_last_user_message(
    env: Env, call_context: CallContext
) -> None:
    history = [
        ChatMessage(role="user", content="What about shipping?"),
        ChatMessage(role="assistant", content="Free [S1]."),
        ChatMessage(role="user", content="And returns?"),
        ChatMessage(role="assistant", content="Within 14 days [S1]."),
    ]

    await service(env).answer(question(call_context, history=history))

    assert env.gateway.requests_of(EmbedRequest)[0].texts == [f"And returns?\n{MESSAGE}"]
    chat = env.gateway.requests_of(ChatRequest)[0]
    # The history is in the prompt, without the labels of an earlier search.
    assert [m.content for m in chat.messages[1:-1]] == [
        "What about shipping?",
        "Free.",
        "And returns?",
        "Within 14 days.",
    ]


async def test_the_search_text_with_only_assistant_messages_is_the_message(
    env: Env, call_context: CallContext
) -> None:
    history = [ChatMessage(role="assistant", content="Hello, how can I help?")]

    await service(env).answer(question(call_context, history=history))

    assert env.gateway.requests_of(EmbedRequest)[0].texts == [MESSAGE]
    chat = env.gateway.requests_of(ChatRequest)[0]
    assert [m.role for m in chat.messages] == ["system", "user"]


# --- Exact codes -----------------------------------------------------------------------


async def test_a_chunk_that_only_the_code_search_finds_is_in_the_prompt_and_the_source_map(
    env: Env, call_context: CallContext, workspace_id: uuid.UUID
) -> None:
    env.store.code_chunks = [found(2, title="Error codes", content="P-409: the drawer is open.")]

    answer = await service(env).answer(question(call_context, message="What does P-409 mean?"))

    (search,) = env.store.code_searches
    assert search.codes == ["P-409"]
    assert search.profile_id == PROFILE.id
    assert search.workspace == str(workspace_id)
    chat = env.gateway.requests_of(ChatRequest)[0]
    assert "[S2] Error codes\nP-409: the drawer is open." in chat.messages[-1].content
    assert chat.client_metadata is not None
    assert chat.client_metadata["sources"]["S2"]["chunk_id"] == str(found(2).chunk_id)
    assert answer.sources == 2
    # The two searches share one connection: the profile and the search, as without a code.
    assert env.pool.opened == 2


async def test_a_follow_up_without_a_code_uses_the_code_of_the_previous_question(
    env: Env, call_context: CallContext
) -> None:
    history = [
        ChatMessage(role="user", content="What does D-17 mean?"),
        ChatMessage(role="assistant", content="The door is open [S1]."),
    ]

    await service(env).answer(
        question(call_context, message="And how do I fix it?", history=history)
    )

    (search,) = env.store.code_searches
    assert search.codes == ["D-17"]
    assert env.gateway.requests_of(EmbedRequest)[0].texts == [
        "What does D-17 mean?\nAnd how do I fix it?"
    ]


@pytest.mark.parametrize(
    "history",
    [
        pytest.param(
            [
                ChatMessage(role="user", content="My dryer beeps."),
                ChatMessage(role="assistant", content="It may be P-409 [S1]."),
            ],
            id="a-code-of-an-assistant-message",
        ),
        pytest.param(
            [
                ChatMessage(role="user", content="What does D-17 mean?"),
                ChatMessage(role="assistant", content="The door is open."),
                ChatMessage(role="user", content="And the warranty?"),
            ],
            id="a-code-of-an-older-question",
        ),
    ],
)
async def test_a_code_outside_the_search_text_is_not_searched(
    env: Env, call_context: CallContext, history: list[ChatMessage]
) -> None:
    await service(env).answer(question(call_context, history=history))

    assert env.store.code_searches == []
    (search,) = env.store.searches
    assert search.limit == 6


# --- The chunks ------------------------------------------------------------------------


async def test_chunks_are_selected_within_the_budget_and_the_map_names_those(
    env: Env, call_context: CallContext
) -> None:
    env.store.chunks = [found(1, tokens=40), found(2, tokens=40), found(3, tokens=40)]

    answer = await service(env, context_max_tokens=100).answer(question(call_context))

    chat = env.gateway.requests_of(ChatRequest)[0]
    assert chat.client_metadata is not None
    assert list(chat.client_metadata["sources"]) == ["S1", "S2"]
    assert "[S3]" not in chat.messages[-1].content
    assert answer.sources == 2


async def test_an_oversized_best_chunk_is_still_used(env: Env, call_context: CallContext) -> None:
    env.store.chunks = [found(1, tokens=5000), found(2, tokens=1)]

    answer = await service(env, context_max_tokens=100).answer(question(call_context))

    assert answer.sources == 1
    assert answer.checked.citations[0].source.document_id == uuid.UUID(int=1)


async def test_generate_is_called_with_no_chunks_too(env: Env, call_context: CallContext) -> None:
    env.store.chunks = []

    answer = await service(env).answer(question(call_context))

    chat = env.gateway.requests_of(ChatRequest)[0]
    assert chat.messages[-1].content == (
        f"Question: {MESSAGE}\n\nSources: none\n\nQuestion: {MESSAGE}"
    )
    assert chat.client_metadata == {"sources": {}}
    assert answer.sources == 0
    # The fake model writes [S1], which is not in the map: no citation is made from it.
    assert answer.checked.citations == ()
    assert answer.checked.grounding == "uncited"
    assert "[S1]" not in answer.checked.text


# --- The connection --------------------------------------------------------------------


async def test_a_connection_is_taken_only_for_the_profile_and_the_search(
    env: Env, call_context: CallContext
) -> None:
    await service(env).answer(question(call_context))

    # SpyGateway fails a call while one is out; here the count of the two short uses.
    assert env.pool.opened == 2
    assert env.pool.held == 0
    assert env.gateway.steps == ["lookup", "embed", "chat"]


# --- The configuration -----------------------------------------------------------------


async def test_no_profile_is_an_error_before_anything_is_paid_for(
    env: Env, call_context: CallContext
) -> None:
    env.store.profile = None

    with pytest.raises(EmbeddingProfileError):
        await service(env).answer(question(call_context))

    assert [type(call) for call in env.gateway.calls] == [LookupRequest]


@pytest.mark.parametrize(
    "changes",
    [
        {"provider": "other"},
        {"model": "other-model"},
        {"dimensions": DIMENSIONS * 2},
    ],
    ids=["provider", "model", "dimensions"],
)
async def test_an_embedding_of_another_model_is_refused_before_the_search_and_the_generation(
    env: Env,
    call_context: CallContext,
    changes: dict[str, Any],
    caplog: pytest.LogCaptureFixture,
) -> None:
    env.gateway.embed_changes = changes
    caplog.set_level("DEBUG")

    with pytest.raises(EmbeddingProfileError):
        await service(env).answer(question(call_context, message="QUESTION-MARKER"))

    assert [type(call) for call in env.gateway.calls] == [LookupRequest, EmbedRequest]
    assert env.store.searches == []
    assert "QUESTION-MARKER" not in caplog.text
    assert [r.levelname for r in caplog.records if r.name.startswith("ai_service")] == ["ERROR"]


# --- The source map of the answer ------------------------------------------------------


@pytest.mark.parametrize(
    "metadata",
    [
        None,
        {},
        {"sources": "MAP-MARKER"},
        {"sources": {"S0": {"title_at_generation": "MAP-MARKER"}}},
        {"sources": {"S1": {"document_id": "MAP-MARKER"}}},
    ],
    ids=["none", "empty", "not-a-map", "bad-label", "bad-source"],
)
async def test_a_missing_or_invalid_source_map_in_a_new_answer_is_an_unexpected_response(
    env: Env, call_context: CallContext, metadata: dict[str, Any] | None
) -> None:
    env.gateway.chat_changes = {"client_metadata": metadata}

    with pytest.raises(AnswerError) as caught:
        await service(env).answer(question(call_context))

    assert caught.value.step == "citations"
    assert caught.value.error.code == "unexpected_response"
    assert caught.value.error.status is None
    assert caught.value.error.retryable is True
    assert "MAP-MARKER" not in str(caught.value) + repr(caught.value.error)
    assert caught.value.__cause__ is None
    assert caught.value.__suppress_context__ is True


async def test_a_missing_source_map_in_a_stored_answer_is_an_unexpected_response(
    env: Env, call_context: CallContext
) -> None:
    env.gateway.stored = stored_result(client_metadata=None)

    with pytest.raises(AnswerError) as caught:
        await service(env).answer(question(call_context))

    assert (caught.value.step, caught.value.error.code) == ("citations", "unexpected_response")


# --- Gateway errors --------------------------------------------------------------------


@pytest.mark.parametrize(
    ("step", "calls"),
    [("lookup", 1), ("embed", 2), ("chat", 3)],
)
async def test_a_gateway_error_ends_the_answer_and_names_the_step(
    env: Env, call_context: CallContext, step: str, calls: int
) -> None:
    error = GatewayError("provider_error", "m", retryable=True, status=502)
    env.gateway.fail[step] = error

    with pytest.raises(AnswerError) as caught:
        await service(env).answer(question(call_context))

    expected_step = {"lookup": "lookup", "embed": "embed_query", "chat": "generate"}[step]
    assert caught.value.step == expected_step
    assert caught.value.error is error
    # No other call after it: going on could pay twice.
    assert len(env.gateway.calls) == calls
    assert env.pool.held == 0


async def test_an_expired_deadline_is_a_timeout_of_the_first_call(
    env: Env, workspace_id: uuid.UUID
) -> None:
    context = CallContext(workspace_id=workspace_id, request_id="req-1", deadline=0.0)

    with pytest.raises(AnswerError) as caught:
        await service(env).answer(question(context))

    assert caught.value.step == "lookup"
    assert isinstance(caught.value.error, GatewayTimeoutError)
    assert [type(call) for call in env.gateway.calls] == [LookupRequest]


async def test_a_database_error_comes_through(env: Env, call_context: CallContext) -> None:
    env.store.search_error = RuntimeError("database")

    with pytest.raises(RuntimeError, match="database"):
        await service(env).answer(question(call_context))

    assert env.gateway.requests_of(ChatRequest) == []


# --- The values ------------------------------------------------------------------------


def test_tokens_of_a_usage_count_the_cached_input_too() -> None:
    usage = Usage(input_tokens=10, output_tokens=4, cache_write_tokens=3, cache_read_tokens=2)

    assert Tokens.of(usage) == Tokens(15, 4)
    assert Tokens(1, 2) + Tokens(3, 4) == Tokens(4, 6)


def test_the_repr_of_a_question_holds_no_text(call_context: CallContext) -> None:
    asked = question(
        call_context,
        message="QUESTION-MARKER",
        history=[ChatMessage(role="user", content="HISTORY-MARKER")],
    )

    assert "QUESTION-MARKER" not in repr(asked)
    assert "HISTORY-MARKER" not in repr(asked)

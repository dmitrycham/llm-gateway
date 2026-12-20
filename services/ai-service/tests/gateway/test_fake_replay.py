"""``FakeGatewayClient``: stored results, ``lookup`` and the refusal of a reused key."""

import uuid
from typing import Any

import pytest

from ai_service.gateway import (
    CallContext,
    ChatMessage,
    ChatRequest,
    FakeGatewayClient,
    GatewayError,
    GatewayTimeoutError,
    IdempotencyHashes,
    LookupRequest,
    Operation,
)

HASHES = IdempotencyHashes(key_hash="a" * 64, request_hash="b" * 64)
OTHER_REQUEST = IdempotencyHashes(key_hash="a" * 64, request_hash="c" * 64)
OTHER_KEY = IdempotencyHashes(key_hash="d" * 64, request_hash="b" * 64)


def keyed(context: CallContext, hashes: IdempotencyHashes | None) -> ChatRequest:
    values: dict[str, Any] = {
        "context": context,
        "operation": Operation.GENERATE,
        "messages": [ChatMessage(role="user", content="hi")],
        "max_output_tokens": 16,
        "idempotency": hashes,
        "client_metadata": {"sources": {}},
    }
    return ChatRequest(**values)


def lookup_of(context: CallContext, hashes: IdempotencyHashes) -> LookupRequest:
    return LookupRequest(context=context, idempotency=hashes)


async def test_a_lookup_without_a_stored_result_is_none(
    fake_client: FakeGatewayClient, call_context: CallContext
) -> None:
    assert await fake_client.lookup(lookup_of(call_context, HASHES)) is None


async def test_a_keyed_generation_is_replayed_by_lookup_and_by_chat(
    fake_client: FakeGatewayClient, call_context: CallContext
) -> None:
    first = await fake_client.chat(keyed(call_context, HASHES))

    looked_up = await fake_client.lookup(lookup_of(call_context, HASHES))
    again = await fake_client.chat(keyed(call_context, HASHES))

    assert first.replayed is False
    assert looked_up == first.model_copy(update={"replayed": True})
    assert again == looked_up
    assert looked_up is not None
    assert looked_up.client_metadata == {"sources": {}}


async def test_a_call_without_keys_is_not_stored(
    fake_client: FakeGatewayClient, call_context: CallContext
) -> None:
    await fake_client.chat(keyed(call_context, None))

    assert await fake_client.lookup(lookup_of(call_context, HASHES)) is None


async def test_the_same_key_with_another_request_is_refused_by_both_calls(
    fake_client: FakeGatewayClient, call_context: CallContext
) -> None:
    await fake_client.chat(keyed(call_context, HASHES))

    with pytest.raises(GatewayError) as from_lookup:
        await fake_client.lookup(lookup_of(call_context, OTHER_REQUEST))
    with pytest.raises(GatewayError) as from_chat:
        await fake_client.chat(keyed(call_context, OTHER_REQUEST))

    for caught in (from_lookup, from_chat):
        assert caught.value.code == "idempotency_key_reuse"
        assert caught.value.status == 422
        assert caught.value.retryable is False


async def test_another_key_is_another_generation(
    fake_client: FakeGatewayClient, call_context: CallContext
) -> None:
    await fake_client.chat(keyed(call_context, HASHES))

    assert await fake_client.lookup(lookup_of(call_context, OTHER_KEY)) is None


async def test_a_stored_result_belongs_to_its_workspace(
    fake_client: FakeGatewayClient, call_context: CallContext
) -> None:
    await fake_client.chat(keyed(call_context, HASHES))
    other = call_context.model_copy(update={"workspace_id": uuid.UUID(int=99)})

    assert await fake_client.lookup(lookup_of(other, HASHES)) is None


async def test_every_request_is_recorded_including_lookups(
    fake_client: FakeGatewayClient, call_context: CallContext
) -> None:
    lookup = lookup_of(call_context, HASHES)
    chat = keyed(call_context, HASHES)

    await fake_client.lookup(lookup)
    await fake_client.chat(chat)

    assert fake_client.calls == [lookup, chat]


async def test_a_lookup_with_an_expired_deadline_is_a_timeout(
    fake_client: FakeGatewayClient, workspace_id: uuid.UUID
) -> None:
    context = CallContext(workspace_id=workspace_id, request_id="r", deadline=0.0)

    with pytest.raises(GatewayTimeoutError):
        await fake_client.lookup(lookup_of(context, HASHES))

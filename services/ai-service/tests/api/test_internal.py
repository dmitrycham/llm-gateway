"""``request_deadline``: the time budget of an ``/internal/v1/*`` request."""

import asyncio

import pytest

from ai_service.api.errors import ApiError
from ai_service.api.internal import request_deadline


async def test_a_block_that_ends_in_time_is_left_alone() -> None:
    async with request_deadline(1000, max_ms=5000):
        await asyncio.sleep(0)


async def test_the_end_of_the_budget_is_a_retryable_504() -> None:
    with pytest.raises(ApiError) as raised:
        async with request_deadline(20, max_ms=5000):
            await asyncio.Event().wait()

    assert raised.value.status_code == 504
    assert (raised.value.error.code, raised.value.error.retryable) == ("timeout", True)


async def test_the_block_is_cancelled_when_the_budget_ends() -> None:
    cancelled = asyncio.Event()

    with pytest.raises(ApiError):
        async with request_deadline(20, max_ms=5000):
            try:
                await asyncio.Event().wait()
            finally:
                cancelled.set()

    assert cancelled.is_set()


async def test_a_deadline_above_the_maximum_is_refused_before_the_block_runs() -> None:
    ran = False

    with pytest.raises(ApiError) as raised:
        async with request_deadline(5001, max_ms=5000):
            ran = True

    assert not ran
    assert raised.value.status_code == 422
    assert raised.value.error.code == "validation_failed"


async def test_the_maximum_itself_is_allowed() -> None:
    async with request_deadline(5000, max_ms=5000):
        pass


async def test_a_timeout_error_of_the_block_is_not_taken_for_the_deadline() -> None:
    # TimeoutError is an OSError too: a socket timeout inside the block is a real error.
    with pytest.raises(TimeoutError, match="socket"):
        async with request_deadline(5000, max_ms=5000):
            raise TimeoutError("socket timed out")


async def test_other_errors_pass_through() -> None:
    with pytest.raises(ValueError, match="boom"):
        async with request_deadline(5000, max_ms=5000):
            raise ValueError("boom")

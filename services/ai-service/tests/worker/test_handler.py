"""describe_exception: enough to find the code, never a message."""

import psycopg
import pytest
from psycopg import errors

from ai_service.worker.handler import (
    FinalJobError,
    JobErrorCode,
    RetryableJobError,
    describe_exception,
)

SECRET = "secret-marker"  # noqa: S105


def raised(exc: BaseException, cause: BaseException | None = None) -> BaseException:
    """The exception with a traceback, as the worker sees it."""
    try:
        raise exc from cause
    except BaseException as caught:
        return caught


def unwrapped_from_group() -> BaseException:
    """An exception raised again out of its group: its context is the group."""
    try:
        try:
            raise ExceptionGroup(SECRET, [ValueError(SECRET)])
        except ExceptionGroup as group:
            raise group.exceptions[0]  # noqa: B904
    except ValueError as caught:
        return caught


def test_names_the_type_and_the_code_location() -> None:
    text = describe_exception(raised(ValueError(SECRET)))

    assert text.startswith("ValueError at test_handler.py:")
    assert SECRET not in text


def test_names_every_exception_of_the_chain() -> None:
    cause = raised(KeyError(SECRET), OSError(SECRET))

    text = describe_exception(raised(ValueError(SECRET), cause))

    assert [part.split(" at ")[0] for part in text.split(" <- ")] == [
        "ValueError",
        "KeyError",
        "OSError",
    ]
    assert SECRET not in text


def test_names_the_context_of_an_exception_raised_while_handling_another() -> None:
    error = ValueError(SECRET)
    error.__context__ = KeyError(SECRET)

    assert describe_exception(error) == "ValueError <- KeyError"


def test_leaves_out_a_suppressed_context() -> None:
    error = ValueError(SECRET)
    error.__context__ = KeyError(SECRET)
    error.__suppress_context__ = True

    assert describe_exception(error) == "ValueError"


def test_names_the_members_of_a_group() -> None:
    nested = ExceptionGroup(SECRET, [KeyError(SECRET)])

    text = describe_exception(ExceptionGroup(SECRET, [ValueError(SECRET), nested]))

    assert text == "ExceptionGroup(ValueError; ExceptionGroup(KeyError))"


@pytest.mark.parametrize("error_type", [RetryableJobError, FinalJobError])
def test_shows_the_code_of_a_job_error(
    error_type: type[RetryableJobError] | type[FinalJobError],
) -> None:
    text = describe_exception(error_type(JobErrorCode.INTERNAL_ERROR))

    assert text == f"{error_type.__name__}[internal_error]"


def test_shows_the_sqlstate_but_not_the_message_of_a_database_error() -> None:
    assert describe_exception(errors.UniqueViolation(SECRET)) == "UniqueViolation[23505]"
    assert describe_exception(psycopg.OperationalError(SECRET)) == "OperationalError"


def test_ends_on_a_cyclic_chain() -> None:
    first, second = ValueError(SECRET), KeyError(SECRET)
    first.__cause__, second.__cause__ = second, first

    text = describe_exception(first)

    assert text.startswith("ValueError <- KeyError")
    assert SECRET not in text


def test_ends_on_an_exception_raised_again_out_of_its_group() -> None:
    # `except ExceptionGroup as group: raise group.exceptions[0]` is how code unwraps the
    # error of a TaskGroup. The member's context is then the group that holds the member.
    text = describe_exception(unwrapped_from_group())

    assert text.startswith("ValueError at test_handler.py:")
    assert "ExceptionGroup" in text
    assert SECRET not in text


@pytest.mark.parametrize("code", JobErrorCode)
def test_every_error_code_has_a_message(code: JobErrorCode) -> None:
    assert code.message

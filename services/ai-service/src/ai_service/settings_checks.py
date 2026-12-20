"""Checks that the settings of the API and of the worker share.

Their errors reach the start-up log, so none of them quotes the value.
"""

from psycopg import ProgrammingError
from psycopg.conninfo import conninfo_to_dict


def check_database_url(value: str) -> str:
    """Return the URL if libpq can parse it and its errors will not show a password."""
    # Here and not at the first connect: libpq quotes the broken part of the URL in its
    # message, and the callers log it on every try.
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


def check_header_token(name: str, value: str) -> None:
    """Refuse a token that an ``Authorization`` header cannot carry."""
    if not value.isascii() or not value.isprintable() or " " in value:
        raise ValueError(f"{name} must be printable ASCII without spaces")

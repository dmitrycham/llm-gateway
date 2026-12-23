"""tools.evals.answers.read_index against PostgreSQL, as ai_service under RLS.

Marked `db`, as tests/test_db_search_tables.py. The profile has a provider of its own, so it is
the only one of that provider whatever else is in the database.
"""

import secrets
import uuid
from collections.abc import AsyncIterator, Sequence
from dataclasses import dataclass

import psycopg
import pytest
from psycopg import errors

from ai_service.db import workspace_transaction
from db_rows import Conn, insert_document, insert_version
from db_settings import DatabaseSettings
from tools.evals.answers import IndexedChunk, read_index

pytestmark = pytest.mark.db


@pytest.fixture
async def reader(database_settings: DatabaseSettings) -> AsyncIterator[Conn]:
    """As the tool connects: ai_service in autocommit."""
    conn = await psycopg.AsyncConnection.connect(database_settings.url, autocommit=True)
    yield conn
    await conn.close()


@dataclass(frozen=True)
class Profile:
    id: int
    provider: str
    model: str


async def registered_profile(db: Conn) -> AsyncIterator[Profile]:
    """A profile of a new provider, deleted afterwards."""
    provider, model = f"eval-test-{uuid.uuid4()}", "eval-model"
    for _ in range(20):
        profile_id = secrets.randbelow(32767) + 1
        try:
            await db.execute(
                "INSERT INTO ai.embedding_profiles"
                " (id, provider, model, dimensions, version, relevance_threshold)"
                " VALUES (%s, %s, %s, %s, %s, %s)",
                (profile_id, provider, model, 3, "1", 0.5),
            )
        except errors.UniqueViolation:
            continue
        break
    else:
        raise AssertionError("no free ai.embedding_profiles id after 20 attempts")
    yield Profile(profile_id, provider, model)
    await db.execute("DELETE FROM ai.embedding_profiles WHERE id = %s", (profile_id,))


@pytest.fixture
async def profile(db: Conn) -> AsyncIterator[Profile]:
    async for made in registered_profile(db):
        yield made


@pytest.fixture
async def other_profile(db: Conn) -> AsyncIterator[Profile]:
    async for made in registered_profile(db):
        yield made


@pytest.fixture
async def embedded_workspace(
    db: Conn, profile: Profile, other_profile: Profile
) -> AsyncIterator[uuid.UUID]:
    """A workspace whose embeddings are deleted before the profiles that they refer to."""
    workspace_id = uuid.uuid4()
    yield workspace_id
    async with workspace_transaction(db, workspace_id):
        await db.execute(
            "DELETE FROM ai.chunk_embeddings WHERE profile_id = ANY(%s)",
            ([profile.id, other_profile.id],),
        )


@dataclass(frozen=True)
class Seeded:
    document_id: uuid.UUID
    version_id: uuid.UUID


async def seed(
    conn: Conn, workspace_id: uuid.UUID, state: str, *chunks: str, deleted: bool = False
) -> Seeded:
    """A document with one version. An indexed one is active."""
    made = Seeded(uuid.uuid4(), uuid.uuid4())
    async with workspace_transaction(conn, workspace_id):
        await insert_document(conn, document_id=made.document_id, workspace_id=workspace_id)
        await insert_version(
            conn,
            version_id=made.version_id,
            document_id=made.document_id,
            workspace_id=workspace_id,
            state=state,
        )
        # Written in another order than their index.
        for index, content in reversed(list(enumerate(chunks))):
            await conn.execute(
                "INSERT INTO ai.chunks"
                " (id, version_id, workspace_id, chunk_index, content, token_count, fts_config)"
                " VALUES (%s, %s, %s, %s, %s, %s, %s)",
                (uuid.uuid4(), made.version_id, workspace_id, index, content, 1, "english"),
            )
        if state == "indexed":
            await conn.execute(
                "UPDATE ai.documents SET active_version_id = %s WHERE id = %s",
                (made.version_id, made.document_id),
            )
        if deleted:
            await conn.execute(
                "UPDATE ai.documents SET deleted_at = now() WHERE id = %s", (made.document_id,)
            )
    return made


async def embed(
    conn: Conn, workspace_id: uuid.UUID, of: Seeded, index: int, profile: Profile
) -> None:
    async with workspace_transaction(conn, workspace_id):
        cursor = await conn.execute(
            "INSERT INTO ai.chunk_embeddings"
            " (chunk_id, profile_id, workspace_id, version_id, embedding)"
            " SELECT id, %s, workspace_id, version_id, '[0.1,0.2,0.3]'::public.vector"
            " FROM ai.chunks WHERE version_id = %s AND chunk_index = %s",
            (profile.id, of.version_id, index),
        )
        assert cursor.rowcount == 1


def embedded(chunks: Sequence[IndexedChunk]) -> dict[str, bool]:
    return {c.text: c.embedded for c in chunks}


def texts(chunks: Sequence[IndexedChunk], of: Seeded) -> list[tuple[int, str, uuid.UUID]]:
    return [(c.index, c.text, c.version_id) for c in chunks if c.document_id == of.document_id]


async def test_the_states_and_the_chunks_of_the_active_versions(
    reader: Conn, profile: Profile
) -> None:
    workspace_id = uuid.uuid4()
    pending = await seed(reader, workspace_id, "pending")
    # Chunked, but not indexed yet: its chunks do not count.
    indexing = await seed(reader, workspace_id, "indexing", "half done")
    indexed = await seed(reader, workspace_id, "indexed", "first", "second")
    failed = await seed(reader, workspace_id, "failed", "broken")
    deleted = await seed(reader, workspace_id, "indexed", "gone", deleted=True)
    other = await seed(reader, uuid.uuid4(), "indexed", "of another workspace")

    state = await read_index(reader, workspace_id, provider=profile.provider)

    assert state.embedding_model == "eval-model"
    assert state.versions == {
        pending.version_id: "pending",
        indexing.version_id: "indexing",
        indexed.version_id: "indexed",
        failed.version_id: "failed",
        deleted.version_id: "indexed",
    }
    assert other.version_id not in state.versions
    assert texts(state.chunks, indexed) == [
        (0, "first", indexed.version_id),
        (1, "second", indexed.version_id),
    ]
    assert len(state.chunks) == 2


async def test_an_empty_workspace_and_an_unknown_provider(reader: Conn) -> None:
    state = await read_index(reader, uuid.uuid4(), provider=f"eval-test-{uuid.uuid4()}")

    assert state.embedding_model is None
    assert state.versions == {}
    assert list(state.chunks) == []


async def test_an_indexed_version_with_embeddings_of_another_profile(
    reader: Conn, profile: Profile, other_profile: Profile, embedded_workspace: uuid.UUID
) -> None:
    made = await seed(reader, embedded_workspace, "indexed", "first", "second")
    for index in (0, 1):
        await embed(reader, embedded_workspace, made, index, other_profile)

    state = await read_index(reader, embedded_workspace, provider=profile.provider)

    assert state.versions == {made.version_id: "indexed"}
    assert embedded(state.chunks) == {"first": False, "second": False}
    # The same rows are there for the provider that indexed them.
    other = await read_index(reader, embedded_workspace, provider=other_profile.provider)
    assert embedded(other.chunks) == {"first": True, "second": True}


async def test_each_chunk_has_its_own_embedding_flag(
    reader: Conn, profile: Profile, other_profile: Profile, embedded_workspace: uuid.UUID
) -> None:
    made = await seed(reader, embedded_workspace, "indexed", "own", "other", "both", "none")
    await embed(reader, embedded_workspace, made, 0, profile)
    await embed(reader, embedded_workspace, made, 1, other_profile)
    await embed(reader, embedded_workspace, made, 2, profile)
    await embed(reader, embedded_workspace, made, 2, other_profile)

    state = await read_index(reader, embedded_workspace, provider=profile.provider)

    # One row for each chunk, also with embeddings of two profiles.
    assert [(c.text, c.embedded) for c in state.chunks] == [
        ("own", True),
        ("other", False),
        ("both", True),
        ("none", False),
    ]
    # Without a profile nothing is embedded.
    unknown = await read_index(reader, embedded_workspace, provider=f"eval-test-{uuid.uuid4()}")
    assert unknown.embedding_model is None
    assert embedded(unknown.chunks) == dict.fromkeys(["own", "other", "both", "none"], False)

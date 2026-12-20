"""The vector search and a whole answer (ai_service.answering) against PostgreSQL.

Marked `db`, like test_db_search_tables.py, whose rules it shares: the search runs as
``ai_service``, the role under the RLS policies, and profiles are registered as migrator
(``ai_service`` may only read them). Without a database the tests skip.

Every test uses a workspace of its own and a profile of its own (a random provider, so that
no other profile of the database gets in the way of ``load_profile``). The rows of other tests
stay in the database.
"""

import io
import secrets
import uuid
from collections.abc import AsyncIterator, Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import Final

import pytest
from psycopg.rows import dict_row
from psycopg_pool import AsyncConnectionPool

from ai_service.answering import store
from ai_service.answering.service import AnswerService, Question
from ai_service.answering.store import FoundChunk
from ai_service.db import workspace_transaction
from ai_service.documents.storage import DocumentStorage
from ai_service.documents.upload import DocumentUploader, NewUpload
from ai_service.gateway import (
    CallContext,
    EmbeddingResult,
    EmbedRequest,
    FakeGatewayClient,
    IdempotencyHashes,
)
from ai_service.indexing.handler import IndexingHandler
from ai_service.indexing.source import FilesystemSourceReader
from ai_service.indexing.store import EmbeddingProfile
from db_rows import Conn, insert_version
from db_settings import DatabaseSettings
from db_worker import running_worker, wait_for_status
from indexing.fakes import FakeEmbedder

pytestmark = pytest.mark.db

# The mock provider's profile, as migration 000004 registers it.
MOCK: Final = EmbeddingProfile(id=1, provider="mock", model="embed", dimensions=768)
DIMENSIONS: Final = 3
TEXT: Final = b"# Refunds\n\nRefunds are paid within 14 days.\n\nShipping is free."
QUERY: Final = [1.0, 0.0, 0.0]


@dataclass(frozen=True)
class Indexed:
    """A document with an active version and its chunks, in the order of the vectors."""

    workspace_id: uuid.UUID
    document_id: uuid.UUID
    version_id: uuid.UUID
    chunk_ids: list[uuid.UUID]


class Seed:
    """Writes rows as ai_service, and profiles as migrator. ``cleanup`` removes the profiles."""

    def __init__(self, service: Conn, db: Conn) -> None:
        self._service = service
        self._db = db
        self._profiles: list[int] = []
        self._workspaces: set[uuid.UUID] = set()

    async def profile(self) -> int:
        """Register a profile with a random free id and a provider of its own."""
        for _ in range(20):
            profile_id = secrets.randbelow(32000) + 100
            cur = await self._db.execute(
                "INSERT INTO ai.embedding_profiles"
                " (id, provider, model, dimensions, version, relevance_threshold)"
                " VALUES (%s, %s, %s, %s, %s, %s) ON CONFLICT DO NOTHING RETURNING id",
                (profile_id, f"test-{uuid.uuid4().hex}", "model", DIMENSIONS, "1", 0),
            )
            if await cur.fetchone() is not None:
                self._profiles.append(profile_id)
                return profile_id
        raise AssertionError("no free ai.embedding_profiles id after 20 attempts")

    async def document(self, workspace_id: uuid.UUID, *, title: str = "Return policy") -> uuid.UUID:
        document_id = uuid.uuid4()
        self._workspaces.add(workspace_id)
        async with workspace_transaction(self._service, workspace_id):
            await self._service.execute(
                "INSERT INTO ai.documents (id, workspace_id, title, fts_config)"
                " VALUES (%s, %s, %s, 'english')",
                (document_id, workspace_id, title),
            )
        return document_id

    async def version(
        self,
        workspace_id: uuid.UUID,
        document_id: uuid.UUID,
        *,
        number: int = 1,
        state: str = "indexed",
    ) -> uuid.UUID:
        version_id = uuid.uuid4()
        async with workspace_transaction(self._service, workspace_id):
            await insert_version(
                self._service,
                version_id=version_id,
                document_id=document_id,
                workspace_id=workspace_id,
                version=number,
                state=state,
            )
        return version_id

    async def chunk(
        self,
        workspace_id: uuid.UUID,
        version_id: uuid.UUID,
        profile_id: int,
        vector: Sequence[float],
        *,
        chunk_id: uuid.UUID | None = None,
        index: int = 0,
        content: str = "Refunds are paid within 14 days.",
        tokens: int = 10,
    ) -> uuid.UUID:
        chunk_id = chunk_id or uuid.uuid4()
        text = "[" + ",".join(map(repr, vector)) + "]"
        async with workspace_transaction(self._service, workspace_id):
            await self._service.execute(
                "INSERT INTO ai.chunks"
                " (id, version_id, workspace_id, chunk_index, content, token_count, fts_config)"
                " VALUES (%s, %s, %s, %s, %s, %s, 'english')",
                (chunk_id, version_id, workspace_id, index, content, tokens),
            )
            await self._service.execute(
                "INSERT INTO ai.chunk_embeddings"
                " (chunk_id, profile_id, workspace_id, version_id, embedding)"
                " VALUES (%s, %s, %s, %s, %s::public.vector)",
                (chunk_id, profile_id, workspace_id, version_id, text),
            )
        return chunk_id

    async def activate(
        self, workspace_id: uuid.UUID, document_id: uuid.UUID, version_id: uuid.UUID
    ) -> None:
        async with workspace_transaction(self._service, workspace_id):
            await self._service.execute(
                "UPDATE ai.documents SET active_version_id = %s"
                " WHERE id = %s AND workspace_id = %s",
                (version_id, document_id, workspace_id),
            )

    async def delete(self, workspace_id: uuid.UUID, document_id: uuid.UUID) -> None:
        async with workspace_transaction(self._service, workspace_id):
            await self._service.execute(
                "UPDATE ai.documents SET deleted_at = now() WHERE id = %s AND workspace_id = %s",
                (document_id, workspace_id),
            )

    async def indexed(
        self,
        workspace_id: uuid.UUID,
        profile_id: int,
        vectors: Sequence[Sequence[float]],
        *,
        title: str = "Return policy",
        chunk_ids: Sequence[uuid.UUID] | None = None,
    ) -> Indexed:
        """A document whose only version is active, with one chunk for each vector."""
        document_id = await self.document(workspace_id, title=title)
        version_id = await self.version(workspace_id, document_id)
        ids = [
            await self.chunk(
                workspace_id,
                version_id,
                profile_id,
                vector,
                chunk_id=None if chunk_ids is None else chunk_ids[i],
                index=i,
            )
            for i, vector in enumerate(vectors)
        ]
        await self.activate(workspace_id, document_id, version_id)
        return Indexed(workspace_id, document_id, version_id, ids)

    async def cleanup(self) -> None:
        if not self._profiles:
            return
        # A test may leave the connection in a failed transaction; start clean.
        await self._db.rollback()
        for workspace_id in self._workspaces:
            async with workspace_transaction(self._db, workspace_id):
                await self._db.execute(
                    "DELETE FROM ai.chunk_embeddings WHERE profile_id = ANY(%s)", (self._profiles,)
                )
        await self._db.execute(
            "DELETE FROM ai.embedding_profiles WHERE id = ANY(%s)", (self._profiles,)
        )


@pytest.fixture
async def seed(service: Conn, db: Conn) -> AsyncIterator[Seed]:
    seeded = Seed(service, db)
    yield seeded
    await seeded.cleanup()


@pytest.fixture
def ws() -> uuid.UUID:
    return uuid.uuid4()


@pytest.fixture
async def profile_id(seed: Seed) -> int:
    return await seed.profile()


async def find(
    service: Conn,
    workspace_id: uuid.UUID,
    profile_id: int,
    query: Sequence[float] = QUERY,
    limit: int = 10,
    *,
    transaction_of: uuid.UUID | None = None,
) -> list[FoundChunk]:
    """Run the search as the service does: in a transaction of the workspace."""
    async with workspace_transaction(service, transaction_of or workspace_id):
        return await store.search(
            service, workspace_id, profile_id=profile_id, query=query, limit=limit
        )


# --- The order and the limit ------------------------------------------------------------


async def test_chunks_come_in_the_order_of_their_cosine_distance(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    # In the order of insertion: far, near, nearest, opposite.
    vectors = [[0.0, 1.0, 0.0], [1.0, 1.0, 0.0], [1.0, 0.0, 0.0], [-1.0, 0.0, 0.0]]
    doc = await seed.indexed(ws, profile_id, vectors, title="Return policy")

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == [doc.chunk_ids[i] for i in (2, 1, 0, 3)]
    best = found[0]
    assert best.document_id == doc.document_id
    assert best.version_id == doc.version_id
    assert best.title == "Return policy"
    assert best.content == "Refunds are paid within 14 days."
    assert best.token_count == 10


async def test_the_distance_is_the_angle_and_not_the_length(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    # A long vector in a worse direction must not beat a short one in the right direction.
    doc = await seed.indexed(ws, profile_id, [[100.0, 100.0, 0.0], [0.01, 0.0, 0.0]])

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == [doc.chunk_ids[1], doc.chunk_ids[0]]


async def test_the_query_may_have_negative_and_exponent_numbers(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    doc = await seed.indexed(ws, profile_id, [[1e-07, 1.0, -0.5], [1.0, 0.0, 0.0]])

    found = await find(service, ws, profile_id, [1e-07, 0.9, -0.4])

    assert [c.chunk_id for c in found] == [doc.chunk_ids[0], doc.chunk_ids[1]]


async def test_equal_distances_are_ordered_by_chunk_id(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    ids = sorted(uuid.uuid4() for _ in range(4))
    # Inserted in the reverse order, all at the same distance.
    doc = await seed.indexed(ws, profile_id, [QUERY] * 4, chunk_ids=list(reversed(ids)))

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == ids
    assert set(doc.chunk_ids) == set(ids)


async def test_the_limit_keeps_the_nearest_chunks(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    vectors = [[0.0, 1.0, 0.0], [1.0, 3.0, 0.0], [1.0, 1.0, 0.0], [1.0, 0.0, 0.0], [1.0, 0.1, 0.0]]
    doc = await seed.indexed(ws, profile_id, vectors)

    two = await find(service, ws, profile_id, limit=2)
    one = await find(service, ws, profile_id, limit=1)
    many = await find(service, ws, profile_id, limit=50)

    assert [c.chunk_id for c in two] == [doc.chunk_ids[3], doc.chunk_ids[4]]
    assert [c.chunk_id for c in one] == [doc.chunk_ids[3]]
    assert len(many) == 5


async def test_chunks_of_several_documents_are_ranked_together(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    far = await seed.indexed(ws, profile_id, [[0.0, 1.0, 0.0]], title="Far")
    near = await seed.indexed(ws, profile_id, [[1.0, 0.0, 0.0]], title="Near")

    found = await find(service, ws, profile_id)

    assert [(c.title, c.document_id) for c in found] == [
        ("Near", near.document_id),
        ("Far", far.document_id),
    ]


async def test_there_is_no_relevance_threshold(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    # The opposite direction has a negative similarity, and is still returned.
    doc = await seed.indexed(ws, profile_id, [[-1.0, 0.0, 0.0]])

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == doc.chunk_ids


# --- What is not found ------------------------------------------------------------------


async def test_an_empty_workspace_has_no_rows(
    service: Conn, ws: uuid.UUID, profile_id: int
) -> None:
    assert await find(service, ws, profile_id) == []


async def test_a_document_without_chunks_has_no_rows(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    version_id = await seed.version(ws, document_id)
    await seed.activate(ws, document_id, version_id)

    assert await find(service, ws, profile_id) == []


async def test_another_workspace_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    other = uuid.uuid4()
    mine = await seed.indexed(ws, profile_id, [[0.0, 1.0, 0.0]])
    theirs = await seed.indexed(other, profile_id, [[1.0, 0.0, 0.0]])

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == mine.chunk_ids
    assert [c.chunk_id for c in await find(service, other, profile_id)] == theirs.chunk_ids


async def test_the_search_filters_by_the_workspace_it_is_given_too(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    other = uuid.uuid4()
    await seed.indexed(ws, profile_id, [QUERY])
    await seed.indexed(other, profile_id, [QUERY])

    # The transaction belongs to `ws`, and the search asks for `other`: RLS and the filter
    # agree on no row at all, so neither workspace leaks into the other.
    assert await find(service, other, profile_id, transaction_of=ws) == []


async def test_a_deleted_document_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    control = await seed.indexed(ws, profile_id, [[0.0, 1.0, 0.0]])
    gone = await seed.indexed(ws, profile_id, [QUERY])
    await seed.delete(ws, gone.document_id)

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == control.chunk_ids


async def test_a_superseded_version_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    old = await seed.version(ws, document_id, number=1, state="superseded")
    new = await seed.version(ws, document_id, number=2)
    await seed.chunk(ws, old, profile_id, QUERY)
    new_chunk = await seed.chunk(ws, new, profile_id, [0.0, 1.0, 0.0])
    await seed.activate(ws, document_id, new)

    found = await find(service, ws, profile_id)

    assert [(c.chunk_id, c.version_id) for c in found] == [(new_chunk, new)]


async def test_a_version_that_is_not_active_yet_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    active = await seed.version(ws, document_id, number=1)
    pending = await seed.version(ws, document_id, number=2, state="indexing")
    active_chunk = await seed.chunk(ws, active, profile_id, [0.0, 1.0, 0.0])
    await seed.chunk(ws, pending, profile_id, QUERY)
    await seed.activate(ws, document_id, active)

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == [active_chunk]


async def test_a_document_with_no_active_version_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    version_id = await seed.version(ws, document_id, state="indexing")
    await seed.chunk(ws, version_id, profile_id, QUERY)

    assert await find(service, ws, profile_id) == []


async def test_another_profile_is_not_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    other_profile = await seed.profile()
    mine = await seed.indexed(ws, profile_id, [[0.0, 1.0, 0.0]])
    await seed.indexed(ws, other_profile, [QUERY])

    found = await find(service, ws, profile_id)

    assert [c.chunk_id for c in found] == mine.chunk_ids
    assert len(await find(service, ws, other_profile)) == 1


async def test_after_a_second_version_is_active_only_its_chunks_are_found(
    service: Conn, seed: Seed, ws: uuid.UUID, profile_id: int
) -> None:
    document_id = await seed.document(ws)
    first = await seed.version(ws, document_id, number=1)
    first_chunks = [
        await seed.chunk(ws, first, profile_id, QUERY, index=0),
        await seed.chunk(ws, first, profile_id, [1.0, 0.1, 0.0], index=1),
    ]
    await seed.activate(ws, document_id, first)
    assert {c.chunk_id for c in await find(service, ws, profile_id)} == set(first_chunks)

    second = await seed.version(ws, document_id, number=2)
    second_chunk = await seed.chunk(ws, second, profile_id, [0.0, 1.0, 0.0])
    # Indexed, but the old version serves until the activation.
    assert {c.chunk_id for c in await find(service, ws, profile_id)} == set(first_chunks)
    await seed.activate(ws, document_id, second)

    found = await find(service, ws, profile_id)

    assert [(c.chunk_id, c.version_id) for c in found] == [(second_chunk, second)]


# --- A whole answer ---------------------------------------------------------------------


class MockProfileGateway(FakeGatewayClient):
    """The fake gateway, answering embeddings as the mock provider's profile does."""

    def __init__(self) -> None:
        super().__init__(MOCK.dimensions)

    async def embed(self, request: EmbedRequest) -> EmbeddingResult:
        result = await super().embed(request)
        return result.model_copy(update={"provider": MOCK.provider, "model": MOCK.model})


@pytest.fixture
async def pool(database_settings: DatabaseSettings) -> AsyncIterator[AsyncConnectionPool[Conn]]:
    """As the app's pool: autocommit, and the password from PGPASSWORD."""
    opened: AsyncConnectionPool[Conn] = AsyncConnectionPool(
        database_settings.url,
        kwargs={"autocommit": True},
        min_size=1,
        max_size=10,
        open=False,
    )
    await opened.open(wait=True, timeout=10)
    yield opened
    await opened.close()


def question_of(workspace_id: uuid.UUID, message: str) -> Question:
    return Question(
        context=CallContext.with_timeout(workspace_id, "req-1", timeout_s=30.0),
        site_id=uuid.uuid4(),
        idempotency=IdempotencyHashes(
            key_hash=secrets.token_hex(32), request_hash=secrets.token_hex(32)
        ),
        message=message,
        history=[],
    )


async def chunk_ids_of(
    service: Conn, workspace_id: uuid.UUID, version_id: uuid.UUID
) -> set[uuid.UUID]:
    async with (
        workspace_transaction(service, workspace_id),
        service.cursor(row_factory=dict_row) as cur,
    ):
        await cur.execute("SELECT id FROM ai.chunks WHERE version_id = %s", (version_id,))
        return {row["id"] for row in await cur.fetchall()}


@pytest.mark.usefixtures("empty_queue")
async def test_an_uploaded_document_is_found_and_cited_and_a_second_version_replaces_it(
    pool: AsyncConnectionPool[Conn],
    database_settings: DatabaseSettings,
    service: Conn,
    db: Conn,
    ws: uuid.UUID,
    tmp_path: Path,
) -> None:
    root = tmp_path / "documents"
    root.mkdir()
    uploader = DocumentUploader(pool, DocumentStorage(root), max_active_jobs=3)
    handler = IndexingHandler(
        FilesystemSourceReader(root),
        FakeEmbedder(MOCK),
        provider="mock",
        batch_size=2,
        embedding_timeout_s=60.0,
        chunk_max_tokens=100,
        chunk_overlap_tokens=0,
    )
    answers = AnswerService(
        pool,
        MockProfileGateway(),
        provider="mock",
        top_n=6,
        context_max_tokens=3000,
        max_output_tokens=800,
    )
    first = await uploader.upload(
        NewUpload(workspace_id=ws, title="Smoke test", document_id=None, source=io.BytesIO(TEXT))
    )
    async with running_worker(database_settings, handler, tmp_path / "health-1"):
        await wait_for_status(db, first.job_id, "completed")

    answer = await answers.answer(question_of(ws, "How long does the refund take?"))

    assert answer.checked.grounding == "cited"
    (citation,) = answer.checked.citations
    assert citation.label == "S1"
    assert citation.source.document_id == first.document_id
    assert citation.source.version_id == first.version_id
    assert citation.source.title_at_generation == "Smoke test"
    assert citation.source.chunk_id in await chunk_ids_of(service, ws, first.version_id)
    assert answer.replayed is False

    second = await uploader.upload(
        NewUpload(
            workspace_id=ws,
            title="Ignored",
            document_id=first.document_id,
            source=io.BytesIO(b"# Refunds\n\nRefunds now take 30 days."),
        )
    )
    async with running_worker(database_settings, handler, tmp_path / "health-2"):
        await wait_for_status(db, second.job_id, "completed")

    after = await answers.answer(question_of(ws, "How long does the refund take?"))

    (citation,) = after.checked.citations
    assert citation.source.document_id == first.document_id
    assert citation.source.version_id == second.version_id
    assert citation.source.chunk_id in await chunk_ids_of(service, ws, second.version_id)
    assert after.sources == len(await chunk_ids_of(service, ws, second.version_id))


async def test_an_answer_in_an_empty_workspace_has_no_sources_and_is_not_cited(
    pool: AsyncConnectionPool[Conn], ws: uuid.UUID
) -> None:
    answers = AnswerService(
        pool,
        MockProfileGateway(),
        provider="mock",
        top_n=6,
        context_max_tokens=3000,
        max_output_tokens=800,
    )

    answer = await answers.answer(question_of(ws, "Anything there?"))

    assert answer.sources == 0
    assert answer.checked.citations == ()
    assert answer.checked.grounding == "uncited"

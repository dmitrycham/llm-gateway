"""In-memory stand-ins for what ``IndexingHandler`` uses: the file, the gateway, the tables.

``FakeStore`` replaces the functions of ``ai_service.indexing.store``. The real
``workspace_transaction`` runs on the worker tests' ``FakeConnection``, so the fakes can
tell whether a transaction is open: every query needs one of the job's workspace, and no
file read or gateway call may happen inside one. What the SQL does is covered by
tests/test_db_indexing.py.
"""

import asyncio
import uuid
from collections.abc import Sequence
from typing import Final, cast

import pytest

from ai_service.gateway import EmbeddingResult, EmbedRequest, Usage
from ai_service.gateway.fake import fake_vector
from ai_service.indexing import store
from ai_service.indexing.chunker import Chunk
from ai_service.indexing.store import EmbeddingProfile, SourceVersion, StoredChunk
from ai_service.queue import Job
from ai_service.worker.handler import Conn
from worker.fakes import FakeConnection

STORAGE_PATH: Final = "ws/document.md"
# The profile of the mock provider, with short vectors.
PROFILE: Final = EmbeddingProfile(id=1, provider="mock", model="embed", dimensions=4)


class FakeReader:
    """Returns ``data``, or raises ``error``."""

    def __init__(
        self,
        data: bytes = b"",
        *,
        error: Exception | None = None,
        conn: FakeConnection | None = None,
    ) -> None:
        self._data = data
        self._error = error
        self._conn = conn
        self.keys: list[str] = []

    async def read(self, key: str) -> bytes:
        _require_no_transaction(self._conn)
        self.keys.append(key)
        if self._error is not None:
            raise self._error
        return self._data


class FakeEmbedder:
    """Answers as the model of ``profile``, and records every request.

    ``failures`` holds the errors by the number of the call, from 1. With ``hang`` a call
    never ends, and the time of its cancellation is in ``cancelled_at``.
    """

    def __init__(
        self,
        profile: EmbeddingProfile = PROFILE,
        *,
        failures: dict[int, Exception] | None = None,
        hang: bool = False,
        conn: FakeConnection | None = None,
    ) -> None:
        self.profile = profile
        self.failures = {} if failures is None else failures
        self._hang = hang
        self._conn = conn
        self.requests: list[EmbedRequest] = []
        self.started = asyncio.Event()
        self.cancelled = asyncio.Event()
        self.cancelled_at: list[float] = []

    @property
    def batches(self) -> list[list[str]]:
        """The texts of every request."""
        return [request.texts for request in self.requests]

    async def embed(self, request: EmbedRequest) -> EmbeddingResult:
        _require_no_transaction(self._conn)
        self.requests.append(request)
        self.started.set()
        if self._hang:
            try:
                await asyncio.Event().wait()
            except asyncio.CancelledError:
                self.cancelled_at.append(asyncio.get_running_loop().time())
                self.cancelled.set()
                raise
        if (failure := self.failures.get(len(self.requests))) is not None:
            raise failure
        return EmbeddingResult(
            vectors=[fake_vector(text, self.profile.dimensions) for text in request.texts],
            provider=self.profile.provider,
            model=self.profile.model,
            dimensions=self.profile.dimensions,
            usage=Usage(input_tokens=len(request.texts)),
            usage_source="estimated",
        )


class FakeStore:
    """The rows of one document version."""

    def __init__(self) -> None:
        self.version = SourceVersion(
            content_hash=b"", storage_path=STORAGE_PATH, fts_config="english", deleted=False
        )
        # What the provider's profile lookup finds; None for no or several profiles.
        self.profile: EmbeddingProfile | None = PROFILE
        self.chunks: list[StoredChunk] = []
        # Chunks that another attempt saves after this one has looked for some.
        self.chunks_of_another_attempt: list[StoredChunk] = []
        self.fts_configs: list[str] = []
        self.vectors: dict[uuid.UUID, Sequence[float]] = {}
        self.providers: list[str] = []
        # The transaction of every activation.
        self.activated_in: list[int | None] = []

    def install(self, monkeypatch: pytest.MonkeyPatch) -> None:
        for name in (
            "load_version",
            "load_profile",
            "mark_indexing",
            "has_chunks",
            "insert_chunks",
            "chunks_to_embed",
            "insert_embeddings",
            "activate",
        ):
            monkeypatch.setattr(store, name, getattr(self, name))

    def add_chunks(self, *texts: str) -> None:
        """Chunks that an earlier attempt has saved."""
        self.chunks += [StoredChunk(uuid.uuid4(), text) for text in texts]

    # --- ai_service.indexing.store -----------------------------------------------------

    async def load_version(self, conn: Conn, job: Job) -> SourceVersion:
        _require_job_transaction(conn, job)
        return self.version

    async def load_profile(self, conn: Conn, provider: str) -> EmbeddingProfile | None:
        self.providers.append(provider)
        return self.profile

    async def mark_indexing(self, conn: Conn, job: Job) -> None:
        _require_job_transaction(conn, job)

    async def has_chunks(self, conn: Conn, job: Job) -> bool:
        _require_job_transaction(conn, job)
        return bool(self.chunks)

    async def insert_chunks(
        self, conn: Conn, job: Job, chunks: Sequence[Chunk], *, fts_config: str
    ) -> bool:
        _require_job_transaction(conn, job)
        self.chunks += self.chunks_of_another_attempt
        if self.chunks:
            return False
        self.add_chunks(*(chunk.content for chunk in chunks))
        self.fts_configs.append(fts_config)
        return True

    async def chunks_to_embed(
        self, conn: Conn, job: Job, *, profile_id: int, limit: int
    ) -> list[StoredChunk]:
        _require_job_transaction(conn, job)
        assert profile_id == PROFILE.id
        return [chunk for chunk in self.chunks if chunk.id not in self.vectors][:limit]

    async def insert_embeddings(
        self,
        conn: Conn,
        job: Job,
        *,
        profile_id: int,
        chunks: Sequence[StoredChunk],
        vectors: Sequence[Sequence[float]],
    ) -> None:
        _require_job_transaction(conn, job)
        assert profile_id == PROFILE.id
        for chunk, vector in zip(chunks, vectors, strict=True):
            self.vectors[chunk.id] = vector

    async def activate(self, conn: Conn, job: Job) -> None:
        _require_job_transaction(conn, job)
        self.activated_in.append(cast(FakeConnection, conn).transaction_id)


def _require_job_transaction(conn: Conn, job: Job) -> None:
    fake = cast(FakeConnection, conn)
    assert fake.transaction_id is not None
    assert fake.workspace == str(job.workspace_id)


def _require_no_transaction(conn: FakeConnection | None) -> None:
    assert conn is None or conn.transaction_id is None, "a transaction is open"

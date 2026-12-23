"""Stand-ins for what ``AnswerService`` uses: the pool, the store functions, the gateway.

The real ``workspace_transaction`` runs on ``FakeConn``, so a test can tell whether a connection
is held. The gateway fake refuses a call while one is. What the SQL does is covered by
tests/test_db_answering.py.
"""

import asyncio
import uuid
from collections.abc import AsyncIterator, Sequence
from contextlib import asynccontextmanager
from dataclasses import dataclass, field
from types import SimpleNamespace
from typing import Any, Final, cast

import pytest
from psycopg.pq import TransactionStatus
from psycopg_pool import AsyncConnectionPool

from ai_service.answering import store
from ai_service.answering.store import FoundChunk
from ai_service.gateway import (
    ChatRequest,
    ChatResult,
    EmbeddingResult,
    EmbedRequest,
    FakeGatewayClient,
    LookupRequest,
)
from ai_service.gateway.fake import FAKE_EMBED_MODEL, FAKE_PROVIDER
from ai_service.indexing import store as indexing_store
from ai_service.indexing.store import EmbeddingProfile
from ai_service.worker.handler import Conn

DIMENSIONS: Final = 4
PROFILE: Final = EmbeddingProfile(
    id=7, provider=FAKE_PROVIDER, model=FAKE_EMBED_MODEL, dimensions=DIMENSIONS
)


def found(
    number: int = 1, *, title: str = "Return policy", content: str = "Refunds.", tokens: int = 10
) -> FoundChunk:
    return FoundChunk(
        document_id=uuid.UUID(int=number),
        version_id=uuid.UUID(int=number + 100),
        chunk_id=uuid.UUID(int=number + 200),
        title=title,
        content=content,
        token_count=tokens,
    )


class FakeConn:
    def __init__(self, pool: "FakePool") -> None:
        self.pool = pool
        self.in_transaction = False
        self.workspace: str | None = None

    @property
    def info(self) -> SimpleNamespace:
        status = TransactionStatus.INTRANS if self.in_transaction else TransactionStatus.IDLE
        return SimpleNamespace(transaction_status=status)

    @asynccontextmanager
    async def transaction(self) -> AsyncIterator[None]:
        self.in_transaction = True
        try:
            yield
        finally:
            self.in_transaction = False
            self.workspace = None

    async def execute(self, query: str, params: tuple[str, ...]) -> None:
        assert "set_config('app.workspace_id', %s, true)" in query
        self.workspace = params[0]


class FakePool:
    """Counts the connections that are out, and can fail or hang on the n-th one."""

    def __init__(self) -> None:
        self.held = 0
        self.opened = 0
        self.error: BaseException | None = None
        self.hang_on: int | None = None

    @asynccontextmanager
    async def connection(self) -> AsyncIterator[FakeConn]:
        self.opened += 1
        if self.error is not None:
            raise self.error
        if self.hang_on == self.opened:
            await asyncio.Event().wait()
        self.held += 1
        try:
            yield FakeConn(self)
        finally:
            self.held -= 1

    async def open(self) -> None: ...

    async def close(self) -> None: ...

    def as_pool(self) -> AsyncConnectionPool[Conn]:
        return cast("AsyncConnectionPool[Conn]", self)


@dataclass
class Search:
    workspace: str | None
    profile_id: int
    query: list[float]
    limit: int


@dataclass
class CodeSearch:
    workspace: str | None
    profile_id: int
    codes: list[str]
    limit: int


@dataclass
class FakeStore:
    """The functions of ``indexing.store`` and ``answering.store`` that the service calls."""

    pool: FakePool
    profile: EmbeddingProfile | None = PROFILE
    chunks: list[FoundChunk] = field(default_factory=lambda: [found()])
    searches: list[Search] = field(default_factory=list)
    profile_workspaces: list[str | None] = field(default_factory=list)
    search_error: BaseException | None = None
    # What the full-text channel finds, whatever the codes are.
    code_chunks: list[FoundChunk] = field(default_factory=list)
    code_searches: list[CodeSearch] = field(default_factory=list)

    def install(self, monkeypatch: pytest.MonkeyPatch) -> None:
        monkeypatch.setattr(indexing_store, "load_profile", self.load_profile)
        monkeypatch.setattr(store, "search", self.search)
        monkeypatch.setattr(store, "search_codes", self.search_codes)

    async def load_profile(self, conn: object, provider: str) -> EmbeddingProfile | None:
        assert isinstance(conn, FakeConn)
        assert conn.in_transaction
        self.profile_workspaces.append(conn.workspace)
        assert provider == PROFILE.provider
        return self.profile

    async def search(
        self,
        conn: object,
        workspace_id: uuid.UUID,
        *,
        profile_id: int,
        query: Sequence[float],
        limit: int,
    ) -> list[FoundChunk]:
        assert isinstance(conn, FakeConn)
        assert conn.in_transaction
        # The transaction belongs to the workspace that is searched.
        assert conn.workspace == str(workspace_id)
        self.searches.append(Search(conn.workspace, profile_id, list(query), limit))
        if self.search_error is not None:
            raise self.search_error
        return self.chunks[:limit]

    async def search_codes(
        self,
        conn: object,
        workspace_id: uuid.UUID,
        *,
        profile_id: int,
        codes: Sequence[str],
        limit: int,
    ) -> list[FoundChunk]:
        assert isinstance(conn, FakeConn)
        assert conn.in_transaction
        assert conn.workspace == str(workspace_id)
        self.code_searches.append(CodeSearch(conn.workspace, profile_id, list(codes), limit))
        return self.code_chunks[:limit]


class SpyGateway(FakeGatewayClient):
    """The fake gateway, which refuses a call while a connection is out.

    ``fail`` and ``hang`` are by step: ``lookup``, ``embed`` or ``chat``. ``stored`` is what a
    lookup finds, ``embed_changes`` and ``chat_changes`` change the results.
    """

    def __init__(self, pool: FakePool, *, check_deadline: bool = True) -> None:
        super().__init__(DIMENSIONS)
        self.pool = pool
        self.fail: dict[str, BaseException] = {}
        self.hang: set[str] = set()
        self.stored: ChatResult | None = None
        self.embed_changes: dict[str, Any] = {}
        self.chat_changes: dict[str, Any] = {}
        self.check_deadline = check_deadline
        self.steps: list[str] = []

    def _check_deadline(self, context: Any) -> None:  # type: ignore[override]  # noqa: ANN401
        if self.check_deadline:
            super()._check_deadline(context)

    async def _enter(self, step: str, request: object) -> None:
        assert self.pool.held == 0, f"a connection is held during {step}"
        self.steps.append(step)
        if step in self.hang:
            self.calls.append(request)  # type: ignore[arg-type]
            await asyncio.Event().wait()
        if step in self.fail:
            # The call was made, although it failed.
            self.calls.append(request)  # type: ignore[arg-type]
            raise self.fail[step]

    async def lookup(self, request: LookupRequest) -> ChatResult | None:
        await self._enter("lookup", request)
        if self.stored is not None:
            self.calls.append(request)
            return self.stored
        return await super().lookup(request)

    async def embed(self, request: EmbedRequest) -> EmbeddingResult:
        await self._enter("embed", request)
        result = await super().embed(request)
        return result.model_copy(update=self.embed_changes)

    async def chat(self, request: ChatRequest) -> ChatResult:
        await self._enter("chat", request)
        result = await super().chat(request)
        return result.model_copy(update=self.chat_changes)

    def requests_of(self, kind: type) -> list[Any]:
        return [call for call in self.calls if isinstance(call, kind)]


@dataclass
class Env:
    pool: FakePool
    store: FakeStore
    gateway: SpyGateway


def make_env(monkeypatch: pytest.MonkeyPatch, *, check_deadline: bool = True) -> Env:
    pool = FakePool()
    fake_store = FakeStore(pool)
    fake_store.install(monkeypatch)
    return Env(pool, fake_store, SpyGateway(pool, check_deadline=check_deadline))

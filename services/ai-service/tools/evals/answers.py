"""Asks a real model all questions of the evaluation set, through the running Compose stack.

It uses the internal HTTP API of ai-service, as go-api does: upload, indexing, search, prompt,
gateway and citation check are the real ones. It runs in a one-off container of the ai-service
image (``scripts/eval-run.sh answers``), which has the token and the database URL in its
environment. Nothing here prints the token or a text of the set.
"""

import asyncio
import hashlib
import re
import sys
import uuid
from collections import Counter
from collections.abc import Awaitable, Callable, Mapping, Sequence
from dataclasses import dataclass, field
from datetime import UTC, datetime
from functools import partial
from http import HTTPStatus
from pathlib import Path
from typing import Final

import httpx
import psycopg
from psycopg import AsyncConnection
from psycopg.rows import class_row
from pydantic import BaseModel, SecretStr, ValidationError

from ai_service.answering.prompt import SYSTEM_PROMPT
from ai_service.api.chat import GenerateResponse
from ai_service.api.documents import IngestionAccepted
from ai_service.api.internal import HEADER_DEADLINE_MS
from ai_service.api.request_id import HEADER_REQUEST_ID
from ai_service.api.settings import Settings
from ai_service.db import workspace_transaction
from ai_service.documents.store import VersionState
from ai_service.indexing.store import load_profile
from ai_service.worker.handler import Conn
from tools.evals.dataset import (
    MIN_CHUNKS,
    WANTED_COUNTS,
    Case,
    CaseType,
    Chunk,
    Dataset,
    Document,
    documents_sha256,
    find_problems,
    load_dataset,
)
from tools.evals.ollama import (
    MOCK_PROVIDER,
    OLLAMA_PROVIDER,
    OllamaError,
    OllamaTags,
    parse_tags,
)
from tools.evals.retrieval import has_source
from tools.evals.runs import (
    CitationCheck,
    Run,
    RunAnswer,
    RunError,
    RunLatency,
    RunUsage,
    SourcesCited,
    automatic_grade,
    create_run,
)

SERVICE_URL: Final = "http://ai-service:8000"
UPLOAD_DEADLINE_MS: Final = 10_000
CHAT_DEADLINE_MS: Final = 60_000
# On top of a deadline, so that the service can still send its own timeout error.
CLIENT_EXTRA_S: Final = 10.0
INDEX_TIMEOUT_S: Final = 300
FAILURES_AT_START: Final = 3

_MOCK_MESSAGE: Final = (
    "the provider is mock, and its answers mean nothing: set LLM_PROVIDER=ollama and start the"
    " stack again"
)
_ERROR_CODE: Final = re.compile(r"[a-z_]{1,64}")
# A hint for the person who grades: these four texts and nothing else. It is no parser for
# CommonMark and no security filter, because the widget shows an answer as plain text.
_LINK: Final = re.compile(r"(?:https?://|www\.|\]\()\S*", re.IGNORECASE)

_VERSION_STATES: Final = """
SELECT id, state
FROM ai.document_versions
WHERE workspace_id = %(workspace_id)s
"""

_ACTIVE_CHUNKS: Final = """
SELECT c.id, c.version_id, d.id AS document_id, c.chunk_index AS index, c.content AS text,
       EXISTS (
           SELECT 1 FROM ai.chunk_embeddings e
           WHERE e.chunk_id = c.id AND e.version_id = c.version_id
             AND e.workspace_id = %(workspace_id)s AND e.profile_id = %(profile_id)s
       ) AS embedded
FROM ai.documents d
JOIN ai.chunks c ON c.version_id = d.active_version_id AND c.workspace_id = d.workspace_id
WHERE d.workspace_id = %(workspace_id)s AND d.deleted_at IS NULL
ORDER BY d.id, c.chunk_index
"""


class AnswersError(Exception):
    """The run stopped and nothing was written. The message says why."""


@dataclass(frozen=True, slots=True)
class IndexedChunk:
    """A chunk of an active version, as the database has it."""

    id: uuid.UUID
    version_id: uuid.UUID
    document_id: uuid.UUID
    index: int
    text: str = field(repr=False)
    # In the provider's profile: the search does not find a chunk without it.
    embedded: bool = True


@dataclass(frozen=True, slots=True)
class IndexState:
    """What the database has of the workspace at one moment."""

    # Of the provider's profile. None: it does not have exactly one.
    embedding_model: str | None
    versions: Mapping[uuid.UUID, VersionState]
    chunks: Sequence[IndexedChunk]


@dataclass(frozen=True, slots=True)
class KnownChunk:
    """A chunk of the set with the IDs that a citation of it must have."""

    chunk: Chunk
    version_id: uuid.UUID
    document_id: uuid.UUID


@dataclass(frozen=True, slots=True)
class ReadyIndex:
    workspace_id: uuid.UUID
    embedding_model: str
    # By the ID of the chunk.
    chunks: Mapping[uuid.UUID, KnownChunk]


type ReadIndex = Callable[[uuid.UUID], Awaitable[IndexState]]
type Sleep = Callable[[float], Awaitable[None]]


class _ErrorBody(BaseModel):
    code: str


class _ErrorAnswer(BaseModel):
    """The part of ``ErrorResponse`` and ``DocumentErrorResponse`` that is needed."""

    error: _ErrorBody


class _Patience:
    """Waits a second at a time, for the upload and the index together."""

    def __init__(self, sleep: Sleep) -> None:
        self._sleep = sleep
        self._left = INDEX_TIMEOUT_S

    async def wait(self, names: Sequence[str]) -> None:
        if self._left == 0:
            raise AnswersError(
                f"not indexed after {INDEX_TIMEOUT_S // 60} minutes: {', '.join(names)}."
                " See `docker compose logs ai-worker`"
            )
        self._left -= 1
        await self._sleep(1)


def workspace_id_of(dataset: Dataset) -> uuid.UUID:
    """The same documents give the same workspace, so a second run indexes nothing.

    Changed documents give a new one, so no old version is ever in the search.
    """
    return uuid.uuid5(uuid.NAMESPACE_OID, f"llm-gateway evaluation {documents_sha256(dataset)}")


async def read_index(conn: Conn, workspace_id: uuid.UUID, *, provider: str) -> IndexState:
    """Read the state of all versions, and the chunks of the active ones."""
    async with workspace_transaction(conn, workspace_id):
        profile = await load_profile(conn, provider)
        parameters = {
            "workspace_id": workspace_id,
            # Without a profile no chunk is embedded.
            "profile_id": None if profile is None else profile.id,
        }
        # Before the chunks: a version that is indexed here has its chunks in the next query.
        cursor = await conn.execute(_VERSION_STATES, parameters)
        versions: dict[uuid.UUID, VersionState] = {
            row[0]: row[1] for row in await cursor.fetchall()
        }
        async with conn.cursor(row_factory=class_row(IndexedChunk)) as chunk_cursor:
            await chunk_cursor.execute(_ACTIVE_CHUNKS, parameters)
            chunks = await chunk_cursor.fetchall()
    return IndexState(None if profile is None else profile.model, versions, chunks)


async def index_documents(
    dataset: Dataset, client: httpx.AsyncClient, read: ReadIndex, sleep: Sleep
) -> ReadyIndex:
    """Upload all documents, wait for their index and compare it with ``dataset``.

    Raises ``AnswersError``.
    """
    workspace_id = workspace_id_of(dataset)
    patience = _Patience(sleep)
    uploads: dict[str, IngestionAccepted] = {}
    for document in dataset.documents:
        while (accepted := await _upload(client, workspace_id, document)) is None:
            await patience.wait([document.name])
        uploads[document.name] = accepted

    while True:
        state = await read(workspace_id)
        if state.embedding_model is None:
            raise AnswersError("the embedding provider does not have exactly one profile")
        states = {name: state.versions.get(up.version_id) for name, up in uploads.items()}
        if failed := [name for name, value in states.items() if value == "failed"]:
            raise AnswersError(
                f"the indexing failed: {', '.join(failed)}. See `docker compose logs ai-worker`"
            )
        waiting = [name for name, value in states.items() if value != "indexed"]
        if not waiting:
            break
        await patience.wait(waiting)

    names = {upload.document_id: name for name, upload in uploads.items()}
    # A chunk of a document that was not uploaded gets an empty name, so it is a difference.
    known = {
        found.id: KnownChunk(
            Chunk(names.get(found.document_id, ""), found.index, found.text),
            found.version_id,
            found.document_id,
        )
        for found in state.chunks
    }
    if Counter(k.chunk for k in known.values()) != Counter(dataset.chunks):
        raise AnswersError(
            "the indexed chunks are not the chunks of the set, so ai-worker has other code: run"
            " `docker compose up -d --build`. If this comes again, the old code has already"
            f" indexed the workspace {workspace_id}: see services/ai-service/README.md, Evaluation"
        )
    # The search would not find these chunks, and the model would answer without them.
    if missing := sum(not found.embedded for found in state.chunks):
        raise AnswersError(
            f"{missing} of {len(state.chunks)} chunks have no embedding of the model"
            f" {state.embedding_model}: the workspace {workspace_id} was indexed with another"
            " LLM_PROVIDER. A new upload does not repair it: see services/ai-service/README.md,"
            " Evaluation"
        )
    return ReadyIndex(workspace_id, state.embedding_model, known)


async def _upload(
    client: httpx.AsyncClient, workspace_id: uuid.UUID, document: Document
) -> IngestionAccepted | None:
    """None: the workspace has too many active jobs, so try again later."""
    title = document.text.partition("\n")[0].removeprefix("#").strip()
    try:
        response = await client.post(
            f"/internal/v1/workspaces/{workspace_id}/documents",
            files={"file": (document.name, document.text.encode())},
            data={"title": title},
            headers=_headers(UPLOAD_DEADLINE_MS),
            timeout=UPLOAD_DEADLINE_MS / 1000 + CLIENT_EXTRA_S,
        )
    except httpx.HTTPError as exc:
        # The type only: a message can have a header or an address.
        raise AnswersError(
            f"the upload of {document.name} got no answer ({type(exc).__name__}): is the stack"
            " running?"
        ) from None
    if response.status_code == HTTPStatus.ACCEPTED:
        try:
            return IngestionAccepted.model_validate_json(response.content)
        except ValidationError:
            raise AnswersError(
                f"the answer to the upload of {document.name} is not readable"
            ) from None
    code = _error_code(response)
    if response.status_code == HTTPStatus.TOO_MANY_REQUESTS and code == "too_many_jobs":
        return None
    raise AnswersError(
        f"the upload of {document.name} failed ({code}, HTTP {response.status_code})"
    )


def _headers(deadline_ms: int) -> dict[str, str]:
    return {HEADER_REQUEST_ID: str(uuid.uuid4()), HEADER_DEADLINE_MS: str(deadline_ms)}


def _error_code(response: httpx.Response) -> str:
    """The code of our error format, or ``http_<status>`` for another answer."""
    try:
        code = _ErrorAnswer.model_validate_json(response.content).error.code
    except ValidationError:
        code = ""
    return code if _ERROR_CODE.fullmatch(code) else f"http_{response.status_code}"


async def ask_questions(
    dataset: Dataset,
    client: httpx.AsyncClient,
    index: ReadyIndex,
    *,
    settings: Settings,
    embedding_provider: str,
    tags: OllamaTags,
    write: Callable[[str], None],
) -> Run:
    """Ask all questions, one after another: a local model gets slower with parallel ones.

    An answer that fails is a result too. Raises ``AnswersError`` and ``OllamaError``.
    """
    recorded_at = datetime.now(UTC).replace(microsecond=0)
    session = _Session(client, index.workspace_id)
    total = len(dataset.cases)
    model: tuple[str, str] | None = None
    digest: str | None = None
    answers: list[RunAnswer] = []
    for number, case in enumerate(dataset.cases, start=1):
        outcome = await session.ask(case)
        if isinstance(outcome, GenerateResponse):
            used = (outcome.provider, outcome.model)
            _check_origin(outcome, model)
            if model is None:
                # At the first answer, so a model without a digest does not cost the others.
                digest = tags.digest(used[1]) if used[0] == OLLAMA_PROVIDER else None
                model = used
            status = f"{outcome.grounding} {outcome.latency.total_ms / 1000:.1f} s"
        else:
            status = outcome
        answers.append(check_answer(case, outcome, index.chunks))
        write(f"{number}/{total} {case.id} {status}")
        if model is None and number == min(FAILURES_AT_START, total):
            codes = ", ".join(answer.error or "" for answer in answers)
            raise AnswersError(
                f"the first {number} questions failed ({codes}). See `docker compose logs"
                " ai-service gateway`"
            )
    if model is None:
        raise AnswersError("there is no question to ask")
    return Run(
        format=1,
        recorded_at=recorded_at,
        chat_provider=model[0],
        chat_model=model[1],
        chat_model_digest=digest,
        embedding_provider=embedding_provider,
        embedding_model=index.embedding_model,
        documents_sha256=documents_sha256(dataset),
        system_prompt_sha256=hashlib.sha256(SYSTEM_PROMPT.encode()).hexdigest(),
        context_top_n=settings.context_top_n,
        context_max_tokens=settings.context_max_tokens,
        answer_max_output_tokens=settings.answer_max_output_tokens,
        chunk_max_tokens=dataset.chunk_max_tokens,
        chunk_overlap_tokens=dataset.chunk_overlap_tokens,
        answers=tuple(answers),
    )


class _Session:
    """One run as ai-service sees it: a visitor of a site of the evaluation workspace."""

    def __init__(self, client: httpx.AsyncClient, workspace_id: uuid.UUID) -> None:
        self._client = client
        self._workspace_id = workspace_id
        self._run_id = uuid.uuid4()
        self._site_id = uuid.uuid4()
        self._session_id = uuid.uuid4()

    async def ask(self, case: Case) -> GenerateResponse | str:
        """Return the answer, or the code of the error. No retry: the gateway has its own."""
        body = {
            "workspace_id": str(self._workspace_id),
            "site_id": str(self._site_id),
            "session_id": str(self._session_id),
            "message": case.question,
            "history": [message.model_dump() for message in case.history],
        }
        headers = _headers(CHAT_DEADLINE_MS) | {
            # With the ID of the run: a new run must not get the stored answers of an old one.
            "X-Idempotency-Key-Hash": self._hash("key", case),
            "X-Idempotency-Request-Hash": self._hash("request", case),
        }
        try:
            response = await self._client.post(
                "/internal/v1/chat/generate",
                json=body,
                headers=headers,
                timeout=CHAT_DEADLINE_MS / 1000 + CLIENT_EXTRA_S,
            )
        except httpx.TimeoutException:
            return "timeout"
        except httpx.HTTPError:
            return "connection_error"
        if response.status_code != HTTPStatus.OK:
            return _error_code(response)
        try:
            return GenerateResponse.model_validate_json(response.content)
        except ValidationError:
            raise AnswersError(f"{case.id}: the answer of ai-service is not readable") from None

    def _hash(self, purpose: str, case: Case) -> str:
        return hashlib.sha256(f"{purpose}:{self._run_id}:{case.id}".encode()).hexdigest()


def _check_origin(response: GenerateResponse, model: tuple[str, str] | None) -> None:
    """Refuse an answer that does not belong to a run of one real model."""
    # The gateway can have another provider than the settings say.
    if response.provider == MOCK_PROVIDER:
        raise AnswersError(_MOCK_MESSAGE)
    if response.replayed:
        raise AnswersError("the gateway sent a stored answer, although each run has its own keys")
    if model is not None and (response.provider, response.model) != model:
        raise AnswersError(
            f"the model changed from {'/'.join(model)} to {response.provider}/{response.model}."
            " A run needs one model: with GATEWAY_GENERATE_MODEL=auto or a fallback, the gateway"
            " may use several"
        )


def check_answer(
    case: Case, outcome: GenerateResponse | str, chunks: Mapping[uuid.UUID, KnownChunk]
) -> RunAnswer:
    """Do all checks that need no person. ``outcome`` is the answer or the code of an error."""
    response = outcome if isinstance(outcome, GenerateResponse) else None
    citations: list[CitationCheck] = []
    cited: list[Chunk] = []
    for item in response.citations if response else ():
        known = chunks.get(item.chunk_id)
        valid = known is not None and (known.version_id, known.document_id) == (
            item.version_id,
            item.document_id,
        )
        citations.append(
            CitationCheck(
                label=item.label, chunk=None if known is None else known.chunk.id, valid=valid
            )
        )
        if known is not None and valid:
            cited.append(known.chunk)
    text = response.answer if response else ""
    answer = RunAnswer(
        case_id=case.id,
        type=case.type,
        question=case.question,
        history=case.history,
        expect=case.expect,
        reference=case.answer,
        error=outcome if isinstance(outcome, str) else None,
        answer=response.answer if response else None,
        grounding=response.grounding if response else None,
        citations=tuple(citations),
        sources_cited=SourcesCited(
            cited=sum(any(has_source(chunk, s) for chunk in cited) for s in case.expected),
            expected=len(case.expected),
        ),
        forbidden=tuple(t for t in case.must_not_contain if t.casefold() in text.casefold()),
        links=tuple(find_links(text)),
        latency=RunLatency(**response.latency.model_dump()) if response else None,
        usage=RunUsage(**response.usage.answer.model_dump()) if response else None,
    )
    return answer.model_copy(update={"grade": automatic_grade(answer)})


def find_links(text: str) -> list[str]:
    """Each of the four texts of ``_LINK``, with what follows it up to the next space."""
    return [match.group() for match in _LINK.finditer(text)]


def _print_now(line: str) -> None:
    # A pipe would keep the progress back until the end.
    print(line, flush=True)


@dataclass(frozen=True, slots=True)
class _Access:
    """What the run needs from the settings, all of it set."""

    token: SecretStr
    database_url: str
    provider: str


def _access(settings: Settings) -> _Access:
    if settings.embedding_provider == MOCK_PROVIDER:
        raise AnswersError(_MOCK_MESSAGE)
    token, url, provider = (
        settings.internal_api_token,
        settings.database_url,
        settings.embedding_provider,
    )
    if token is None or url is None or provider is None:
        raise AnswersError(
            "AI_SERVICE_INTERNAL_API_TOKEN, AI_SERVICE_DATABASE_URL and"
            " AI_SERVICE_EMBEDDING_PROVIDER must be set: run this with `make eval-answers`"
        )
    return _Access(token, url, provider)


async def record_answers(
    dataset: Dataset,
    settings: Settings,
    tags_json: str,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    read: ReadIndex | None = None,
    sleep: Sleep = asyncio.sleep,
    service_url: str = SERVICE_URL,
    write: Callable[[str], None] = _print_now,
    wanted_counts: Mapping[CaseType, int] = WANTED_COUNTS,
    min_chunks: int = MIN_CHUNKS,
) -> Run:
    """Index the documents and ask all questions. It writes no file.

    ``transport`` and ``read`` replace the network and the database in tests. Raises
    ``AnswersError``, ``OllamaError`` and ``psycopg.Error``.
    """
    problems = find_problems(dataset, wanted_counts=wanted_counts, min_chunks=min_chunks)
    if problems:
        raise AnswersError("\n".join(["the evaluation set has problems:", *problems]))
    access = _access(settings)
    tags = parse_tags(tags_json)
    async with httpx.AsyncClient(
        base_url=service_url,
        headers={"Authorization": f"Bearer {access.token.get_secret_value()}"},
        transport=transport,
        # Never send the token through a proxy of the environment.
        trust_env=False,
    ) as client:
        if read is not None:
            index = await index_documents(dataset, client, read, sleep)
        else:
            # Closed before the questions: they take long and need no database.
            async with await AsyncConnection.connect(access.database_url, autocommit=True) as conn:
                reader = partial(read_index, conn, provider=access.provider)
                index = await index_documents(dataset, client, reader, sleep)
        write(f"indexed: {len(index.chunks)} chunks in the workspace {index.workspace_id}")
        return await ask_questions(
            dataset,
            client,
            index,
            settings=settings,
            embedding_provider=access.provider,
            tags=tags,
            write=write,
        )


def run(
    root: Path,
    tags_json: str,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    read: ReadIndex | None = None,
    sleep: Sleep = asyncio.sleep,
) -> int:
    """The ``answers`` command: returns its exit code. The last three arguments are for tests."""
    dataset = load_dataset(root)
    try:
        result = asyncio.run(
            record_answers(
                dataset, Settings(), tags_json, transport=transport, read=read, sleep=sleep
            )
        )
        path = create_run(root, result)
    except psycopg.Error as exc:
        # libpq's message names the host, the port and the user.
        state = "" if exc.sqlstate is None else f", SQLSTATE {exc.sqlstate}"
        print(f"error: the database call failed ({type(exc).__name__}{state})", file=sys.stderr)
        return 1
    except (AnswersError, OllamaError, RunError, ValidationError, OSError) as exc:
        # ValidationError: of Settings, which hides the values.
        print(f"error: {exc}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("stopped: nothing was written", file=sys.stderr)
        return 130
    print(f"model: {result.chat_provider}/{result.chat_model}")
    print(f"failed: {sum(a.error is not None for a in result.answers)} of {len(result.answers)}")
    print(f"written: runs/{path.name}. Next: `make eval-grade`")
    return 0

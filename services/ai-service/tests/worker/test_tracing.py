"""The trace and the request ID of a job (LGW-76): the span per attempt and what it carries.

On the fake database and the virtual clock, like the rest of this directory. The provider has
the sampler and processors of the exporting mode, with an in-memory exporter.
"""

import asyncio
import json
import logging
import re
import uuid
from collections.abc import AsyncIterator, Iterator
from contextlib import asynccontextmanager
from dataclasses import replace
from pathlib import Path

import httpx
import psycopg
import pytest
from opentelemetry import trace
from opentelemetry.sdk.trace import ReadableSpan, TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.sdk.trace.sampling import ParentBased
from opentelemetry.trace import SpanKind, StatusCode
from pydantic import SecretStr

from ai_service import queue
from ai_service.gateway.embeddings import HttpEmbeddingClient
from ai_service.gateway.http import new_http_client
from ai_service.indexing.handler import IndexingHandler
from ai_service.queue import Job, ReapResult
from ai_service.request_context import current_request_id, is_valid_request_id
from ai_service.telemetry import (
    ENV_ENDPOINT,
    ENV_SDK_DISABLED,
    ENV_TRACES_ENDPOINT,
    DropHealthProbes,
    RequestIdSpanProcessor,
    build_tracer_provider,
)
from ai_service.worker.handler import (
    Activate,
    FinalJobError,
    JobErrorCode,
    JobHandler,
    RetryableJobError,
)
from ai_service.worker.health import HealthFiles
from ai_service.worker.runner import Worker
from indexing.fakes import PROFILE, STORAGE_PATH, FakeReader, FakeStore

from .conftest import LIMIT_S, make_settings
from .fakes import HANG, FakeDatabase, FakeHandler, make_job

SECRET = "secret-marker"  # noqa: S105
TRACE_ID = "4bf92f3577b34da6a3ce929d0e0e4736"
PARENT_SPAN_ID = "00f067aa0ba902b7"
TRACEPARENT = f"00-{TRACE_ID}-{PARENT_SPAN_ID}-01"
REQUEST_ID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
GATEWAY = "http://gateway.test:8081"


@pytest.fixture
def exporter() -> InMemorySpanExporter:
    return InMemorySpanExporter()


@pytest.fixture
def provider(exporter: InMemorySpanExporter) -> Iterator[TracerProvider]:
    tp = TracerProvider(sampler=ParentBased(root=DropHealthProbes()))
    tp.add_span_processor(RequestIdSpanProcessor())
    tp.add_span_processor(SimpleSpanProcessor(exporter))
    yield tp
    tp.shutdown()


@pytest.fixture
def store(monkeypatch: pytest.MonkeyPatch) -> FakeStore:
    """With the chunks saved already, as in test_indexing.py: the clock cannot wait for the
    thread that would chunk the file."""
    fake = FakeStore()
    fake.install(monkeypatch)
    fake.add_chunks("alpha", "bravo")
    return fake


@asynccontextmanager
async def traced_worker(
    handler: JobHandler | None,
    provider: trace.TracerProvider,
    health_dir: Path,
    **settings: float,
) -> AsyncIterator[asyncio.Event]:
    stop = asyncio.Event()
    worker = Worker(
        make_settings(**settings),
        handler,
        stop=stop,
        health=HealthFiles(health_dir),
        tracer_provider=provider,
    )
    async with asyncio.timeout(LIMIT_S), asyncio.TaskGroup() as group:
        group.create_task(worker.run())
        try:
            yield stop
        finally:
            stop.set()


def traced_job(*, attempts: int = 1) -> Job:
    return replace(make_job(attempts=attempts), traceparent=TRACEPARENT, request_id=REQUEST_ID)


async def run_jobs(
    db: FakeDatabase,
    handler: JobHandler,
    provider: trace.TracerProvider,
    health_dir: Path,
    *jobs: Job,
) -> None:
    """Run a worker until it has ended the jobs and asked for the next one."""
    claims = len(db.times("claim"))
    db.jobs.extend(jobs)
    async with traced_worker(handler, provider, health_dir):
        await db.until("claim", claims + len(jobs) + 1)


def succeeding(db: FakeDatabase) -> FakeHandler:
    async def process(_: Job) -> Activate:
        return db.activate

    return FakeHandler(process)


def trace_id_of(span: ReadableSpan) -> str:
    assert span.context is not None
    return trace.format_trace_id(span.context.trace_id)


def parent_id_of(span: ReadableSpan) -> str | None:
    return None if span.parent is None else trace.format_span_id(span.parent.span_id)


def job_spans(exporter: InMemorySpanExporter) -> list[ReadableSpan]:
    return [span for span in exporter.get_finished_spans() if span.name == "index job"]


# --- One span per attempt --------------------------------------------------------------


async def test_a_completed_job_is_one_span_in_the_uploads_trace(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
) -> None:
    job = traced_job()

    await run_jobs(db, succeeding(db), provider, health_dir, job)

    (span,) = exporter.get_finished_spans()
    assert (span.name, span.kind) == ("index job", SpanKind.CONSUMER)
    assert (trace_id_of(span), parent_id_of(span)) == (TRACE_ID, PARENT_SPAN_ID)
    assert dict(span.attributes or {}) == {
        "job.id": str(job.id),
        "job.attempt": 1,
        "workspace_id": str(job.workspace_id),
        "document_id": str(job.document_id),
        "version_id": str(job.version_id),
        "request_id": REQUEST_ID,
        "job.status": "completed",
    }
    assert span.status.status_code is StatusCode.UNSET
    assert not span.events


async def test_a_retry_in_another_worker_has_the_same_trace_and_parent(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
) -> None:
    job = traced_job()

    async def process(job: Job) -> Activate:
        if job.attempts == 1:
            raise ValueError
        return db.activate

    # Two Worker instances, as after a restart.
    for attempt in (job, replace(job, attempts=2)):
        await run_jobs(db, FakeHandler(process), provider, health_dir, attempt)

    first, second = job_spans(exporter)
    assert [(s.attributes or {})["job.attempt"] for s in (first, second)] == [1, 2]
    assert {(trace_id_of(s), parent_id_of(s)) for s in (first, second)} == {
        (TRACE_ID, PARENT_SPAN_ID)
    }
    assert first.context is not None
    assert second.context is not None
    assert first.context.span_id != second.context.span_id


# --- Outcomes --------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("case", "status", "description"),
    [
        ("retry", "retry_wait", "internal_error"),
        ("own-code", "retry_wait", "embedding_unavailable"),
        ("final", "failed", "budget_exceeded"),
        ("dead", "dead", "internal_error"),
        ("activate-raises", "retry_wait", "internal_error"),
        ("lease-lost-heartbeat", "lease_lost", "lease_lost"),
        ("lease-lost-complete", "lease_lost", "lease_lost"),
        ("lease-lost-retry", "lease_lost", "lease_lost"),
        ("lease-lost-fail", "lease_lost", "lease_lost"),
        ("unknown", "unknown", "internal_error"),
        ("shutdown", "retry_wait", "worker_shutdown"),
    ],
)
async def test_the_span_has_the_outcome_and_no_exception_message(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
    case: str,
    status: str,
    description: str,
) -> None:
    errors: dict[str, BaseException] = {
        "retry": ValueError(SECRET),
        "own-code": RetryableJobError(JobErrorCode.EMBEDDING_UNAVAILABLE),
        "final": FinalJobError(JobErrorCode.BUDGET_EXCEEDED),
        "dead": ValueError(SECRET),
        "lease-lost-retry": ValueError(SECRET),
        "lease-lost-fail": FinalJobError(JobErrorCode.BUDGET_EXCEEDED),
        "unknown": ValueError(SECRET),
    }
    if case in errors:
        errors[case].__cause__ = RuntimeError(SECRET)
    if case == "dead":
        db.retries.then("dead")
    elif case == "lease-lost-retry":
        db.retries.then(None)
    elif case == "lease-lost-fail":
        db.fails.then(False)
    elif case == "lease-lost-complete":
        db.completes.then(False)
    elif case == "lease-lost-heartbeat":
        db.heartbeats.then(False)
    elif case == "unknown":
        db.retries.then(psycopg.OperationalError(SECRET))
    elif case == "activate-raises":
        db.activations.then(ValueError(SECRET))
    started = asyncio.Event()

    async def process(_: Job) -> Activate:
        started.set()
        if case in ("lease-lost-heartbeat", "shutdown"):
            await asyncio.sleep(HANG.seconds)
        if case in errors:
            raise errors[case]
        return db.activate

    db.jobs.append(traced_job())
    async with traced_worker(FakeHandler(process), provider, health_dir) as stop:
        await started.wait()
        if case == "shutdown":
            stop.set()
        else:
            await db.until("claim", 2)

    (span,) = exporter.get_finished_spans()
    assert (span.attributes or {})["job.status"] == status
    assert span.status.status_code is StatusCode.ERROR
    assert span.status.description == description
    assert not span.events
    assert SECRET not in span.to_json()


async def test_an_error_that_escapes_the_span_leaves_no_message_on_it(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
) -> None:
    # A bug in the heartbeat is the one error that goes through the span and ends the worker.
    db.heartbeats.then(ValueError(SECRET))
    db.jobs.append(traced_job())

    async def process(_: Job) -> Activate:
        await asyncio.sleep(HANG.seconds)
        return db.activate

    with pytest.raises(ExceptionGroup):
        async with traced_worker(FakeHandler(process), provider, health_dir):
            await asyncio.sleep(LIMIT_S / 2)

    (span,) = exporter.get_finished_spans()
    assert not span.events
    assert span.status.description is None
    assert SECRET not in span.to_json()


async def test_a_job_without_a_handler_connection_still_ends_its_span(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
) -> None:
    async with traced_worker(succeeding(db), provider, health_dir, worker_reap_interval_s=3_600):
        await db.until("claim")
        await db.until("reap")
        db.connects.then(psycopg.OperationalError(SECRET))
        db.jobs.append(traced_job())
        await db.until("claim", 3)

    (span,) = exporter.get_finished_spans()
    assert (span.attributes or {})["job.status"] == "retry_wait"
    assert SECRET not in span.to_json()


# --- A job without a usable context ----------------------------------------------------


@pytest.mark.parametrize(
    ("traceparent", "request_id"),
    [
        (None, None),
        ("", ""),
        ("garbage", "not-an-id"),
        (f"00-{'0' * 32}-{PARENT_SPAN_ID}-01", REQUEST_ID + "\n"),
        ("00-zz\x00", SECRET),
    ],
    ids=["missing", "empty", "garbage", "zero-trace", "control-characters"],
)
async def test_a_job_without_a_usable_context_completes_with_new_ids(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
    traceparent: str | None,
    request_id: str | None,
) -> None:
    job = replace(make_job(), traceparent=traceparent, request_id=request_id)

    await run_jobs(db, succeeding(db), provider, health_dir, job)

    (span,) = exporter.get_finished_spans()
    attributes = span.attributes or {}
    assert attributes["job.status"] == "completed"
    assert span.parent is None
    assert int(trace_id_of(span), 16) != 0
    assert trace_id_of(span) != TRACE_ID
    new_id = str(attributes["request_id"])
    assert is_valid_request_id(new_id)
    assert new_id != request_id


async def test_each_job_without_a_request_id_gets_its_own(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
) -> None:
    await run_jobs(db, succeeding(db), provider, health_dir, make_job(), make_job())

    ids = [uuid.UUID(str((s.attributes or {})["request_id"])) for s in job_spans(exporter)]
    assert len(set(ids)) == 2


@pytest.mark.parametrize("first_fails", [False, True], ids=["completed", "failed"])
async def test_the_context_of_a_job_does_not_reach_the_next_one_or_the_polling(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
    monkeypatch: pytest.MonkeyPatch,
    first_fails: bool,
) -> None:
    at_claim: list[tuple[str | None, bool]] = []
    claim = queue.claim

    async def recording_claim(*args: object, **kwargs: object) -> Job | None:
        span_context = trace.get_current_span().get_span_context()
        at_claim.append((current_request_id(), span_context.is_valid))
        return await claim(*args, **kwargs)  # type: ignore[arg-type]

    monkeypatch.setattr(queue, "claim", recording_claim)
    first, second = traced_job(), make_job()

    async def process(job: Job) -> Activate:
        if first_fails and job == first:
            raise ValueError
        return db.activate

    await run_jobs(db, FakeHandler(process), provider, health_dir, first, second)

    assert at_claim == [(None, False)] * 3
    _, span = job_spans(exporter)
    assert trace_id_of(span) != TRACE_ID
    assert span.parent is None
    assert (span.attributes or {})["request_id"] != REQUEST_ID


async def test_polling_heartbeats_and_the_reaper_create_no_spans(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
) -> None:
    db.reaps.default = ReapResult(retried=1, dead=1)

    async with traced_worker(succeeding(db), provider, health_dir):
        await db.until("claim", 5)
        await db.until("reap", 3)
    assert exporter.get_finished_spans() == ()

    async def slow(_: Job) -> Activate:
        await db.until("heartbeat", 3)
        return db.activate

    await run_jobs(db, FakeHandler(slow), provider, health_dir, traced_job())

    assert [span.name for span in exporter.get_finished_spans()] == ["index job"]


# --- The gateway calls of a job --------------------------------------------------------


def embeddings(request: httpx.Request) -> httpx.Response:
    texts = json.loads(request.content)["texts"]
    return httpx.Response(
        200,
        json={
            "vectors": [[0.0, 0.0, 0.0, 1.0]] * len(texts),
            "provider": PROFILE.provider,
            "model": PROFILE.model,
            "dimensions": PROFILE.dimensions,
            "usage": {"input_tokens": 1, "output_tokens": 0},
            "usage_source": "estimated",
            "request_id": request.headers["X-Request-ID"],
        },
    )


def indexing_handler(client: httpx.AsyncClient) -> IndexingHandler:
    return IndexingHandler(
        FakeReader(),
        HttpEmbeddingClient(client, base_url=GATEWAY, token=SecretStr("token")),
        provider="mock",
        batch_size=1,
        embedding_timeout_s=60.0,
        chunk_max_tokens=500,
        chunk_overlap_tokens=80,
    )


async def test_gateway_calls_of_a_job_carry_its_trace_and_request_id(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
    store: FakeStore,
    caplog: pytest.LogCaptureFixture,
) -> None:
    caplog.set_level(logging.INFO)
    requests: list[httpx.Request] = []

    def gateway(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        return embeddings(request)

    async with new_http_client(1.0, provider, transport=httpx.MockTransport(gateway)) as client:
        await run_jobs(db, indexing_handler(client), provider, health_dir, traced_job())

    (job_span,) = job_spans(exporter)
    calls = [s for s in exporter.get_finished_spans() if s.kind is SpanKind.CLIENT]
    # A batch per chunk.
    assert len(requests) == len(calls) == 2
    assert job_span.context is not None
    for request, call in zip(requests, calls, strict=True):
        assert call.parent is not None
        assert call.parent.span_id == job_span.context.span_id
        assert call.context is not None
        assert request.headers["traceparent"] == f"00-{TRACE_ID}-{call.context.span_id:016x}-01"
        assert request.headers["X-Request-ID"] == REQUEST_ID
        assert (call.attributes or {})["request_id"] == REQUEST_ID
    batches = [r.getMessage() for r in caplog.records if ": embedded " in r.getMessage()]
    assert len(batches) == len(requests)
    assert all(f"request {REQUEST_ID}: " in line for line in batches)
    # No document text and no path on any span.
    everything = "".join(span.to_json() for span in exporter.get_finished_spans())
    for text in ("alpha", "bravo", STORAGE_PATH):
        assert text not in everything


@pytest.mark.usefixtures("store")
@pytest.mark.parametrize(
    "error", [httpx.ConnectError, httpx.ReadTimeout], ids=lambda error: error.__name__
)
async def test_a_failed_gateway_call_leaves_no_exception_message_on_any_span(
    db: FakeDatabase,
    provider: TracerProvider,
    exporter: InMemorySpanExporter,
    health_dir: Path,
    error: type[httpx.TransportError],
) -> None:
    def gateway(request: httpx.Request) -> httpx.Response:
        raise error(SECRET, request=request)

    async with new_http_client(1.0, provider, transport=httpx.MockTransport(gateway)) as client:
        await run_jobs(db, indexing_handler(client), provider, health_dir, traced_job())

    spans = exporter.get_finished_spans()
    calls = [span for span in spans if span.kind is SpanKind.CLIENT]
    assert calls
    assert {(call.status.status_code, call.status.description) for call in calls} == {
        (StatusCode.ERROR, error.__name__)
    }
    leaking = [span.name for span in spans if SECRET in span.to_json()]
    assert leaking == []
    (job_span,) = job_spans(exporter)
    assert (job_span.attributes or {})["job.status"] == "retry_wait"
    assert job_span.status.description == "embedding_unavailable"


# --- The "started" line and the tracing modes ------------------------------------------


@pytest.mark.parametrize(
    ("environ", "stored", "expected"),
    [
        ({}, True, TRACE_ID),
        ({}, False, "[0-9a-f]{32}"),
        ({ENV_SDK_DISABLED: "true"}, True, TRACE_ID),
        ({ENV_SDK_DISABLED: "true"}, False, "-"),
    ],
    ids=["no-export", "no-export-new-trace", "disabled", "disabled-no-trace"],
)
async def test_without_export_the_job_runs_and_the_started_line_has_both_ids(
    db: FakeDatabase,
    health_dir: Path,
    caplog: pytest.LogCaptureFixture,
    environ: dict[str, str],
    stored: bool,
    expected: str,
) -> None:
    caplog.set_level(logging.INFO)
    tp = build_tracer_provider(environ, default_service_name="ai-worker")
    job = traced_job() if stored else make_job()
    seen: list[str | None] = []

    async def process(_: Job) -> Activate:
        seen.append(current_request_id())
        return db.activate

    await run_jobs(db, FakeHandler(process), tp, health_dir, job)

    (request_id,) = seen
    assert request_id is not None
    assert is_valid_request_id(request_id)
    if stored:
        assert request_id == REQUEST_ID
    (line,) = [r.getMessage() for r in caplog.records if ": started: " in r.getMessage()]
    assert re.fullmatch(
        f"job {job.id}: started: request {request_id}, trace {expected},"
        f" workspace {job.workspace_id}, version {job.version_id}, attempt 1 of 5",
        line,
    ), line
    assert db.ending() == ["complete", "activate", "commit"]


async def test_an_unreachable_collector_fails_no_job(
    db: FakeDatabase, health_dir: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    for name in ("HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.delenv(ENV_SDK_DISABLED, raising=False)
    monkeypatch.delenv(ENV_TRACES_ENDPOINT, raising=False)
    # Nothing listens on port 1; the exporter reads these variables itself.
    monkeypatch.setenv(ENV_ENDPOINT, "http://127.0.0.1:1")
    monkeypatch.setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "1")
    tp = build_tracer_provider(default_service_name="ai-worker")
    assert isinstance(tp, TracerProvider)

    try:
        await run_jobs(db, succeeding(db), tp, health_dir, traced_job())
        tp.force_flush(timeout_millis=2000)
    finally:
        tp.shutdown()

    assert db.ending() == ["complete", "activate", "commit"]

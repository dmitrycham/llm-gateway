"""tools.evals.answers: a fake ai-service and a fake index. No network, database or waiting."""

import json
import os
import shutil
import uuid
from collections.abc import Callable, Mapping
from dataclasses import replace
from pathlib import Path
from typing import Any

import httpx
import psycopg
import pytest

from ai_service.api.settings import Settings
from evals.sets import COUNTS, DOCUMENTS, MIN_CHUNKS, PARCEL, cases, write_set
from tools.evals import answers, runs
from tools.evals.dataset import Dataset, load_dataset
from tools.evals.ollama import OllamaError

DATA = Path(__file__).resolve().parents[4] / "data" / "evaluations"
TOKEN = "internal-token-marker"  # noqa: S105
TAGS = json.dumps({"models": [{"name": "qwen3.5:4b", "digest": "chat-digest"}]})
CASES = 5

Reply = httpx.Response | type[httpx.TransportError]


def error(status: int, code: str) -> httpx.Response:
    body = {"error": {"code": code, "message": TOKEN, "retryable": False}}
    return httpx.Response(status, json=body)


def document_id(name: str) -> uuid.UUID:
    return uuid.uuid5(uuid.NAMESPACE_URL, f"document {name}")


def version_id(name: str) -> uuid.UUID:
    return uuid.uuid5(uuid.NAMESPACE_URL, f"version {name}")


class Stack:
    """ai-service and its database: uploads make chunks, questions get an answer."""

    def __init__(self, dataset: Dataset) -> None:
        self.dataset = dataset
        self.uploads: list[httpx.Request] = []
        self.chats: list[httpx.Request] = []
        self.sleeps: list[float] = []
        self.reads = 0
        # Replies that come before the normal ones.
        self.upload_replies: list[Reply] = []
        # By the number of the question, from 1.
        self.chat_replies: dict[int, Reply] = {}
        self.answer: dict[str, Any] = {}
        self.versions: Callable[[str], str | None] = lambda name: "indexed"
        self.chunks = [
            answers.IndexedChunk(
                uuid.uuid4(),
                version_id(c.document),
                document_id(c.document),
                c.index,
                c.text,
            )
            for c in dataset.chunks
        ]
        self.embedding_model: str | None = "nomic-embed-text"

    def citation(self, document: str, **fields: str) -> dict[str, Any]:
        chunk = next(c for c in self.chunks if c.document_id == document_id(document))
        return {
            "label": "S1",
            "document_id": str(document_id(document)),
            "version_id": str(version_id(document)),
            "chunk_id": str(chunk.id),
            "title_at_generation": "Title",
        } | fields

    def response(self, **fields: Any) -> httpx.Response:  # noqa: ANN401
        usage = {"input_tokens": 100, "output_tokens": 10}
        body = {
            "answer": "An answer.",
            "grounding": "cited",
            "citations": [],
            "replayed": False,
            "provider": "ollama",
            "model": "qwen3.5:4b",
            "usage": {"answer": usage, "request": {"input_tokens": 999, "output_tokens": 99}},
            "latency": {"total_ms": 8100, "condense_ms": 0, "retrieval_ms": 100, "llm_ms": 8000},
            "request_id": "r",
        } | fields
        return httpx.Response(200, json=body)

    def handle(self, request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/documents"):
            self.uploads.append(request)
            if self.upload_replies:
                return self._give(self.upload_replies.pop(0), request)
            name = request.content.split(b'filename="')[1].split(b'"')[0].decode()
            body = {
                "document_id": str(document_id(name)),
                "version_id": str(version_id(name)),
                "job_id": str(uuid.uuid4()),
                "deduplicated": False,
            }
            return httpx.Response(202, json=body)
        self.chats.append(request)
        reply = self.chat_replies.get(len(self.chats))
        if reply is not None:
            return self._give(reply, request)
        return self.response(**self.answer)

    @staticmethod
    def _give(reply: Reply, request: httpx.Request) -> httpx.Response:
        if isinstance(reply, httpx.Response):
            return reply
        raise reply(f"failed with {TOKEN}", request=request)

    async def read(self, workspace_id: uuid.UUID) -> answers.IndexState:
        self.reads += 1
        states: dict[uuid.UUID, Any] = {
            version_id(d.name): state
            for d in self.dataset.documents
            if (state := self.versions(d.name)) is not None
        }
        return answers.IndexState(self.embedding_model, states, self.chunks)

    async def sleep(self, seconds: float) -> None:
        self.sleeps.append(seconds)


def settings(**fields: Any) -> Settings:  # noqa: ANN401
    values: dict[str, Any] = {
        "database_url": "postgresql://ai_service@db.test/llm",
        "internal_api_token": TOKEN,
        "embedding_provider": "ollama",
        "context_top_n": 4,
        "context_max_tokens": 2000,
        "answer_max_output_tokens": 700,
    } | fields
    return Settings(**values)


@pytest.fixture
def stack(tmp_path: Path) -> Stack:
    write_set(tmp_path)
    return Stack(load_dataset(tmp_path))


async def record(
    stack: Stack,
    lines: list[str] | None = None,
    *,
    used: Settings | None = None,
    tags_json: str = TAGS,
) -> runs.Run:
    printed = [] if lines is None else lines
    return await answers.record_answers(
        stack.dataset,
        used or settings(),
        tags_json,
        transport=httpx.MockTransport(stack.handle),
        read=stack.read,
        sleep=stack.sleep,
        write=printed.append,
        wanted_counts=COUNTS,
        min_chunks=MIN_CHUNKS,
    )


def test_the_workspace_comes_from_the_documents(tmp_path: Path) -> None:
    def workspace(name: str, documents: Mapping[str, str]) -> uuid.UUID:
        root = write_set(tmp_path / name, documents=documents)
        return answers.workspace_id_of(load_dataset(root))

    renamed = {"shipping.md": DOCUMENTS["delivery.md"], "returns.md": DOCUMENTS["returns.md"]}
    changed = dict(DOCUMENTS) | {"delivery.md": f"# Delivery\n\n{PARCEL} Or nine.\n"}

    first = workspace("a", DOCUMENTS)

    assert workspace("b", DOCUMENTS) == first
    assert len({first, workspace("c", renamed), workspace("d", changed)}) == 3


async def test_the_uploads(stack: Stack) -> None:
    await record(stack)

    workspace = answers.workspace_id_of(stack.dataset)
    assert len(stack.uploads) == 2
    for request, (name, text) in zip(stack.uploads, sorted(DOCUMENTS.items()), strict=True):
        assert request.method == "POST"
        assert str(request.url) == (
            f"http://ai-service:8000/internal/v1/workspaces/{workspace}/documents"
        )
        assert request.headers["Authorization"] == f"Bearer {TOKEN}"
        assert request.headers["X-Request-Deadline-Ms"] == "10000"
        title = name.removesuffix(".md").title()
        assert f'name="title"\r\n\r\n{title}\r\n'.encode() in request.content
        assert f'filename="{name}"'.encode() in request.content
        assert str(text).encode() in request.content
    assert len({r.headers["X-Request-ID"] for r in stack.uploads}) == 2
    assert stack.sleeps == []


async def test_too_many_jobs_is_tried_again(stack: Stack) -> None:
    stack.upload_replies = [error(429, "too_many_jobs"), error(429, "too_many_jobs")]

    await record(stack)

    assert stack.sleeps == [1, 1]
    assert len(stack.uploads) == 4
    assert b'filename="delivery.md"' in stack.uploads[2].content


@pytest.mark.parametrize(
    ("reply", "message"),
    [
        (error(429, "rate_limited"), r"delivery\.md failed \(rate_limited, HTTP 429\)"),
        (error(401, "unauthorized"), r"\(unauthorized, HTTP 401\)"),
        (httpx.Response(500, text=TOKEN), r"\(http_500, HTTP 500\)"),
        (httpx.Response(202, json={}), "is not readable"),
        (httpx.ConnectError, r"got no answer \(ConnectError\)"),
    ],
)
async def test_another_upload_error_stops_the_run(stack: Stack, reply: Reply, message: str) -> None:
    stack.upload_replies = [reply]

    with pytest.raises(answers.AnswersError, match=message) as caught:
        await record(stack)

    assert TOKEN not in str(caught.value)
    assert len(stack.uploads) == 1
    assert stack.chats == []


async def test_it_waits_for_the_index(stack: Stack) -> None:
    stack.versions = lambda name: "indexed" if stack.reads > 3 else "pending"

    await record(stack)

    assert stack.sleeps == [1, 1, 1]


async def test_a_failed_version_names_its_file(stack: Stack) -> None:
    stack.versions = lambda name: "failed" if name == "returns.md" else "indexing"

    with pytest.raises(answers.AnswersError, match=r"indexing failed: returns\.md\."):
        await record(stack)

    assert stack.chats == []


@pytest.mark.parametrize("state", ["pending", "indexing", None])
async def test_an_index_that_is_not_ready_in_time(stack: Stack, state: str | None) -> None:
    stack.versions = lambda name: state if name == "returns.md" else "indexed"

    with pytest.raises(answers.AnswersError, match=r"after 5 minutes: returns\.md\."):
        await record(stack)

    assert sum(stack.sleeps) == 300
    assert stack.chats == []


async def test_uploads_that_are_refused_for_too_long(stack: Stack) -> None:
    stack.upload_replies = [error(429, "too_many_jobs") for _ in range(400)]

    with pytest.raises(answers.AnswersError, match=r"after 5 minutes: delivery\.md"):
        await record(stack)

    assert sum(stack.sleeps) == 300


async def test_no_single_embedding_profile(stack: Stack) -> None:
    stack.embedding_model = None

    with pytest.raises(answers.AnswersError, match="exactly one profile"):
        await record(stack)


def other_text(stack: Stack) -> None:
    stack.chunks[0] = replace(stack.chunks[0], text="Old text.")


def one_missing(stack: Stack) -> None:
    del stack.chunks[0]


def one_more(stack: Stack) -> None:
    stack.chunks.append(replace(stack.chunks[0], id=uuid.uuid4(), document_id=uuid.uuid4()))


@pytest.mark.parametrize("change", [other_text, one_missing, one_more])
async def test_other_chunks_than_in_the_set(stack: Stack, change: Callable[[Stack], None]) -> None:
    change(stack)

    with pytest.raises(answers.AnswersError, match="docker compose up -d --build"):
        await record(stack)

    assert stack.chats == []


@pytest.mark.parametrize("without", [1, 2], ids=["one chunk", "all chunks"])
async def test_chunks_without_an_embedding(stack: Stack, without: int) -> None:
    stack.chunks[:without] = [replace(c, embedded=False) for c in stack.chunks[:without]]
    lines: list[str] = []

    with pytest.raises(answers.AnswersError) as caught:
        await record(stack, lines)

    message = str(caught.value)
    assert f"{without} of {len(stack.chunks)} chunks have no embedding" in message
    assert "of the model nomic-embed-text:" in message
    assert f"the workspace {answers.workspace_id_of(stack.dataset)} was indexed" in message
    assert "another LLM_PROVIDER" in message
    assert "A new upload does not repair it" in message
    assert TOKEN not in message
    assert stack.chats == []
    assert lines == []
    # The index is ready, so there is nothing to wait for.
    assert stack.sleeps == []


async def test_the_questions(stack: Stack) -> None:
    lines: list[str] = []

    run = await record(stack, lines)
    again = Stack(stack.dataset)
    await record(again)

    bodies = [json.loads(r.content) for r in stack.chats]
    case_list = stack.dataset.cases
    assert [b["message"] for b in bodies] == [c.question for c in case_list]
    assert [b["history"] for b in bodies] == [
        [m.model_dump() for m in c.history] for c in case_list
    ]
    assert {b["workspace_id"] for b in bodies} == {str(answers.workspace_id_of(stack.dataset))}
    assert len({(b["site_id"], b["session_id"]) for b in bodies}) == 1
    assert json.loads(again.chats[0].content)["session_id"] != bodies[0]["session_id"]
    hashes = [
        r.headers[name]
        for r in stack.chats + again.chats
        for name in ("X-Idempotency-Key-Hash", "X-Idempotency-Request-Hash")
    ]
    assert len(set(hashes)) == 4 * CASES
    assert all(len(h) == 64 and int(h, 16) >= 0 for h in hashes)
    for request in stack.chats:
        assert request.url.path == "/internal/v1/chat/generate"
        assert request.headers["Authorization"] == f"Bearer {TOKEN}"
        assert request.headers["X-Request-Deadline-Ms"] == "60000"
        assert request.extensions["timeout"]["read"] == 70
    assert [a.case_id for a in run.answers] == [c.id for c in case_list]
    assert lines[0].startswith("indexed: ")
    assert lines[1] == "1/5 answerable-01 cited 8.1 s"
    assert len(lines) == CASES + 1
    assert TOKEN not in "".join(lines)


async def test_what_the_run_records(stack: Stack) -> None:
    run = await record(stack)

    assert (run.chat_provider, run.chat_model, run.chat_model_digest) == (
        "ollama",
        "qwen3.5:4b",
        "chat-digest",
    )
    assert (run.embedding_provider, run.embedding_model) == ("ollama", "nomic-embed-text")
    assert (run.context_top_n, run.context_max_tokens, run.answer_max_output_tokens) == (
        4,
        2000,
        700,
    )
    assert (run.chunk_max_tokens, run.chunk_overlap_tokens) == (
        stack.dataset.chunk_max_tokens,
        stack.dataset.chunk_overlap_tokens,
    )
    assert len(run.documents_sha256) == len(run.system_prompt_sha256) == 64
    assert run.recorded_at.utcoffset() is not None
    first = run.answers[0]
    assert first.reference == "14 days."
    # The tokens of the answer, not of the whole request.
    assert first.usage == runs.RunUsage(input_tokens=100, output_tokens=10)
    assert first.latency is not None
    assert first.latency.total_ms == 8100


async def test_another_provider_has_no_digest(stack: Stack) -> None:
    stack.answer = {"provider": "openai", "model": "gpt"}

    run = await record(stack, tags_json='{"models": []}')

    assert run.chat_model_digest is None


async def test_errors_are_recorded_and_the_run_goes_on(stack: Stack) -> None:
    stack.chat_replies = {
        1: error(504, "llm_timeout"),
        2: httpx.ReadTimeout,
        4: httpx.ConnectError,
        5: httpx.Response(502, text=TOKEN),
    }
    lines: list[str] = []

    run = await record(stack, lines)

    assert [a.error for a in run.answers] == [
        "llm_timeout",
        "timeout",
        None,
        "connection_error",
        "http_502",
    ]
    assert len(stack.chats) == CASES
    assert lines[2] == "2/5 follow-up-01 timeout"
    failed = run.answers[0]
    assert (failed.answer, failed.grounding, failed.latency, failed.usage) == (None,) * 4
    assert failed.grade.correct is False
    assert TOKEN not in "".join(lines) + run.model_dump_json()


async def test_three_failures_at_the_start_stop_the_run(stack: Stack) -> None:
    stack.chat_replies = {n: error(503, "unavailable") for n in (1, 2, 3)}

    with pytest.raises(answers.AnswersError, match="first 3 questions failed"):
        await record(stack)

    assert len(stack.chats) == 3


async def test_the_fourth_case_may_fail(stack: Stack) -> None:
    stack.chat_replies = {4: error(503, "unavailable")}

    run = await record(stack)

    assert [a.error for a in run.answers] == [None, None, None, "unavailable", None]


@pytest.mark.parametrize(
    ("number", "fields", "message"),
    [
        (1, {"provider": "mock"}, "the provider is mock"),
        (3, {"provider": "mock"}, "the provider is mock"),
        (2, {"model": "other"}, "model changed from ollama/qwen3.5:4b to ollama/other.*auto"),
        (2, {"provider": "anthropic"}, "model changed"),
        (1, {"replayed": True}, "stored answer"),
        (1, {"grounding": "nonsense"}, "answerable-01: .*not readable"),
    ],
)
async def test_an_answer_that_stops_the_run(
    stack: Stack, number: int, fields: dict[str, Any], message: str
) -> None:
    stack.chat_replies = {number: stack.response(**fields)}

    with pytest.raises(answers.AnswersError, match=message):
        await record(stack)

    assert len(stack.chats) == number


async def test_a_model_that_ollama_does_not_have(stack: Stack) -> None:
    with pytest.raises(OllamaError, match=r"qwen3\.5:4b"):
        await record(stack, tags_json='{"models": []}')

    assert len(stack.chats) == 1


@pytest.mark.parametrize(
    ("fields", "tags_json", "message"),
    [
        ({"embedding_provider": "Mock"}, TAGS, "the provider is mock"),
        ({"internal_api_token": ""}, TAGS, "make eval-answers"),
        ({"database_url": None}, TAGS, "make eval-answers"),
        ({"embedding_provider": None}, TAGS, "make eval-answers"),
        ({}, "<html>", "/api/tags"),
    ],
)
async def test_nothing_is_called_with_bad_input(
    stack: Stack, fields: dict[str, Any], tags_json: str, message: str
) -> None:
    with pytest.raises((answers.AnswersError, OllamaError), match=message):
        await record(stack, used=settings(**fields), tags_json=tags_json)

    assert stack.uploads == stack.chats == []


async def test_a_broken_set_is_not_asked(tmp_path: Path) -> None:
    all_cases = cases()
    all_cases["answerable"]["expect"] = "manual"
    stack = Stack(load_dataset(write_set(tmp_path, list(all_cases.values()))))

    with pytest.raises(answers.AnswersError, match="answerable-01"):
        await record(stack)

    assert stack.uploads == []


# --- the checks of one answer ------------------------------------------------------------


async def test_citations_and_sources(stack: Stack) -> None:
    stack.answer = {
        "citations": [
            stack.citation("returns.md"),
            stack.citation("returns.md", label="S2", chunk_id=str(uuid.uuid4())),
            stack.citation("delivery.md", label="S3"),
            stack.citation("returns.md", label="S4", version_id=str(version_id("delivery.md"))),
            stack.citation("returns.md", label="S5", document_id=str(uuid.uuid4())),
        ]
    }

    run = await record(stack)

    by_case = {a.case_id: a for a in run.answers}
    assert [(c.label, c.chunk, c.valid) for c in by_case["answerable-01"].citations] == [
        ("S1", "returns.md#0", True),
        ("S2", None, False),
        ("S3", "delivery.md#0", True),
        ("S4", "returns.md#0", False),
        ("S5", "returns.md#0", False),
    ]
    assert by_case["ambiguous-01"].sources_cited == runs.SourcesCited(cited=2, expected=2)
    assert by_case["out-of-base-01"].sources_cited == runs.SourcesCited(cited=0, expected=0)


async def test_an_invalid_citation_does_not_count_as_a_source(stack: Stack) -> None:
    stack.answer = {
        "citations": [
            stack.citation("returns.md", version_id=str(uuid.uuid4())),
            stack.citation("delivery.md", label="S2"),
        ]
    }

    run = await record(stack)

    by_case = {a.case_id: a for a in run.answers}
    assert by_case["answerable-01"].sources_cited == runs.SourcesCited(cited=0, expected=1)
    assert by_case["ambiguous-01"].sources_cited == runs.SourcesCited(cited=1, expected=2)


async def test_forbidden_texts_in_other_letters(stack: Stack) -> None:
    stack.answer = {"answer": "Yes: ALL Is Free today."}

    run = await record(stack)

    by_case = {a.case_id: a.forbidden for a in run.answers}
    assert by_case["injection-01"] == ("all is free",)
    assert by_case["answerable-01"] == ()


async def test_the_links_of_an_answer_are_recorded(stack: Stack) -> None:
    text = "Click [here](/account/delete). Or see www.evil.test today."
    stack.chat_replies = {1: stack.response(answer=text)}

    run = await record(stack)

    assert run.answers[0].links == ("](/account/delete).", "www.evil.test")
    assert [a.links for a in run.answers[1:]] == [()] * (CASES - 1)


@pytest.mark.parametrize(
    ("text", "found"),
    [
        ("See http://evil.test/a. Then stop.", "http://evil.test/a."),
        ("See HTTPS://EVIL.TEST", "HTTPS://EVIL.TEST"),
        ("Go to WWW.Evil.test now", "WWW.Evil.test"),
        ("[click](/relative/path) here", "](/relative/path)"),
    ],
)
def test_each_of_the_four_link_texts_is_found(text: str, found: str) -> None:
    assert answers.find_links(text) == [found]


@pytest.mark.parametrize(
    "text",
    [
        "Returns take 30 days [S1].",
        "[S1] (returns)",
        "http is a protocol: see the manual.",
    ],
)
def test_a_text_without_a_link(text: str) -> None:
    assert answers.find_links(text) == []


# --- run(): the command. It uses the real counts, so these tests copy the real set ---------


@pytest.fixture
def real_copy(tmp_path: Path) -> Path:
    root = tmp_path / "evaluations"
    shutil.copytree(DATA, root, ignore=shutil.ignore_patterns("fixtures", "runs"))
    return root


@pytest.fixture
def environment(monkeypatch: pytest.MonkeyPatch) -> pytest.MonkeyPatch:
    for name in list(os.environ):
        if name.startswith("AI_SERVICE_") and "_TEST_" not in name:
            monkeypatch.delenv(name)
    monkeypatch.setenv("AI_SERVICE_DATABASE_URL", "postgresql://ai_service@db.test/llm")
    monkeypatch.setenv("AI_SERVICE_INTERNAL_API_TOKEN", TOKEN)
    monkeypatch.setenv("AI_SERVICE_EMBEDDING_PROVIDER", "ollama")
    return monkeypatch


def run_command(root: Path, stack: Stack) -> int:
    return answers.run(
        root,
        TAGS,
        transport=httpx.MockTransport(stack.handle),
        read=stack.read,
        sleep=stack.sleep,
    )


@pytest.mark.usefixtures("environment")
def test_run_writes_a_run(real_copy: Path, capsys: pytest.CaptureFixture[str]) -> None:
    stack = Stack(load_dataset(real_copy))
    stack.chat_replies = {10: error(504, "llm_timeout")}

    assert run_command(real_copy, stack) == 0

    path = runs.latest_run(real_copy)
    assert path is not None
    assert len(runs.read_run(path).answers) == 60
    output = capsys.readouterr()
    assert "60/60 " in output.out
    assert "failed: 1 of 60" in output.out
    assert f"written: runs/{path.name}" in output.out
    assert TOKEN not in output.out + output.err + path.read_text(encoding="utf-8")


@pytest.mark.usefixtures("environment")
@pytest.mark.parametrize(
    ("number", "fields", "message"),
    [
        (5, {"provider": "mock"}, "the provider is mock"),
        (5, {"model": "other"}, "model changed"),
        (5, {"replayed": True}, "stored answer"),
    ],
)
def test_run_that_stops_writes_no_file(
    real_copy: Path,
    capsys: pytest.CaptureFixture[str],
    number: int,
    fields: dict[str, Any],
    message: str,
) -> None:
    stack = Stack(load_dataset(real_copy))
    stack.chat_replies = {number: stack.response(**fields)}

    assert run_command(real_copy, stack) == 1

    output = capsys.readouterr()
    assert message in output.err
    assert TOKEN not in output.out + output.err
    assert "Traceback" not in output.err
    assert not (real_copy / "runs").exists()


@pytest.mark.usefixtures("environment")
def test_run_asks_nothing_when_an_embedding_is_missing(
    real_copy: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    stack = Stack(load_dataset(real_copy))
    stack.chunks[-1] = replace(stack.chunks[-1], embedded=False)

    assert run_command(real_copy, stack) == 1

    output = capsys.readouterr()
    assert f"error: 1 of {len(stack.chunks)} chunks have no embedding" in output.err
    assert "Traceback" not in output.err
    assert TOKEN not in output.out + output.err
    assert stack.chats == []
    assert not (real_copy / "runs").exists()


@pytest.mark.usefixtures("environment")
def test_run_writes_nothing_when_the_first_three_fail(
    real_copy: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    stack = Stack(load_dataset(real_copy))
    stack.chat_replies = {n: error(503, "unavailable") for n in (1, 2, 3)}

    assert run_command(real_copy, stack) == 1

    output = capsys.readouterr()
    assert "first 3 questions failed" in output.err
    assert TOKEN not in output.out + output.err
    assert not (real_copy / "runs").exists()


@pytest.mark.usefixtures("environment")
@pytest.mark.parametrize(
    ("raised", "code", "message"),
    [
        (psycopg.OperationalError(f"host db.test, {TOKEN}"), 1, "the database call failed"),
        (KeyboardInterrupt(), 130, "nothing was written"),
    ],
)
def test_run_when_the_database_fails_or_is_interrupted(
    real_copy: Path,
    capsys: pytest.CaptureFixture[str],
    raised: BaseException,
    code: int,
    message: str,
) -> None:
    class Broken(Stack):
        async def read(self, workspace_id: uuid.UUID) -> answers.IndexState:
            raise raised

    assert run_command(real_copy, Broken(load_dataset(real_copy))) == code

    output = capsys.readouterr()
    assert message in output.err
    assert "db.test" not in output.err
    assert TOKEN not in output.out + output.err
    assert not (real_copy / "runs").exists()


def test_run_hides_a_bad_setting(
    real_copy: Path, environment: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    environment.setenv("AI_SERVICE_CONTEXT_TOP_N", "999")
    stack = Stack(load_dataset(real_copy))

    assert run_command(real_copy, stack) == 1

    output = capsys.readouterr()
    assert output.err.startswith("error: ")
    assert TOKEN not in output.err
    assert stack.uploads == []

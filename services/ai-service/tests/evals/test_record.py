"""tools.evals.record: the calls to the gateway, and nothing written when one goes wrong."""

import json
import shutil
import uuid
from collections.abc import Callable
from pathlib import Path
from typing import Any

import httpx
import pytest

from ai_service.gateway import (
    EmbeddingResult,
    EmbedRequest,
    GatewayUnavailableError,
    Operation,
    Usage,
)
from evals.sets import COUNTS, DOCUMENTS, MIN_CHUNKS, cases, write_set
from tools.evals import record
from tools.evals.dataset import CHUNK_MAX_TOKENS, Dataset, load_dataset
from tools.evals.fixtures import Manifest, load_fixtures

DATA = Path(__file__).resolve().parents[4] / "data" / "evaluations"
TOKEN = "gateway-token-marker"  # noqa: S105

Change = Callable[[int, dict[str, Any]], None]


def tags(*names: str) -> str:
    models = [{"name": name, "digest": f"digest-of-{name}", "size": 1} for name in names]
    return json.dumps({"models": models})


TAGS = tags("other:latest", "nomic-embed-text:latest")


class Embedder:
    """Answers each text with a vector that says which text it is."""

    def __init__(self, dataset: Dataset, change: Change | None = None) -> None:
        self._numbers = {t.text: i for i, t in enumerate(dataset.embedded_texts())}
        self._change = change
        self.requests: list[EmbedRequest] = []

    async def embed(self, request: EmbedRequest) -> EmbeddingResult:
        self.requests.append(request)
        fields: dict[str, Any] = {
            "vectors": [[float(self._numbers[text]), 1.0] for text in request.texts],
            "provider": "ollama",
            "model": "nomic-embed-text",
            "dimensions": 2,
            "usage": Usage(input_tokens=1),
            "usage_source": "provider",
        }
        if self._change is not None:
            self._change(len(self.requests), fields)
        return EmbeddingResult(**fields)


async def run_record(
    root: Path,
    embedder: Embedder,
    *,
    provider: str | None = "ollama",
    tags_json: str = TAGS,
) -> Manifest:
    return await record.record(
        root,
        load_dataset(root),
        embedder,
        provider=provider,
        tags_json=tags_json,
        wanted_counts=COUNTS,
        min_chunks=MIN_CHUNKS,
    )


def files(root: Path) -> dict[str, bytes]:
    directory = root / "fixtures"
    if not directory.exists():
        return {}
    return {path.name: path.read_bytes() for path in directory.iterdir()}


def write_65_chunks(root: Path) -> Dataset:
    """Each paragraph fills a chunk, so there is no room for an overlap."""
    size = CHUNK_MAX_TOKENS * 4
    paragraphs = [(f"p{number:03} " * size)[: size - 1] + "." for number in range(62)]
    documents = DOCUMENTS | {"big.md": "# Big\n\n" + "\n\n".join(paragraphs) + "\n"}
    write_set(root, documents=documents)
    # Fill up to 65 with documents of one chunk each.
    missing = 65 - len(load_dataset(root).chunks)
    assert missing >= 0
    write_set(root, documents={f"more{i:02}.md": f"# More\n\nText {i}.\n" for i in range(missing)})
    dataset = load_dataset(root)
    assert len(dataset.chunks) == 65
    return dataset


async def test_operations_batches_and_order(tmp_path: Path) -> None:
    dataset = write_65_chunks(tmp_path)
    embedder = Embedder(dataset)

    manifest = await run_record(tmp_path, embedder)

    assert [(r.operation, len(r.texts)) for r in embedder.requests] == [
        (Operation.EMBED_DOCUMENT, 64),
        (Operation.EMBED_DOCUMENT, 1),
        (Operation.EMBED_QUERY, 5),
    ]
    contexts = [r.context for r in embedder.requests]
    assert len({c.workspace_id for c in contexts}) == 1
    assert isinstance(contexts[0].workspace_id, uuid.UUID)
    assert len({c.request_id for c in contexts}) == 3
    assert all(50_000 < c.remaining_ms() <= 60_000 for c in contexts)
    assert (manifest.provider, manifest.model, manifest.dimensions) == (
        "ollama",
        "nomic-embed-text",
        2,
    )
    # `nomic-embed-text` of the gateway is `nomic-embed-text:latest` in Ollama.
    assert manifest.model_digest == "digest-of-nomic-embed-text:latest"
    fixtures = load_fixtures(tmp_path, dataset)
    vectors = fixtures.chunk_vectors + fixtures.question_vectors
    assert [v[0] for v in vectors] == list(range(70))


async def test_the_exact_name_wins_over_latest(tmp_path: Path) -> None:
    write_set(tmp_path)
    embedder = Embedder(load_dataset(tmp_path))

    manifest = await run_record(
        tmp_path, embedder, tags_json=tags("nomic-embed-text:latest", "nomic-embed-text")
    )

    assert manifest.model_digest == "digest-of-nomic-embed-text"


def on_call(number: int, **fields: object) -> Change:
    def change(call: int, answer: dict[str, Any]) -> None:
        if call == number:
            answer.update(fields)

    return change


def drop_a_vector(call: int, answer: dict[str, Any]) -> None:
    answer["vectors"] = answer["vectors"][:-1]


def other_dimensions(call: int, answer: dict[str, Any]) -> None:
    if call == 2:
        answer["dimensions"] = 3
        answer["vectors"] = [[*v, 0.0] for v in answer["vectors"]]


def gateway_fails_later(call: int, answer: dict[str, Any]) -> None:
    if call == 2:
        raise GatewayUnavailableError("provider_unavailable", "down", retryable=True)


@pytest.mark.parametrize(
    ("change", "arguments", "error", "message", "calls"),
    [
        (None, {"provider": "mock"}, record.RecordError, "mock", 0),
        (None, {"provider": None}, record.RecordError, "not set", 0),
        (None, {"tags_json": "<html>"}, record.RecordError, "/api/tags", 0),
        (None, {"tags_json": "{}"}, record.RecordError, "/api/tags", 0),
        (None, {"tags_json": tags("other:latest")}, record.RecordError, "does not have", 1),
        (on_call(1, provider="mock"), {}, record.RecordError, "mock", 1),
        (on_call(2, model="other"), {}, record.RecordError, "model changed", 2),
        (on_call(2, provider="openai"), {}, record.RecordError, "model changed", 2),
        (other_dimensions, {}, record.RecordError, "model changed", 2),
        (drop_a_vector, {}, record.RecordError, "1 vectors for 2 texts", 1),
        (gateway_fails_later, {}, GatewayUnavailableError, "provider_unavailable", 2),
    ],
)
async def test_a_failed_run_keeps_the_old_fixtures(
    tmp_path: Path,
    change: Change | None,
    arguments: dict[str, Any],
    error: type[Exception],
    message: str,
    calls: int,
) -> None:
    write_set(tmp_path)
    dataset = load_dataset(tmp_path)
    await run_record(tmp_path, Embedder(dataset))
    before = files(tmp_path)
    embedder = Embedder(dataset, change)

    with pytest.raises(error, match=message):
        await run_record(tmp_path, embedder, **arguments)

    assert len(embedder.requests) == calls
    assert files(tmp_path) == before


async def test_a_broken_set_is_not_recorded(tmp_path: Path) -> None:
    all_cases = cases()
    all_cases["answerable"]["expect"] = "manual"
    write_set(tmp_path, list(all_cases.values()))
    embedder = Embedder(load_dataset(tmp_path))

    with pytest.raises(record.RecordError, match="answerable-01"):
        await run_record(tmp_path, embedder)

    assert embedder.requests == []
    assert files(tmp_path) == {}


# --- run(): the command. It uses the real counts, so these tests copy the real set ---------


@pytest.fixture
def real_copy(tmp_path: Path) -> Path:
    root = tmp_path / "evaluations"
    shutil.copytree(DATA, root, ignore=shutil.ignore_patterns("fixtures"))
    return root


@pytest.fixture
def environment(monkeypatch: pytest.MonkeyPatch) -> pytest.MonkeyPatch:
    for name in ("DOCUMENTS_DIR", "GATEWAY_HOST", "GATEWAY_PORT", "REDIS_HOST"):
        monkeypatch.delenv(f"AI_SERVICE_{name}", raising=False)
    monkeypatch.setenv("AI_SERVICE_DATABASE_URL", "postgresql://ai_service@db.test/llm")
    monkeypatch.setenv("AI_SERVICE_INTERNAL_API_TOKEN", "internal-marker")
    monkeypatch.setenv("AI_SERVICE_GATEWAY_SERVICE_TOKEN", TOKEN)
    monkeypatch.setenv("AI_SERVICE_EMBEDDING_PROVIDER", "ollama")
    return monkeypatch


def gateway(requests: list[httpx.Request], provider: str = "ollama") -> httpx.MockTransport:
    def handle(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        texts = json.loads(request.content)["texts"]
        answer = {
            "vectors": [[1.0, 0.0]] * len(texts),
            "provider": provider,
            "model": "nomic-embed-text",
            "dimensions": 2,
            "usage": {"input_tokens": 1},
            "usage_source": "provider",
            "request_id": "r",
        }
        return httpx.Response(200, json=answer)

    return httpx.MockTransport(handle)


@pytest.mark.usefixtures("environment")
def test_run_records_through_the_gateway(
    real_copy: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    requests: list[httpx.Request] = []

    code = record.run(real_copy, TAGS, transport=gateway(requests))

    output = capsys.readouterr()
    assert code == 0, output.err
    dataset = load_dataset(real_copy)
    load_fixtures(real_copy, dataset)
    assert str(requests[0].url) == "http://gateway:8081/internal/v1/embeddings"
    assert requests[0].headers["Authorization"] == f"Bearer {TOKEN}"
    assert "model: ollama/nomic-embed-text, 2 dimensions" in output.out
    assert "digest: digest-of-nomic-embed-text:latest" in output.out
    assert f"recorded: {len(dataset.chunks)} chunks, 60 questions" in output.out
    assert TOKEN not in output.out + output.err


def refused(request: httpx.Request) -> httpx.Response:
    raise httpx.ConnectError(f"cannot connect with {TOKEN}")


def unauthorized(request: httpx.Request) -> httpx.Response:
    error = {"code": "unauthorized", "message": TOKEN, "retryable": False}
    return httpx.Response(401, json={"error": error})


@pytest.mark.usefixtures("environment")
@pytest.mark.parametrize(
    ("transport", "message"),
    [
        (httpx.MockTransport(unauthorized), "(unauthorized, HTTP 401)"),
        (httpx.MockTransport(refused), "(gateway_unavailable)"),
        (gateway([], provider="mock"), "the provider is mock"),
    ],
    ids=["401", "no-connection", "mock-result"],
)
def test_run_fails_without_token_or_traceback(
    real_copy: Path,
    capsys: pytest.CaptureFixture[str],
    caplog: pytest.LogCaptureFixture,
    transport: httpx.MockTransport,
    message: str,
) -> None:
    code = record.run(real_copy, TAGS, transport=transport)

    output = capsys.readouterr()
    assert code == 1
    assert message in output.err
    assert "Traceback" not in output.err
    assert TOKEN not in output.out + output.err + caplog.text
    assert files(real_copy) == {}


@pytest.mark.parametrize(
    ("name", "value", "message"),
    [
        ("AI_SERVICE_EMBEDDING_PROVIDER", "Mock", "the provider is mock"),
        ("AI_SERVICE_GATEWAY_SERVICE_TOKEN", "", "make eval-record"),
        ("AI_SERVICE_GATEWAY_SERVICE_TOKEN", f"{TOKEN}\n", "error:"),
    ],
    ids=["mock-setting", "no-token", "bad-token"],
)
def test_run_refuses_bad_settings_before_any_call(
    real_copy: Path,
    environment: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
    name: str,
    value: str,
    message: str,
) -> None:
    environment.setenv(name, value)
    requests: list[httpx.Request] = []

    code = record.run(real_copy, TAGS, transport=gateway(requests))

    output = capsys.readouterr()
    assert code == 1
    assert message in output.err
    assert TOKEN not in output.out + output.err
    assert requests == []
    assert files(real_copy) == {}

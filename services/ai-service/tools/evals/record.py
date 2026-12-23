"""Records the embeddings of the evaluation set with a real model, through the gateway.

It runs in a container of the ai-service image (``scripts/eval-record.sh``), which has the
gateway's address and token in its environment. Nothing here prints the token or a text of the
set: of a gateway error it prints only the code and the status.
"""

import asyncio
import sys
import uuid
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from datetime import UTC, datetime
from itertools import batched
from pathlib import Path
from typing import Final

import httpx
from opentelemetry.sdk.trace import TracerProvider
from pydantic import BaseModel, ValidationError

from ai_service.api.settings import Settings
from ai_service.gateway.chat import HttpGatewayClient
from ai_service.gateway.client import EmbeddingClient
from ai_service.gateway.errors import GatewayError
from ai_service.gateway.http import new_http_client
from ai_service.gateway.models import (
    CallContext,
    EmbeddingResult,
    EmbedOperation,
    EmbedRequest,
    Operation,
)
from tools.evals.dataset import (
    MIN_CHUNKS,
    WANTED_COUNTS,
    CaseType,
    Dataset,
    find_problems,
    load_dataset,
)
from tools.evals.fixtures import Manifest, write_fixtures

# The default of the gateway's GATEWAY_EMBEDDING_MAX_BATCH_SIZE.
MAX_BATCH_SIZE: Final = 64
TIMEOUT_S: Final = 60.0
MOCK_PROVIDER: Final = "mock"

_MOCK_MESSAGE: Final = (
    "the provider is mock, and its vectors mean nothing: set LLM_PROVIDER=ollama and start the"
    " stack again"
)


class RecordError(Exception):
    """Nothing was recorded. The message says why."""


class _OllamaModel(BaseModel):
    name: str
    digest: str


class _OllamaTags(BaseModel):
    """The answer of Ollama's ``GET /api/tags``, without the fields that are not needed."""

    models: list[_OllamaModel]


@dataclass(frozen=True, slots=True)
class _EmbeddingModel:
    provider: str
    name: str
    dimensions: int

    def __str__(self) -> str:
        return f"{self.provider}/{self.name} ({self.dimensions} dimensions)"


async def record(
    root: Path,
    dataset: Dataset,
    embedder: EmbeddingClient,
    *,
    provider: str | None,
    tags_json: str,
    wanted_counts: Mapping[CaseType, int] = WANTED_COUNTS,
    min_chunks: int = MIN_CHUNKS,
) -> Manifest:
    """Embed all texts of ``dataset`` and write the fixtures under ``root``.

    ``provider`` is the configured one, ``tags_json`` the answer of Ollama's ``/api/tags``.
    Raises ``RecordError`` or ``GatewayError``; the old fixtures are then as they were.
    """
    problems = find_problems(dataset, wanted_counts=wanted_counts, min_chunks=min_chunks)
    if problems:
        raise RecordError("\n".join(["the evaluation set has problems:", *problems]))
    if provider is None:
        raise RecordError("AI_SERVICE_EMBEDDING_PROVIDER is not set")
    if provider == MOCK_PROVIDER:
        raise RecordError(_MOCK_MESSAGE)
    try:
        tags = _OllamaTags.model_validate_json(tags_json)
    except ValidationError:
        raise RecordError("stdin is not the answer of Ollama's GET /api/tags") from None

    # Never both operations in one call.
    batches: list[tuple[EmbedOperation, tuple[str, ...]]] = [
        *(
            (Operation.EMBED_DOCUMENT, batch)
            for batch in batched((c.text for c in dataset.chunks), MAX_BATCH_SIZE, strict=False)
        ),
        *(
            (Operation.EMBED_QUERY, batch)
            for batch in batched(
                (case.search_text for case in dataset.cases), MAX_BATCH_SIZE, strict=False
            )
        ),
    ]
    # Of no real workspace: the gateway writes usage rows for it.
    workspace_id = uuid.uuid4()
    model: _EmbeddingModel | None = None
    digest = ""
    vectors: list[list[float]] = []
    for operation, texts in batches:
        result = await _embed(embedder, workspace_id, operation, texts)
        result_model = _EmbeddingModel(result.provider, result.model, result.dimensions)
        if model is None:
            # At the first answer, so a model without a digest does not cost the other calls.
            digest = _digest(tags, result_model.name)
            model = result_model
        elif result_model != model:
            raise RecordError(f"the model changed from {model} to {result_model}")
        vectors += result.vectors
    if model is None:
        raise RecordError("there is nothing to embed")
    return write_fixtures(
        root,
        dataset,
        vectors,
        provider=model.provider,
        model=model.name,
        model_digest=digest,
        recorded_at=datetime.now(UTC).replace(microsecond=0),
    )


async def _embed(
    embedder: EmbeddingClient,
    workspace_id: uuid.UUID,
    operation: EmbedOperation,
    texts: Sequence[str],
) -> EmbeddingResult:
    result = await embedder.embed(
        EmbedRequest(
            context=CallContext.with_timeout(workspace_id, str(uuid.uuid4()), TIMEOUT_S),
            operation=operation,
            texts=list(texts),
        )
    )
    # The gateway can have another provider than the settings say.
    if result.provider == MOCK_PROVIDER:
        raise RecordError(_MOCK_MESSAGE)
    if len(result.vectors) != len(texts):
        raise RecordError(f"the gateway sent {len(result.vectors)} vectors for {len(texts)} texts")
    return result


def _digest(tags: _OllamaTags, model: str) -> str:
    digests = {entry.name: entry.digest for entry in tags.models}
    for name in (model, f"{model}:latest"):
        if name in digests:
            return digests[name]
    raise RecordError(f"Ollama does not have the model {model}, so its digest is unknown")


async def _record_through_gateway(
    root: Path,
    dataset: Dataset,
    settings: Settings,
    tags_json: str,
    transport: httpx.AsyncBaseTransport | None,
) -> Manifest:
    token = settings.gateway_service_token
    if token is None:
        raise RecordError(
            "AI_SERVICE_GATEWAY_SERVICE_TOKEN is not set: run this with `make eval-record`"
        )
    # A provider without an exporter: the recording is not traced.
    async with new_http_client(TIMEOUT_S, TracerProvider(), transport) as client:
        return await record(
            root,
            dataset,
            HttpGatewayClient(client, base_url=settings.gateway_url, token=token),
            provider=settings.embedding_provider,
            tags_json=tags_json,
        )


def run(root: Path, tags_json: str, *, transport: httpx.AsyncBaseTransport | None = None) -> int:
    """The ``record`` command: returns its exit code. ``transport`` is for tests."""
    dataset = load_dataset(root)
    try:
        manifest = asyncio.run(
            _record_through_gateway(root, dataset, Settings(), tags_json, transport)
        )
    except GatewayError as exc:
        status = "" if exc.status is None else f", HTTP {exc.status}"
        print(f"error: the gateway call failed ({exc.code}{status})", file=sys.stderr)
        return 1
    except (RecordError, ValidationError, OSError) as exc:
        # ValidationError: of Settings, which hides the values.
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(f"model: {manifest.provider}/{manifest.model}, {manifest.dimensions} dimensions")
    print(f"digest: {manifest.model_digest}")
    print(f"recorded: {len(dataset.chunks)} chunks, {len(dataset.cases)} questions")
    return 0

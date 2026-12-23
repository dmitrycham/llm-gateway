"""The recorded embeddings of the evaluation set: ``fixtures/manifest.json`` and a binary file.

The vectors are little-endian float32, one after another. pgvector stores float32 too, so
nothing is lost against production. The manifest has the SHA-256 of the text of each vector, so
a set that has changed since the recording is found.
"""

import hashlib
import json
import os
import struct
from collections.abc import Sequence
from dataclasses import dataclass, field
from datetime import datetime
from pathlib import Path
from typing import Final, Literal

from pydantic import AwareDatetime, BaseModel, ConfigDict, Field, ValidationError

from tools.evals.dataset import Dataset, TextKind

FIXTURES_DIR: Final = "fixtures"
MANIFEST_FILE: Final = "manifest.json"
EMBEDDINGS_FILE: Final = "embeddings.f32"
FLOAT_SIZE: Final = 4

type Vector = tuple[float, ...]


class FixturesError(Exception):
    """The fixtures cannot be used. The message says what to do."""


class MissingFixturesError(FixturesError):
    def __init__(self, name: str) -> None:
        super().__init__(
            f"{FIXTURES_DIR}/{name} does not exist: record the embeddings with `make eval-record`"
        )


class StaleFixturesError(FixturesError):
    def __init__(self, reason: str) -> None:
        super().__init__(
            f"the fixtures do not belong to this evaluation set: {reason}. Record them again with"
            " `make eval-record`. If you have just done that, the ai-service image has other code"
            " than the working tree: run `docker compose up -d --build` first"
        )


class _Model(BaseModel):
    model_config = ConfigDict(frozen=True, extra="forbid")


class ManifestText(_Model):
    kind: TextKind
    id: str
    sha256: str


class Manifest(_Model):
    format: Literal[1]
    provider: str
    model: str
    model_digest: str
    dimensions: int = Field(gt=0)
    chunk_max_tokens: int
    chunk_overlap_tokens: int
    recorded_at: AwareDatetime
    embeddings_sha256: str
    # In the order of the vectors.
    texts: tuple[ManifestText, ...]


@dataclass(frozen=True, slots=True)
class Fixtures:
    manifest: Manifest
    # In the order of Dataset.chunks and of Dataset.cases.
    chunk_vectors: tuple[Vector, ...] = field(repr=False)
    question_vectors: tuple[Vector, ...] = field(repr=False)


def write_fixtures(
    root: Path,
    dataset: Dataset,
    vectors: Sequence[Sequence[float]],
    *,
    provider: str,
    model: str,
    model_digest: str,
    recorded_at: datetime,
) -> Manifest:
    """Replace the fixtures. ``vectors`` are in the order of ``dataset.embedded_texts()``.

    Both files are complete under a temporary name before the first one is replaced, so a write
    that fails keeps the old ones. The manifest is the last one: after a crash between the two,
    its hash does not match.
    """
    texts = _manifest_texts(dataset)
    if not vectors or len(vectors) != len(texts):
        raise ValueError(f"{len(vectors)} vectors for {len(texts)} texts")
    dimensions = len(vectors[0])
    if any(len(vector) != dimensions for vector in vectors):
        raise ValueError("the vectors have different dimensions")

    data = b"".join(struct.pack(f"<{dimensions}f", *vector) for vector in vectors)
    manifest = Manifest(
        format=1,
        provider=provider,
        model=model,
        model_digest=model_digest,
        dimensions=dimensions,
        chunk_max_tokens=dataset.chunk_max_tokens,
        chunk_overlap_tokens=dataset.chunk_overlap_tokens,
        recorded_at=recorded_at,
        embeddings_sha256=hashlib.sha256(data).hexdigest(),
        texts=texts,
    )
    manifest_json = json.dumps(manifest.model_dump(mode="json"), indent=2, sort_keys=True) + "\n"

    directory = root / FIXTURES_DIR
    directory.mkdir(exist_ok=True)
    new_embeddings = directory / f".{EMBEDDINGS_FILE}.tmp"
    new_manifest = directory / f".{MANIFEST_FILE}.tmp"
    try:
        new_embeddings.write_bytes(data)
        new_manifest.write_text(manifest_json, encoding="utf-8")
        os.replace(new_embeddings, directory / EMBEDDINGS_FILE)
        os.replace(new_manifest, directory / MANIFEST_FILE)
    finally:
        new_embeddings.unlink(missing_ok=True)
        new_manifest.unlink(missing_ok=True)
    return manifest


def load_fixtures(root: Path, dataset: Dataset) -> Fixtures:
    """Return the fixtures of ``dataset``.

    Raises ``MissingFixturesError``, or ``StaleFixturesError`` when they are broken or were
    recorded from other texts or chunk sizes.
    """
    manifest_json = _read(root, MANIFEST_FILE)
    data = _read(root, EMBEDDINGS_FILE)
    try:
        manifest = Manifest.model_validate_json(manifest_json)
    except ValidationError as exc:
        location = ".".join(map(str, exc.errors()[0]["loc"])) or "JSON"
        raise StaleFixturesError(f"{MANIFEST_FILE} is not valid ({location})") from None
    if len(data) != len(manifest.texts) * manifest.dimensions * FLOAT_SIZE:
        raise StaleFixturesError(f"{EMBEDDINGS_FILE} has the wrong size")
    if hashlib.sha256(data).hexdigest() != manifest.embeddings_sha256:
        raise StaleFixturesError(f"{EMBEDDINGS_FILE} is not the file that {MANIFEST_FILE} names")
    recorded_sizes = (manifest.chunk_max_tokens, manifest.chunk_overlap_tokens)
    sizes = (dataset.chunk_max_tokens, dataset.chunk_overlap_tokens)
    if recorded_sizes != sizes:
        raise StaleFixturesError(
            f"the chunk sizes (maximum, overlap) were {recorded_sizes} and are now {sizes}"
        )
    _check_texts(manifest.texts, _manifest_texts(dataset))

    vectors = tuple(struct.iter_unpack(f"<{manifest.dimensions}f", data))
    chunks = len(dataset.chunks)
    return Fixtures(manifest, vectors[:chunks], vectors[chunks:])


def _manifest_texts(dataset: Dataset) -> tuple[ManifestText, ...]:
    return tuple(
        ManifestText(kind=text.kind, id=text.id, sha256=text.sha256)
        for text in dataset.embedded_texts()
    )


def _read(root: Path, name: str) -> bytes:
    try:
        return (root / FIXTURES_DIR / name).read_bytes()
    except FileNotFoundError:
        raise MissingFixturesError(name) from None


def _check_texts(recorded: Sequence[ManifestText], current: Sequence[ManifestText]) -> None:
    """Raise ``StaleFixturesError`` with the first text that differs."""
    for old, new in zip(recorded, current, strict=False):
        if old == new:
            continue
        if (old.kind, old.id) == (new.kind, new.id):
            raise StaleFixturesError(f"the text of the {new.kind} {new.id} has changed")
        raise StaleFixturesError(f"the {new.kind} {new.id} is at the place of {old.id}")
    if len(recorded) > len(current):
        raise StaleFixturesError(f"{recorded[len(current)].id} does not exist any more")
    if len(recorded) < len(current):
        raise StaleFixturesError(f"{current[len(recorded)].id} is new")

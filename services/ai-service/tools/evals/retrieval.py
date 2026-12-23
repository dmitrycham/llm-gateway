"""Recall@k of the vector search, from the recorded embeddings. No network, database or model.

The search is the vector channel of the answers (``ai_service.answering.store.search``), in
Python: exact cosine distance over all chunks, without a threshold. The full-text channel for exact
codes needs PostgreSQL, so it is not measured here. A test marked ``db`` measures both channels
together, with the same recorded embeddings.
"""

import math
import sys
from collections.abc import Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import Final

from tools.evals.dataset import Case, CaseType, Chunk, Dataset, ExpectedSource, load_dataset
from tools.evals.fixtures import Fixtures, FixturesError, Manifest, load_fixtures

GROUPS: Final[tuple[CaseType, ...]] = ("answerable", "follow_up")
# An expected source after this rank is listed as a miss.
MISS_LIMIT: Final = 5
LIMITS: Final = (MISS_LIMIT, 10)
# The least Recall@5 over the cases of both groups (spec §14.2). A test in CI requires it.
RECALL_TARGET: Final = 0.80


class UnknownSourceError(Exception):
    """An expected source is in no chunk, so it has no rank."""


class MeasureError(Exception):
    """The recall cannot be measured. The message says what to do."""


@dataclass(frozen=True, slots=True)
class CaseResult:
    case: Case
    # Of each expected source, in the order of case.expected. The nearest chunk has rank 1.
    ranks: tuple[int, ...]

    def recall(self, k: int) -> float:
        """The share of the expected sources in the first ``k`` chunks."""
        return sum(rank <= k for rank in self.ranks) / len(self.ranks)


@dataclass(frozen=True, slots=True)
class Miss:
    """An expected source after ``MISS_LIMIT``."""

    case_id: str
    document: str
    rank: int


@dataclass(frozen=True, slots=True)
class Measurement:
    dataset: Dataset
    manifest: Manifest
    results: list[CaseResult]


def rank_chunks(
    question: Sequence[float], chunks: Sequence[Chunk], vectors: Sequence[Sequence[float]]
) -> list[Chunk]:
    """Return all chunks, the nearest one first."""
    ranked = sorted(
        zip(chunks, vectors, strict=True),
        # The document and the index give equal distances the same order in every run.
        key=lambda item: (cosine_distance(question, item[1]), item[0].document, item[0].index),
    )
    return [chunk for chunk, _ in ranked]


def cosine_distance(a: Sequence[float], b: Sequence[float]) -> float:
    norms = math.hypot(*a) * math.hypot(*b)
    if norms == 0:
        # A zero vector has no direction. pgvector gives NaN, which PostgreSQL sorts last.
        return math.inf
    return 1 - math.sumprod(a, b) / norms


def has_source(chunk: Chunk, source: ExpectedSource) -> bool:
    """Whether the chunk is of the source's document and has the whole quote."""
    return chunk.document == source.document and source.quote in chunk.text


def source_rank(source: ExpectedSource, ranked: Sequence[Chunk]) -> int:
    """The rank of the first chunk that has the source."""
    for rank, chunk in enumerate(ranked, start=1):
        if has_source(chunk, source):
            return rank
    raise UnknownSourceError(f"no chunk of {source.document} has the expected quote")


def evaluate(dataset: Dataset, fixtures: Fixtures) -> list[CaseResult]:
    """The ranks for the cases of ``GROUPS``. The other types do not count.

    Raises ``UnknownSourceError`` for a set that ``find_problems`` would not accept.
    """
    chunks = dataset.chunks
    results: list[CaseResult] = []
    for case, vector in zip(dataset.cases, fixtures.question_vectors, strict=True):
        if case.type not in GROUPS:
            continue
        if not case.expected:
            raise UnknownSourceError(f"{case.id}: there is no expected source")
        ranked = rank_chunks(vector, chunks, fixtures.chunk_vectors)
        try:
            ranks = tuple(source_rank(source, ranked) for source in case.expected)
        except UnknownSourceError as exc:
            raise UnknownSourceError(f"{case.id}: {exc}") from None
        results.append(CaseResult(case, ranks))
    return results


def mean_recall(results: Sequence[CaseResult], k: int) -> float:
    """The mean over the cases, not over their sources. NaN when there is no case."""
    if not results:
        return math.nan
    return math.fsum(result.recall(k) for result in results) / len(results)


def reaches_target(results: Sequence[CaseResult]) -> bool:
    """Whether Recall@5 over all cases is at least ``RECALL_TARGET``. False without a case."""
    return mean_recall(results, MISS_LIMIT) >= RECALL_TARGET


def target_text(results: Sequence[CaseResult]) -> str:
    verdict = "reached" if reaches_target(results) else "not reached"
    return f"Recall@{MISS_LIMIT} of both groups at least {RECALL_TARGET:.2f}: {verdict}"


def by_group(results: Sequence[CaseResult]) -> list[tuple[str, Sequence[CaseResult]]]:
    """The results of each group, and at the end those of both."""
    return [
        *((name, [r for r in results if r.case.type == name]) for name in GROUPS),
        ("both", results),
    ]


def find_misses(results: Sequence[CaseResult]) -> list[Miss]:
    return [
        Miss(result.case.id, source.document, rank)
        for result in results
        for source, rank in zip(result.case.expected, result.ranks, strict=True)
        if rank > MISS_LIMIT
    ]


def report(dataset: Dataset, manifest: Manifest, results: Sequence[CaseResult]) -> str:
    """The text for the terminal, without document text and vectors."""
    lines = [
        f"model: {manifest.provider}/{manifest.model}, {manifest.dimensions} dimensions",
        f"digest: {manifest.model_digest}",
        f"chunks: {len(dataset.chunks)}, at most {manifest.chunk_max_tokens} tokens,"
        f" overlap {manifest.chunk_overlap_tokens}",
        f"not verified: {dataset.unverified} of {len(dataset.cases)} cases",
        "",
        "".join(["group".ljust(12), "cases".rjust(6), *(f"Recall@{k}".rjust(11) for k in LIMITS)]),
    ]
    for name, group in by_group(results):
        cells = (f"{mean_recall(group, k):11.3f}" for k in LIMITS)
        lines.append("".join([name.ljust(12), f"{len(group):6}", *cells]))

    misses = [f"  {m.case_id}  {m.document}  rank {m.rank}" for m in find_misses(results)]
    return "\n".join(
        [
            *lines,
            "",
            f"target: {target_text(results)}",
            "",
            f"expected sources outside the first {MISS_LIMIT}: {len(misses)}",
            *misses,
        ]
    )


def measure(root: Path) -> Measurement:
    """Evaluate the set under ``root`` with its fixtures. Raises ``MeasureError``."""
    dataset = load_dataset(root)
    if dataset.load_problems:
        # Before the fixtures, which would only look stale.
        problems = "\n".join(dataset.load_problems)
        raise MeasureError(f"the evaluation set has problems:\n{problems}")
    try:
        fixtures = load_fixtures(root, dataset)
        results = evaluate(dataset, fixtures)
    except FixturesError as exc:
        raise MeasureError(str(exc)) from None
    except UnknownSourceError as exc:
        raise MeasureError(f"{exc}: run `make eval-check`") from None
    return Measurement(dataset, fixtures.manifest, results)


def run(root: Path) -> int:
    """The ``retrieval`` command: returns its exit code, which does not depend on the recall."""
    try:
        measured = measure(root)
    except MeasureError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(report(measured.dataset, measured.manifest, measured.results))
    return 0

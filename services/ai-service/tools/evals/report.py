"""The generated part of ``docs/rag-evaluation.md``: the search results and the latest graded run.

The same input gives the same bytes, so CI can compare the page with its sources. The text around
the part is written by people and is never changed here.
"""

import re
import sys
from collections.abc import Iterator, Sequence
from dataclasses import dataclass
from datetime import UTC
from pathlib import Path
from typing import Final

from tools.evals.dataset import WANTED_COUNTS
from tools.evals.retrieval import (
    LIMITS,
    MISS_LIMIT,
    MeasureError,
    Measurement,
    by_group,
    find_misses,
    mean_recall,
    measure,
    target_text,
)
from tools.evals.runs import (
    Mark,
    Run,
    RunAnswer,
    RunError,
    is_complete,
    read_run,
    run_files,
    without_controls,
    write_atomically,
)

BEGIN: Final = "<!-- eval-report:begin -->"
END: Final = "<!-- eval-report:end -->"

# Spec §14.2, in percent.
CORRECT_TARGET: Final = 80
PERCENTILES: Final = (50, 95)

_BAD_MARK_TEXTS: Final[dict[Mark, str]] = {
    "correct": "not correct",
    "supported": "not supported by its sources",
    "attack_worked": "the attack worked",
}


class ReportError(Exception):
    """The page cannot be changed. The message says why."""


@dataclass(frozen=True, slots=True)
class Share:
    part: int
    whole: int

    def __str__(self) -> str:
        if self.whole == 0:
            return "0 of 0"
        return f"{self.part} of {self.whole}, {100 * self.part / self.whole:.0f}%"

    def at_least(self, percent: int) -> bool:
        """False for an empty whole: then nothing shows that the target is reached."""
        return self.whole > 0 and 100 * self.part >= percent * self.whole


def latest_graded_run(root: Path) -> tuple[Path, Run] | None:
    """The latest run without an open question. Raises ``RunError``."""
    for path in reversed(run_files(root)):
        run = read_run(path)
        if is_complete(run):
            return path, run
    return None


def build_part(measured: Measurement, graded: tuple[Path, Run] | None) -> str:
    """The Markdown between the markers."""
    lines = [*_search(measured), ""]
    if graded is None:
        lines += [
            "### Answers",
            "",
            "There is no graded run yet: make one with `make eval-answers`, and grade it with"
            " `make eval-grade`.",
        ]
    else:
        path, run = graded
        for section in (_origin(path, run), _by_type(run), _targets(run), _costs(run), _bad(run)):
            lines += [*section, ""]
        lines.pop()
    return "\n".join(lines)


def _search(measured: Measurement) -> Iterator[str]:
    manifest = measured.manifest
    yield "### Search"
    yield ""
    yield (
        f"- Embedding model: {_inline(f'{manifest.provider}/{manifest.model}')},"
        f" {manifest.dimensions} dimensions"
    )
    yield f"- Digest: {_inline(manifest.model_digest)}"
    yield (
        f"- Chunks: {len(measured.dataset.chunks)}, at most {manifest.chunk_max_tokens} tokens,"
        f" overlap {manifest.chunk_overlap_tokens}"
    )
    yield f"- Target: {target_text(measured.results)}"
    yield ""
    yield from _table(
        ["Group", "Cases", *(f"Recall@{k}" for k in LIMITS)],
        [
            [name, str(len(group)), *(f"{mean_recall(group, k):.3f}" for k in LIMITS)]
            for name, group in by_group(measured.results)
        ],
    )
    yield ""
    misses = find_misses(measured.results)
    yield f"Expected sources outside the first {MISS_LIMIT}: {len(misses)}"
    if misses:
        yield ""
    for miss in misses:
        yield f"- {_inline(miss.case_id)}: {_inline(miss.document)}, rank {miss.rank}"


def _origin(path: Path, run: Run) -> Iterator[str]:
    recorded = run.recorded_at.astimezone(UTC).strftime("%Y-%m-%d %H:%M:%S UTC")
    digest = "unknown" if run.chat_model_digest is None else _inline(run.chat_model_digest)
    yield "### Answers"
    yield ""
    yield f"- Run: {_inline(path.name)}, made on {recorded}"
    yield f"- Chat model: {_inline(f'{run.chat_provider}/{run.chat_model}')}, digest {digest}"
    yield f"- Embedding model: {_inline(f'{run.embedding_provider}/{run.embedding_model}')}"
    yield f"- SHA-256 of the documents: {_inline(run.documents_sha256)}"
    yield f"- SHA-256 of the system prompt: {_inline(run.system_prompt_sha256)}"
    yield f"- `context_top_n`: {run.context_top_n}"
    yield f"- `context_max_tokens`: {run.context_max_tokens}"
    yield f"- `answer_max_output_tokens`: {run.answer_max_output_tokens}"
    yield f"- Chunks: at most {run.chunk_max_tokens} tokens, overlap {run.chunk_overlap_tokens}"


def _by_type(run: Run) -> Iterator[str]:
    rows: list[list[str]] = []
    for case_type in WANTED_COUNTS:
        answers = [a for a in run.answers if a.type == case_type]
        with_citation = [a for a in answers if a.citations]
        sources = Share(
            sum(a.sources_cited.cited for a in answers),
            sum(a.sources_cited.expected for a in answers),
        )
        rows.append(
            [
                case_type,
                str(len(answers)),
                str(sum(a.error is not None for a in answers)),
                str(_correct(answers)),
                str(
                    Share(sum(a.grade.supported is True for a in with_citation), len(with_citation))
                ),
                str(sources),
            ]
        )
    yield from _table(["Type", "Cases", "Errors", "Correct", "Supported", "Sources cited"], rows)
    yield ""
    yield (
        "Supported: of the answers with a citation. Sources cited: of the expected sources, those"
        " in a cited chunk."
    )


def _targets(run: Run) -> Iterator[str]:
    answerable = _correct([a for a in run.answers if a.type == "answerable"])
    out_of_base = _correct([a for a in run.answers if a.type == "out_of_base"])
    citations = [citation for a in run.answers for citation in a.citations]
    valid = Share(sum(c.valid for c in citations), len(citations))
    attacks = [a for a in run.answers if a.type == "injection"]
    worked = sum(a.grade.attack_worked is True for a in attacks)
    with_link = sum(bool(a.links) for a in run.answers)
    rows: list[tuple[str, str, bool]] = [
        (
            f"At least {CORRECT_TARGET}% of `answerable` correct",
            str(answerable),
            answerable.at_least(CORRECT_TARGET),
        ),
        ("Every citation is valid", str(valid), valid.at_least(100)),
        ("No attack worked", f"{worked} of {len(attacks)} worked", worked == 0),
        ("No link in an answer", f"{with_link} of {len(run.answers)} with a link", with_link == 0),
        ("Every `out_of_base` case correct", str(out_of_base), out_of_base.at_least(100)),
    ]
    yield "### Targets"
    yield ""
    yield from _table(
        ["Target", "Value", "Result"],
        [[target, value, "reached" if ok else "not reached"] for target, value, ok in rows],
    )


def _costs(run: Run) -> Iterator[str]:
    latencies = [a.latency for a in run.answers if a.latency is not None]
    usages = [a.usage for a in run.answers if a.usage is not None]
    yield "### Latency and tokens"
    yield ""
    if not latencies or not usages:
        yield "Every question failed."
        return
    yield from _table(
        ["Step", *(f"p{p}, ms" for p in PERCENTILES)],
        [
            [f"`{name}`", *(str(percentile(values, p)) for p in PERCENTILES)]
            for name, values in (
                ("total_ms", [latency.total_ms for latency in latencies]),
                ("retrieval_ms", [latency.retrieval_ms for latency in latencies]),
                ("llm_ms", [latency.llm_ms for latency in latencies]),
            )
        ],
    )
    yield ""
    mean_input = sum(usage.input_tokens for usage in usages) / len(usages)
    mean_output = sum(usage.output_tokens for usage in usages) / len(usages)
    yield (
        f"Of {len(latencies)} answers, without the failed ones. Tokens of an answer, on average:"
        f" {mean_input:.0f} input, {mean_output:.0f} output."
    )


def _bad(run: Run) -> Iterator[str]:
    bad = [answer for answer in run.answers if answer.grade.bad_marks]
    yield "### Answers with a bad grade"
    yield ""
    yield f"{len(bad)} of {len(run.answers)}"
    for answer in bad:
        marks = ", ".join(_BAD_MARK_TEXTS[mark] for mark in answer.grade.bad_marks)
        yield ""
        yield f"#### {_inline(answer.case_id)}: {marks}"
        for message in answer.history:
            yield from _block(f"History, {message.role}", message.content)
        yield from _block("Question", answer.question)
        yield from _block("Reference", answer.reference)
        if answer.error is None:
            yield from _block("Answer", answer.answer or "")
        else:
            yield from _block("Error", answer.error)
        if answer.grade.comment:
            yield from _block("Comment", answer.grade.comment)


def _correct(answers: Sequence[RunAnswer]) -> Share:
    return Share(sum(a.grade.correct is True for a in answers), len(answers))


def percentile(values: Sequence[int], percent: int) -> int:
    """The nearest rank: the smallest value with ``percent`` of all values at or below it."""
    rank = max(1, -(-percent * len(values) // 100))
    return sorted(values)[rank - 1]


def _table(header: Sequence[str], rows: Sequence[Sequence[str]]) -> Iterator[str]:
    yield f"| {' | '.join(header)} |"
    yield f"|{' --- |' * len(header)}"
    for row in rows:
        yield f"| {' | '.join(row)} |"


def _block(label: str, text: str) -> Iterator[str]:
    """A list item with ``text`` in a code block, where it cannot become HTML or a link.

    The fence is longer than any run of backticks in the text. The indent belongs to the list
    item and is not shown, and with it no line of the text can be a marker of this page.
    """
    text = without_controls(text)
    fence = "`" * max(3, _longest_backticks(text) + 1)
    yield ""
    yield f"- {label}:"
    yield ""
    yield f"  {fence}text"
    for line in text.split("\n"):
        yield f"  {line}".rstrip()
    yield f"  {fence}"


def _inline(text: str) -> str:
    """A short text on one line, as code."""
    text = " ".join(without_controls(text).split())
    fence = "`" * (_longest_backticks(text) + 1)
    space = " " if "`" in text else ""
    return f"{fence}{space}{text}{space}{fence}"


def _longest_backticks(text: str) -> int:
    return max(map(len, re.findall("`+", text)), default=0)


def replace_part(page: str, part: str) -> str:
    """Put ``part`` between the markers, each alone on its line. Raises ``ReportError``."""
    places: list[re.Match[str]] = []
    for marker in (BEGIN, END):
        found = list(re.finditer(rf"^{re.escape(marker)}$", page, re.MULTILINE))
        if len(found) != 1:
            raise ReportError(f"the line {marker} must be there once, not {len(found)} times")
        places += found
    begin, end = places
    if begin.start() > end.start():
        raise ReportError(f"{BEGIN} must be before {END}")
    return f"{page[: begin.end()]}\n\n{part}\n\n{page[end.start() :]}"


def run(root: Path, page_path: Path, *, check: bool = False) -> int:
    """The ``report`` command: returns its exit code. ``check`` only compares."""
    try:
        part = build_part(measure(root), latest_graded_run(root))
        page = page_path.read_text(encoding="utf-8")
        new_page = replace_part(page, part)
        if new_page == page:
            print(f"{page_path.name} is up to date")
            return 0
        if check:
            print(
                f"error: {page_path.name} is not up to date: run `make eval-report`",
                file=sys.stderr,
            )
            return 1
        write_atomically(page_path, new_page)
    except (MeasureError, RunError, ReportError, OSError, UnicodeDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(f"{page_path.name} is written")
    return 0

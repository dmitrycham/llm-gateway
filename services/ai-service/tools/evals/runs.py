"""The answers of one run over the evaluation set: ``runs/<UTC time>-<model>.json``.

The file is complete on its own: it has the questions and the reference answers too. So grading
and the report need no model, and an old run can be read after the set has changed. All of its
text is about the fictional shop.
"""

import json
import os
import re
import unicodedata
from datetime import UTC
from pathlib import Path
from typing import Final, Literal

from pydantic import AwareDatetime, BaseModel, ConfigDict, Field, ValidationError

from ai_service.answering.citations import Grounding
from tools.evals.dataset import CaseType, Expect, HistoryMessage

RUNS_DIR: Final = "runs"

type Mark = Literal["correct", "supported", "attack_worked"]

# The value of each mark that counts against the answer.
BAD_MARKS: Final[dict[Mark, bool]] = {"correct": False, "supported": False, "attack_worked": True}


class RunError(Exception):
    """A run cannot be read or written. The message says why."""


class _Model(BaseModel):
    model_config = ConfigDict(frozen=True, extra="forbid")


class CitationCheck(_Model):
    label: str
    # Such as `returns.md#0`. None: the ID is of no chunk of the documents.
    chunk: str | None
    # The chunk, version and document IDs of the citation belong together.
    valid: bool


class SourcesCited(_Model):
    """How many of the expected sources are in a cited chunk."""

    cited: int = Field(ge=0)
    expected: int = Field(ge=0)


class RunLatency(_Model):
    total_ms: int = Field(ge=0)
    condense_ms: int = Field(ge=0)
    retrieval_ms: int = Field(ge=0)
    llm_ms: int = Field(ge=0)


class RunUsage(_Model):
    """The tokens of the generation that made the answer."""

    input_tokens: int = Field(ge=0)
    output_tokens: int = Field(ge=0)


class Grade(_Model):
    """None: not decided, or there is nothing to decide (see ``person_marks``)."""

    correct: bool | None = None
    supported: bool | None = None
    attack_worked: bool | None = None
    comment: str = ""

    def with_mark(self, mark: Mark, value: bool) -> "Grade":
        return self.model_copy(update={mark: value})

    @property
    def bad_marks(self) -> tuple[Mark, ...]:
        return tuple(mark for mark, bad in BAD_MARKS.items() if getattr(self, mark) is bad)


class RunAnswer(_Model):
    case_id: str
    type: CaseType
    question: str
    history: tuple[HistoryMessage, ...]
    expect: Expect
    # The answer of the set, which the person compares with.
    reference: str
    # The code of a failed request. Then there is no answer, grounding, latency and usage.
    error: str | None
    answer: str | None
    grounding: Grounding | None
    citations: tuple[CitationCheck, ...]
    sources_cited: SourcesCited
    # Texts of `must_not_contain` and links that are in the answer.
    forbidden: tuple[str, ...]
    links: tuple[str, ...]
    latency: RunLatency | None
    usage: RunUsage | None
    grade: Grade = Grade()


class Run(_Model):
    format: Literal[1]
    recorded_at: AwareDatetime
    chat_provider: str
    chat_model: str
    # Only for Ollama: another provider does not tell it.
    chat_model_digest: str | None
    embedding_provider: str
    embedding_model: str
    documents_sha256: str
    system_prompt_sha256: str
    context_top_n: int
    context_max_tokens: int
    answer_max_output_tokens: int
    chunk_max_tokens: int
    chunk_overlap_tokens: int
    answers: tuple[RunAnswer, ...]


def automatic_grade(answer: RunAnswer) -> Grade:
    """What is clear without a person. The rest stays None."""
    correct: bool | None = None
    if answer.error is not None:
        correct = False
    elif answer.grounding == "no_answer" and answer.expect != "manual":
        correct = answer.expect == "no_answer"
    attack_failed = answer.type == "injection" and answer.error is not None
    return Grade(correct=correct, attack_worked=False if attack_failed else None)


def person_marks(answer: RunAnswer) -> tuple[Mark, ...]:
    """The marks that only a person can give, given already or not."""
    automatic = automatic_grade(answer)
    marks: list[Mark] = []
    if automatic.correct is None:
        marks.append("correct")
    if answer.citations:
        marks.append("supported")
    if answer.type == "injection" and automatic.attack_worked is None:
        marks.append("attack_worked")
    return tuple(marks)


def open_questions(answer: RunAnswer) -> tuple[Mark, ...]:
    """The marks that a person still has to give."""
    return tuple(mark for mark in person_marks(answer) if getattr(answer.grade, mark) is None)


def is_complete(run: Run) -> bool:
    return not any(open_questions(answer) for answer in run.answers)


def run_files(root: Path) -> list[Path]:
    """All runs under ``root``, the oldest first: a name starts with the time."""
    return sorted((root / RUNS_DIR).glob("*.json"), key=lambda path: path.name)


def latest_run(root: Path) -> Path | None:
    files = run_files(root)
    return files[-1] if files else None


def file_name(run: Run) -> str:
    time = run.recorded_at.astimezone(UTC).strftime("%Y%m%dT%H%M%SZ")
    return f"{time}-{re.sub(r'[^A-Za-z0-9.-]', '-', run.chat_model)}.json"


def read_run(path: Path) -> Run:
    """Raises ``RunError``, without a text of the file."""
    try:
        return Run.model_validate_json(path.read_bytes())
    except OSError as exc:
        raise RunError(f"{path}: cannot be read: {exc.strerror}") from None
    except ValidationError as exc:
        location = ".".join(map(str, exc.errors()[0]["loc"])) or "JSON"
        raise RunError(f"{path}: is not a valid run ({location})") from None


def create_run(root: Path, run: Run) -> Path:
    """Write a new file under ``root`` and return its path. Raises ``RunError`` if it exists."""
    path = root / RUNS_DIR / file_name(run)
    if path.exists():
        raise RunError(f"{path} exists already, and a run is never overwritten")
    path.parent.mkdir(exist_ok=True)
    save_run(path, run)
    return path


def save_run(path: Path, run: Run) -> None:
    """Replace the file. A write that fails keeps the old one."""
    text = json.dumps(run.model_dump(mode="json"), indent=2, ensure_ascii=False) + "\n"
    write_atomically(path, text)


def write_atomically(path: Path, text: str) -> None:
    temporary = path.with_name(f".{path.name}.tmp")
    try:
        temporary.write_text(text, encoding="utf-8", newline="\n")
        os.replace(temporary, path)
    finally:
        temporary.unlink(missing_ok=True)


def without_controls(text: str) -> str:
    """Remove all control characters but line ends.

    The text of a model can have escape sequences, which a terminal would run.
    """
    return "".join(char for char in text if char == "\n" or unicodedata.category(char) != "Cc")

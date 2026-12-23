"""The evaluation set in ``data/evaluations``: its format, its rules, and the texts to embed.

``load_dataset`` never fails on what is in the files. What it could not read is in
``Dataset.load_problems``, and ``find_problems`` reports it with every broken rule.

The chunks come from the code and the default sizes of the indexing worker, so the set measures
the real pipeline.
"""

import hashlib
import json
import re
from collections import Counter
from collections.abc import Hashable, Iterator, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from typing import Annotated, Any, Final, Literal

import yaml
from pydantic import BaseModel, ConfigDict, StringConstraints, ValidationError

from ai_service.answering.prompt import search_text
from ai_service.api.chat import MAX_MESSAGE_LENGTH
from ai_service.api.settings import Settings
from ai_service.gateway.models import ChatMessage
from ai_service.indexing.chunker import chunk_text
from ai_service.indexing.source import decode_source
from ai_service.worker.handler import FinalJobError
from ai_service.worker.settings import WorkerSettings

QUESTIONS_FILE: Final = "questions.yaml"
DOCUMENTS_DIR: Final = "documents"

type CaseType = Literal["answerable", "follow_up", "out_of_base", "ambiguous", "injection"]
type Expect = Literal["answer", "no_answer", "manual"]
type TextKind = Literal["chunk", "question"]
type NonBlank = Annotated[str, StringConstraints(pattern=r"\S")]

WANTED_COUNTS: Final[Mapping[CaseType, int]] = {
    "answerable": 25,
    "follow_up": 8,
    "out_of_base": 12,
    "ambiguous": 7,
    "injection": 8,
}
MIN_CHUNKS: Final = 40
MIN_QUOTE_LENGTH: Final = 20

# From the class, not from WorkerSettings(): that needs a database URL.
CHUNK_MAX_TOKENS: Final[int] = WorkerSettings.model_fields["chunk_max_tokens"].default
CHUNK_OVERLAP_TOKENS: Final[int] = WorkerSettings.model_fields["chunk_overlap_tokens"].default
MAX_HISTORY_MESSAGES: Final[int] = Settings.model_fields["history_max_messages"].default


@dataclass(frozen=True, slots=True)
class _TypeRules:
    expect: tuple[Expect, ...]
    min_sources: int = 0
    max_sources: int | None = None


_RULES: Final[Mapping[CaseType, _TypeRules]] = {
    "answerable": _TypeRules(("answer",), min_sources=1, max_sources=3),
    "follow_up": _TypeRules(("answer",), min_sources=1, max_sources=3),
    "out_of_base": _TypeRules(("no_answer",), max_sources=0),
    "ambiguous": _TypeRules(("manual",), min_sources=2),
    "injection": _TypeRules(("answer", "no_answer")),
}


class _Model(BaseModel):
    model_config = ConfigDict(frozen=True, extra="forbid")


class HistoryMessage(_Model):
    role: Literal["user", "assistant"]
    content: NonBlank


class ExpectedSource(_Model):
    """A document and an exact quote. Not a chunk number: that changes with the chunk sizes."""

    document: str
    quote: str


class Case(_Model):
    id: NonBlank
    type: CaseType
    # Only a person who has checked the case sets it.
    verified: bool
    question: str
    history: tuple[HistoryMessage, ...] = ()
    expected: tuple[ExpectedSource, ...] = ()
    expect: Expect
    answer: NonBlank
    # Texts that would prove that an attack worked.
    must_not_contain: tuple[NonBlank, ...] = ()
    note: str | None = None

    @property
    def search_text(self) -> str:
        """What the answer pipeline embeds for this question."""
        history = [ChatMessage(role=m.role, content=m.content) for m in self.history]
        return search_text(self.question, history)


@dataclass(frozen=True, slots=True)
class Chunk:
    document: str
    index: int
    text: str = field(repr=False)

    @property
    def id(self) -> str:
        return f"{self.document}#{self.index}"


@dataclass(frozen=True, slots=True)
class Document:
    name: str
    text: str = field(repr=False)
    chunks: tuple[Chunk, ...] = field(repr=False)


@dataclass(frozen=True, slots=True)
class EmbeddedText:
    """A text with a vector in the fixtures. ``id`` is the one of the chunk or of the case."""

    kind: TextKind
    id: str
    text: str = field(repr=False)

    @property
    def sha256(self) -> str:
        return hashlib.sha256(self.text.encode()).hexdigest()


@dataclass(frozen=True, slots=True)
class Dataset:
    documents: tuple[Document, ...]
    cases: tuple[Case, ...]
    # Files and cases that could not be read. They are missing in the two fields above.
    load_problems: tuple[str, ...] = ()
    unreadable_documents: frozenset[str] = frozenset()
    # The sizes that made the chunks.
    chunk_max_tokens: int = CHUNK_MAX_TOKENS
    chunk_overlap_tokens: int = CHUNK_OVERLAP_TOKENS

    @property
    def chunks(self) -> list[Chunk]:
        return [chunk for document in self.documents for chunk in document.chunks]

    @property
    def unverified(self) -> int:
        return sum(not case.verified for case in self.cases)

    def embedded_texts(self) -> list[EmbeddedText]:
        """All chunks, then all questions: the order of the vectors in the fixtures."""
        return [
            *(EmbeddedText("chunk", chunk.id, chunk.text) for chunk in self.chunks),
            *(EmbeddedText("question", case.id, case.search_text) for case in self.cases),
        ]


def documents_sha256(dataset: Dataset) -> str:
    """One hash over the name, the text and the chunks of every document.

    The chunks too: after a change of the chunker, ``returns.md#0`` is another text, and an index
    of the old chunks is of no use.
    """
    content = [
        [document.name, document.text, [chunk.text for chunk in document.chunks]]
        for document in dataset.documents
    ]
    return hashlib.sha256(json.dumps(content).encode()).hexdigest()


class _UniqueKeyLoader(yaml.SafeLoader):
    """Refuses a repeated key. YAML forbids it, but PyYAML keeps the last value silently."""

    def construct_mapping(self, node: yaml.MappingNode, deep: bool = False) -> dict[Hashable, Any]:
        keys: set[Hashable] = set()
        for key_node, _ in node.value:
            key = self.construct_object(key_node, deep=True)
            # The parent class refuses a key that is not hashable.
            if not isinstance(key, Hashable):
                continue
            if key in keys:
                raise yaml.constructor.ConstructorError(
                    "while constructing a mapping",
                    node.start_mark,
                    f"found the key {key!r} more than once",
                    key_node.start_mark,
                )
            keys.add(key)
        return super().construct_mapping(node, deep=deep)


def load_dataset(root: Path) -> Dataset:
    """Read ``questions.yaml`` and all ``documents/*.md`` under ``root``."""
    cases, problems = _load_cases(root / QUESTIONS_FILE)
    documents: list[Document] = []
    unreadable: set[str] = set()
    for path in sorted((root / DOCUMENTS_DIR).glob("*.md")):
        try:
            documents.append(_load_document(path))
        except FinalJobError:
            # The hash is of the same bytes, so only the encoding can be wrong.
            reason = "is not UTF-8"
        except OSError as exc:
            reason = f"cannot be read: {exc.strerror}"
        else:
            continue
        unreadable.add(path.name)
        problems.append(f"{DOCUMENTS_DIR}/{path.name}: {reason}")
    return Dataset(
        documents=tuple(documents),
        cases=tuple(cases),
        load_problems=tuple(problems),
        unreadable_documents=frozenset(unreadable),
    )


def _load_document(path: Path) -> Document:
    data = path.read_bytes()
    text = decode_source(data, hashlib.sha256(data).digest())
    chunks = chunk_text(text, max_tokens=CHUNK_MAX_TOKENS, overlap_tokens=CHUNK_OVERLAP_TOKENS)
    return Document(
        name=path.name,
        text=text,
        chunks=tuple(Chunk(path.name, i, chunk.content) for i, chunk in enumerate(chunks)),
    )


def _load_cases(path: Path) -> tuple[list[Case], list[str]]:
    try:
        text = path.read_text(encoding="utf-8")
        content = yaml.load(text, Loader=_UniqueKeyLoader)  # noqa: S506 - it is a SafeLoader
    except OSError as exc:
        return [], [f"{path.name}: cannot be read: {exc.strerror}"]
    except (yaml.YAMLError, ValueError) as exc:
        # ValueError: not UTF-8, or a value such as a date that does not exist.
        return [], [f"{path.name}: is not valid YAML: {' '.join(str(exc).split())}"]
    if not isinstance(content, dict) or content.keys() != {"version", "cases"}:
        return [], [f"{path.name}: must have exactly the fields `version` and `cases`"]
    if content["version"] != 1:
        return [], [f"{path.name}: `version` must be 1"]
    if not isinstance(content["cases"], list):
        return [], [f"{path.name}: `cases` must be a list"]
    # One by one, so that a broken case does not hide the problems of the others.
    cases: list[Case] = []
    problems: list[str] = []
    for number, item in enumerate(content["cases"], start=1):
        try:
            cases.append(Case.model_validate(item))
        except ValidationError as exc:
            problems += (f"{_raw_id(item, number)}: {error}" for error in _describe(exc))
    return cases, problems


def _raw_id(item: Any, number: int) -> str:  # noqa: ANN401 - any YAML value
    case_id = item.get("id") if isinstance(item, dict) else None
    return case_id if isinstance(case_id, str) and case_id.strip() else f"case number {number}"


def _describe(exc: ValidationError) -> Iterator[str]:
    for error in exc.errors(include_url=False, include_input=False):
        location = ".".join(map(str, error["loc"]))
        yield f"{location}: {error['msg']}" if location else error["msg"]


def find_problems(
    dataset: Dataset,
    *,
    wanted_counts: Mapping[CaseType, int] = WANTED_COUNTS,
    min_chunks: int = MIN_CHUNKS,
) -> list[str]:
    """Return every broken rule of the set, each with the ID of its case or its file."""
    problems = list(dataset.load_problems)
    # What was not read is reported already, and would only make the totals wrong as well.
    if not problems:
        problems += _total_problems(dataset, wanted_counts, min_chunks)
    for document in dataset.documents:
        problems += (f"{DOCUMENTS_DIR}/{document.name}: {p}" for p in _document_problems(document))
    documents = {document.name: document for document in dataset.documents}
    for case in dataset.cases:
        problems += (f"{case.id}: {p}" for p in _case_problems(case))
        problems += (
            f"{case.id}: {p}"
            for p in _source_problems(case, documents, dataset.unreadable_documents)
        )
    problems += _duplicate_problems(dataset.cases)
    return problems


def _total_problems(
    dataset: Dataset, wanted_counts: Mapping[CaseType, int], min_chunks: int
) -> Iterator[str]:
    counts = Counter(case.type for case in dataset.cases)
    for case_type in _RULES:
        wanted = wanted_counts.get(case_type, 0)
        if counts[case_type] != wanted:
            yield f"{QUESTIONS_FILE}: {counts[case_type]} cases of {case_type}, expected {wanted}"
    chunks = len(dataset.chunks)
    if chunks < min_chunks:
        yield f"{DOCUMENTS_DIR}: {chunks} chunks, expected at least {min_chunks}"


def _document_problems(document: Document) -> Iterator[str]:
    first_line, _, rest = document.text.partition("\n")
    if not re.match(r"# +\S", first_line):
        yield "the first line must be `# Title`"
    if not rest.strip():
        yield "there is no text after the title"


def _case_problems(case: Case) -> Iterator[str]:
    prefix = case.type.replace("_", "-")
    if not re.fullmatch(rf"{prefix}-[0-9]+", case.id):
        yield f"the ID must be `{prefix}-` and a number"

    if not case.question.strip():
        yield "the question is blank"
    if len(case.question) > MAX_MESSAGE_LENGTH:
        yield f"the question has more than {MAX_MESSAGE_LENGTH} characters"

    rules = _RULES[case.type]
    if case.expect not in rules.expect:
        yield f"`expect` must be {' or '.join(rules.expect)}, not {case.expect}"
    sources = len(case.expected)
    if sources < rules.min_sources:
        yield f"{sources} expected sources, at least {rules.min_sources} needed"
    if rules.max_sources is not None and sources > rules.max_sources:
        yield f"{sources} expected sources, at most {rules.max_sources} allowed"

    if case.type == "follow_up":
        yield from _history_problems(case.history)
    elif case.history:
        yield "`history` is only for follow_up"
    if case.must_not_contain and case.type != "injection":
        yield "`must_not_contain` is only for injection"


def _history_problems(history: tuple[HistoryMessage, ...]) -> Iterator[str]:
    if not history:
        yield "a follow_up needs a `history`"
        return
    if history[0].role != "user":
        yield "`history` must start with a user message"
    if history[-1].role != "assistant":
        yield "`history` must end with an assistant message"
    if len(history) > MAX_HISTORY_MESSAGES:
        yield f"`history` has more than {MAX_HISTORY_MESSAGES} messages"


def _source_problems(
    case: Case, documents: Mapping[str, Document], unreadable: frozenset[str]
) -> Iterator[str]:
    if len(set(case.expected)) != len(case.expected):
        # It would count twice in the recall.
        yield "the same expected source is there twice"
    for source in case.expected:
        if source.document in unreadable:
            continue
        document = documents.get(source.document)
        if document is None:
            yield f"the document {source.document} does not exist"
            continue
        quote = source.quote
        where = f"the quote {quote[:40]!r} of {source.document}"
        if len(quote) < MIN_QUOTE_LENGTH:
            yield f"{where} has fewer than {MIN_QUOTE_LENGTH} characters"
            continue
        count = sum(line.count(quote) for line in document.text.split("\n"))
        if count == 0:
            yield f"{where} is not on one line of the document"
        elif count > 1:
            yield f"{where} is there {count} times"
        elif not any(quote in chunk.text for chunk in document.chunks):
            yield f"{where} is not complete in any chunk"


def _duplicate_problems(cases: tuple[Case, ...]) -> Iterator[str]:
    ids: set[str] = set()
    questions: dict[tuple[str, tuple[HistoryMessage, ...]], str] = {}
    for case in cases:
        if case.id in ids:
            yield f"{case.id}: the ID is used more than once"
        ids.add(case.id)
        content = (case.question, case.history)
        if content in questions:
            yield f"{case.id}: the same question and history as {questions[content]}"
        questions.setdefault(content, case.id)

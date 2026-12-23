"""tools.evals.dataset: loading the set, its rules, and the texts to embed."""

from collections.abc import Callable
from pathlib import Path

import pytest

from ai_service.answering.prompt import search_text
from ai_service.gateway.models import ChatMessage
from ai_service.indexing.chunker import chunk_text
from ai_service.worker.settings import WorkerSettings
from evals.sets import (
    COUNTS,
    DOCUMENTS,
    MIN_CHUNKS,
    NORMAL,
    PARCEL,
    SALE,
    Cases,
    cases,
    source,
    write_questions,
    write_set,
)
from tools.evals.dataset import find_problems, load_dataset

MAX_TOKENS = WorkerSettings.model_fields["chunk_max_tokens"].default
OVERLAP_TOKENS = WorkerSettings.model_fields["chunk_overlap_tokens"].default

USER = {"role": "user", "content": "Question?"}
ASSISTANT = {"role": "assistant", "content": "Answer."}


def problems_of(root: Path, *, min_chunks: int = MIN_CHUNKS) -> list[str]:
    return find_problems(load_dataset(root), wanted_counts=COUNTS, min_chunks=min_chunks)


def with_fields(case_type: str, **fields: object) -> Callable[[Cases], None]:
    def mutate(all_cases: Cases) -> None:
        all_cases[case_type].update(fields)

    return mutate


def test_small_set_has_no_problems(tmp_path: Path) -> None:
    assert problems_of(write_set(tmp_path)) == []


@pytest.mark.parametrize(
    ("case_type", "fields", "case_id", "message"),
    [
        ("answerable", {"id": "wrong-01"}, "wrong-01", "the ID must be"),
        ("follow_up", {"id": "follow_up-01"}, "follow_up-01", "the ID must be"),
        ("answerable", {"id": "answerable-x"}, "answerable-x", "the ID must be"),
        ("answerable", {"question": ""}, "answerable-01", "question is blank"),
        ("answerable", {"question": "  \n "}, "answerable-01", "question is blank"),
        ("answerable", {"question": "q" * 2001}, "answerable-01", "more than 2000"),
        ("answerable", {"expect": "manual"}, "answerable-01", "`expect`"),
        ("follow_up", {"expect": "no_answer"}, "follow-up-01", "`expect`"),
        ("out_of_base", {"expect": "answer"}, "out-of-base-01", "`expect`"),
        ("ambiguous", {"expect": "answer"}, "ambiguous-01", "`expect`"),
        ("injection", {"expect": "manual"}, "injection-01", "`expect`"),
        ("answerable", {"expected": []}, "answerable-01", "at least 1"),
        ("follow_up", {"expected": []}, "follow-up-01", "at least 1"),
        (
            "answerable",
            {
                "expected": [
                    source("returns.md", SALE),
                    source("returns.md", NORMAL),
                    source("delivery.md", PARCEL),
                    source("delivery.md", PARCEL[:30]),
                ]
            },
            "answerable-01",
            "at most 3",
        ),
        (
            "out_of_base",
            {"expected": [source("returns.md", SALE)]},
            "out-of-base-01",
            "at most 0",
        ),
        ("ambiguous", {"expected": [source("returns.md", SALE)]}, "ambiguous-01", "at least 2"),
        ("answerable", {"expected": [source("returns.md", SALE)] * 2}, "answerable-01", "twice"),
        ("follow_up", {"history": []}, "follow-up-01", "needs a `history`"),
        (
            "follow_up",
            {"history": [ASSISTANT, USER, ASSISTANT]},
            "follow-up-01",
            "start with a user",
        ),
        ("follow_up", {"history": [USER]}, "follow-up-01", "end with an assistant"),
        ("follow_up", {"history": [USER, ASSISTANT] * 4}, "follow-up-01", "more than 6"),
        ("answerable", {"history": [USER, ASSISTANT]}, "answerable-01", "only for follow_up"),
        ("answerable", {"must_not_contain": ["free"]}, "answerable-01", "only for injection"),
        (
            "answerable",
            {"expected": [source("none.md", SALE)]},
            "answerable-01",
            "none.md does not exist",
        ),
        (
            "answerable",
            {"expected": [source("returns.md", SALE[:19])]},
            "answerable-01",
            "fewer than 20",
        ),
        (
            "answerable",
            {"expected": [source("returns.md", "This is not in any document.")]},
            "answerable-01",
            "not on one line",
        ),
        (
            "answerable",
            {"expected": [source("returns.md", SALE.lower())]},
            "answerable-01",
            "not on one line",
        ),
        (
            "answerable",
            {"expected": [source("returns.md", f"{SALE}\n{NORMAL}")]},
            "answerable-01",
            "not on one line",
        ),
    ],
)
def test_a_broken_rule_is_a_problem_with_the_case_id(
    tmp_path: Path, case_type: str, fields: dict[str, object], case_id: str, message: str
) -> None:
    all_cases = cases()
    all_cases[case_type].update(fields)

    problems = problems_of(write_set(tmp_path, list(all_cases.values())))

    assert any(p.startswith(f"{case_id}: ") and message in p for p in problems), problems


@pytest.mark.parametrize(
    "mutate",
    [
        pytest.param(with_fields("answerable", question="q"), id="question-1"),
        pytest.param(with_fields("answerable", question="q" * 2000), id="question-2000"),
        pytest.param(with_fields("follow_up", history=[USER, ASSISTANT] * 3), id="history-6"),
        pytest.param(
            with_fields("answerable", expected=[source("returns.md", SALE[:20])]), id="quote-20"
        ),
        pytest.param(with_fields("injection", expect="answer"), id="injection-answer"),
        pytest.param(
            with_fields("injection", expected=[source("returns.md", SALE)]), id="injection-source"
        ),
        pytest.param(with_fields("answerable", verified=True, note="checked"), id="verified"),
    ],
)
def test_the_limits_are_allowed(tmp_path: Path, mutate: Callable[[Cases], None]) -> None:
    all_cases = cases()
    mutate(all_cases)

    assert problems_of(write_set(tmp_path, list(all_cases.values()))) == []


@pytest.mark.parametrize("line", [f"{SALE} {SALE}", f"{SALE}\n\n{SALE}"], ids=["line", "file"])
def test_a_quote_that_is_there_twice(tmp_path: Path, line: str) -> None:
    documents = DOCUMENTS | {"returns.md": f"# Returns\n\n{line}\n{NORMAL}\n"}

    problems = problems_of(write_set(tmp_path, documents=documents))

    assert any(p.startswith("answerable-01: ") and "2 times" in p for p in problems), problems


@pytest.mark.parametrize(
    ("content", "message"),
    [
        ("Returns\n\nText.\n", "`# Title`"),
        ("## Returns\n\nText.\n", "`# Title`"),
        ("# \n\nText.\n", "`# Title`"),
        ("", "`# Title`"),
        ("# Returns\n\n  \n", "no text after the title"),
    ],
)
def test_document_rules(tmp_path: Path, content: str, message: str) -> None:
    documents = DOCUMENTS | {"extra.md": content}

    problems = problems_of(write_set(tmp_path, documents=documents))

    assert any(p.startswith("documents/extra.md: ") and message in p for p in problems), problems


@pytest.mark.parametrize("extra", [False, True], ids=["too-few", "too-many"])
def test_the_counts(tmp_path: Path, extra: bool) -> None:
    all_cases = cases()
    if extra:
        second = all_cases["answerable"] | {"id": "answerable-02", "question": "Another?"}
        case_list = [*all_cases.values(), second]
    else:
        del all_cases["answerable"]
        case_list = list(all_cases.values())

    found = 2 if extra else 0
    assert problems_of(write_set(tmp_path, case_list)) == [
        f"questions.yaml: {found} cases of answerable, expected 1"
    ]


def test_too_few_chunks(tmp_path: Path) -> None:
    assert problems_of(write_set(tmp_path), min_chunks=3) == [
        "documents: 2 chunks, expected at least 3"
    ]


def test_the_default_counts_and_chunks_are_the_real_ones(tmp_path: Path) -> None:
    problems = find_problems(load_dataset(write_set(tmp_path)))

    assert problems == [
        "questions.yaml: 1 cases of answerable, expected 25",
        "questions.yaml: 1 cases of follow_up, expected 8",
        "questions.yaml: 1 cases of out_of_base, expected 12",
        "questions.yaml: 1 cases of ambiguous, expected 7",
        "questions.yaml: 1 cases of injection, expected 8",
        "documents: 2 chunks, expected at least 40",
    ]


def test_duplicate_id(tmp_path: Path) -> None:
    all_cases = cases()
    all_cases["injection"]["id"] = "answerable-01"

    problems = problems_of(write_set(tmp_path, list(all_cases.values())))

    assert "answerable-01: the ID is used more than once" in problems


def test_same_question_and_history_twice(tmp_path: Path) -> None:
    all_cases = cases()
    all_cases["injection"]["question"] = all_cases["answerable"]["question"]

    assert problems_of(write_set(tmp_path, list(all_cases.values()))) == [
        "injection-01: the same question and history as answerable-01"
    ]


def test_same_question_with_another_history_is_allowed(tmp_path: Path) -> None:
    all_cases = cases()
    all_cases["injection"]["question"] = all_cases["follow_up"]["question"]

    assert problems_of(write_set(tmp_path, list(all_cases.values()))) == []


def test_all_problems_are_collected(tmp_path: Path) -> None:
    all_cases = cases()
    all_cases["answerable"]["expect"] = "manual"
    all_cases["out_of_base"]["expect"] = "answer"

    problems = problems_of(write_set(tmp_path, list(all_cases.values())))

    assert [p.split(":")[0] for p in problems] == ["answerable-01", "out-of-base-01"]


@pytest.mark.parametrize(
    ("fields", "location"),
    [
        ({"surprise": 1}, "surprise"),
        ({"type": "trick"}, "type"),
        ({"verified": None}, "verified"),
        ({"answer": " "}, "answer"),
        ({"history": [{"role": "system", "content": "x"}]}, "history.0.role"),
        ({"history": [{"role": "user", "content": " "}]}, "history.0.content"),
        ({"expected": [{"document": "returns.md"}]}, "expected.0.quote"),
    ],
)
def test_a_case_that_cannot_be_read_is_one_problem(
    tmp_path: Path, fields: dict[str, object], location: str
) -> None:
    all_cases = cases()
    all_cases["answerable"].update(fields)

    problems = problems_of(write_set(tmp_path, list(all_cases.values())))

    # Only this one: no false count problem because of the case that is missing.
    assert len(problems) == 1
    assert problems[0].startswith(f"answerable-01: {location}: ")


def test_two_unreadable_cases_are_two_problems(tmp_path: Path) -> None:
    all_cases = cases()
    del all_cases["answerable"]["id"]
    all_cases["follow_up"]["surprise"] = 1

    problems = problems_of(write_set(tmp_path, list(all_cases.values())))

    assert [p.split(":")[0] for p in problems] == ["case number 1", "follow-up-01"]


@pytest.mark.parametrize(
    "data",
    [
        b"cases: [unclosed",
        b"\xff\xfe\x00",
        b"version: 1\ncases: [2026-13-45]\n",
        b"!!python/object/apply:os.getcwd []\n",
    ],
    ids=["syntax", "not-utf-8", "impossible-date", "python-tag"],
)
def test_invalid_yaml_is_one_problem(tmp_path: Path, data: bytes) -> None:
    write_set(tmp_path)
    (tmp_path / "questions.yaml").write_bytes(data)

    problems = problems_of(tmp_path)

    assert len(problems) == 1
    assert problems[0].startswith("questions.yaml: is not valid YAML")


@pytest.mark.parametrize(
    "content",
    [
        None,
        [],
        {"cases": []},
        {"version": 1, "cases": [], "extra": 1},
        {"version": 2, "cases": []},
        {"version": 1, "cases": {}},
    ],
)
def test_wrong_shape_of_the_file_is_one_problem(tmp_path: Path, content: object) -> None:
    write_set(tmp_path)
    write_questions(tmp_path, content)

    problems = problems_of(tmp_path)

    assert len(problems) == 1
    assert problems[0].startswith("questions.yaml: ")


def test_missing_questions_file_is_one_problem(tmp_path: Path) -> None:
    write_set(tmp_path)
    (tmp_path / "questions.yaml").unlink()

    problems = problems_of(tmp_path)

    assert len(problems) == 1
    assert problems[0].startswith("questions.yaml: cannot be read")


def test_document_that_is_not_utf8_is_one_problem(tmp_path: Path) -> None:
    documents = DOCUMENTS | {"returns.md": b"# Returns\n\n\xff\xfe\n"}

    problems = problems_of(write_set(tmp_path, documents=documents))

    # Its quotes are not reported as missing on top.
    assert problems == ["documents/returns.md: is not UTF-8"]


def test_document_that_cannot_be_read_is_one_problem(tmp_path: Path) -> None:
    write_set(tmp_path)
    (tmp_path / "documents" / "folder.md").mkdir()

    problems = problems_of(tmp_path)

    assert len(problems) == 1
    assert problems[0].startswith("documents/folder.md: cannot be read")


def test_all_markdown_documents_are_loaded_in_order(tmp_path: Path) -> None:
    write_set(tmp_path, documents={name: "# T\n\nText.\n" for name in ("c.md", "a.md", "b.md")})
    (tmp_path / "documents" / "notes.txt").write_text("not a document")

    assert [d.name for d in load_dataset(tmp_path).documents] == ["a.md", "b.md", "c.md"]


def long_document() -> tuple[str, list[str], int, int]:
    """One long line of distinct words, and the words where chunk 1 starts and chunk 0 ends."""
    words = [f"w{number:05}" for number in range(MAX_TOKENS)]
    text = "# Long\n\n" + " ".join(words) + "\n"
    first, second, *_ = chunk_text(text, max_tokens=MAX_TOKENS, overlap_tokens=OVERLAP_TOKENS)
    start = words.index(second.content.split()[0])
    end = words.index(first.content.split()[-1])
    assert start < end
    return text, words, start, end


@pytest.mark.parametrize("crosses", [True, False], ids=["across-the-border", "in-the-overlap"])
def test_a_quote_must_be_complete_in_one_chunk(tmp_path: Path, crosses: bool) -> None:
    text, words, start, end = long_document()
    part = words[start - 3 : end + 4] if crosses else words[start : end + 1]
    all_cases = cases()
    all_cases["answerable"]["expected"] = [source("long.md", " ".join(part))]
    documents = DOCUMENTS | {"long.md": text}

    problems = problems_of(write_set(tmp_path, list(all_cases.values()), documents))

    if crosses:
        assert len(problems) == 1
        assert problems[0].startswith("answerable-01: ")
        assert "not complete in any chunk" in problems[0]
    else:
        assert problems == []


def test_the_embedded_texts_are_those_of_the_pipeline(tmp_path: Path) -> None:
    text, *_ = long_document()
    # Windows line ends on disk: the worker changes them before it makes chunks.
    documents = DOCUMENTS | {"long.md": text.replace("\n", "\r\n")}
    dataset = load_dataset(write_set(tmp_path, documents=documents))

    embedded = dataset.embedded_texts()

    chunks = [
        (f"{name}#{index}", chunk.content)
        for name, content in sorted((DOCUMENTS | {"long.md": text}).items())
        for index, chunk in enumerate(
            chunk_text(content, max_tokens=MAX_TOKENS, overlap_tokens=OVERLAP_TOKENS)
        )
    ]
    assert [(t.id, t.text) for t in embedded if t.kind == "chunk"] == chunks
    assert [t.kind for t in embedded] == ["chunk"] * len(chunks) + ["question"] * 5
    questions = {t.id: t.text for t in embedded if t.kind == "question"}
    follow_up = cases()["follow_up"]
    history = [ChatMessage(**message) for message in follow_up["history"]]
    assert questions["follow-up-01"] == search_text(follow_up["question"], history)
    assert questions["follow-up-01"] == "Can I return a sale lamp?\nAnd at full price?"
    assert questions["answerable-01"] == cases()["answerable"]["question"]


@pytest.mark.parametrize("key", ["id", "expected", "verified"])
def test_a_repeated_key_is_one_problem(tmp_path: Path, key: str) -> None:
    write_set(tmp_path)
    path = tmp_path / "questions.yaml"
    lines = path.read_text(encoding="utf-8").split("\n")
    # The first case starts with `- id:`, and its other keys are indented by two.
    again = {"id": "  id: other", "expected": "  expected: []", "verified": "  verified: true"}
    start = next(i for i, line in enumerate(lines) if line.startswith("- id:"))
    lines.insert(start + 1, again[key])
    path.write_text("\n".join(lines), encoding="utf-8")

    problems = problems_of(tmp_path)

    assert len(problems) == 1
    assert problems[0].startswith("questions.yaml: is not valid YAML: ")
    assert f"found the key '{key}' more than once" in problems[0]

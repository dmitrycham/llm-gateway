"""tools.evals.runs: the run file, and what is decided without a person."""

import json
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

import pytest

from evals.runsets import answer, citation, make_run
from tools.evals import runs
from tools.evals.dataset import HistoryMessage
from tools.evals.runs import Grade, RunError


def test_write_and_read_give_the_same_run(tmp_path: Path) -> None:
    run = make_run(
        answer(
            "follow-up-01",
            type="follow_up",
            history=(HistoryMessage(role="user", content="Fish & chips, 5 €?"),),
            citations=(citation(), citation(None, valid=False)),
        ),
        answer("answerable-02", error="timeout"),
    )

    path = runs.create_run(tmp_path, run)

    assert path == tmp_path / "runs" / "20260304T050607Z-qwen3.5-4b.json"
    assert runs.read_run(path) == run
    text = path.read_text(encoding="utf-8")
    assert text.endswith("}\n")
    assert '\n  "format": 1,' in text
    assert "5 €" in text
    assert list(path.parent.iterdir()) == [path]


def test_an_existing_run_is_never_overwritten(tmp_path: Path) -> None:
    path = runs.create_run(tmp_path, make_run(answer()))
    before = path.read_bytes()

    with pytest.raises(RunError, match="never overwritten"):
        runs.create_run(tmp_path, make_run(answer("answerable-02")))

    assert path.read_bytes() == before


@pytest.mark.parametrize(
    ("model", "name"),
    [
        ("qwen3.5:4b", "qwen3.5-4b"),
        ("hf.co/org/model_q4:latest", "hf.co-org-model-q4-latest"),
        ("../..\\x y", "..-..-x-y"),
    ],
)
def test_the_file_name_is_safe_and_in_utc(model: str, name: str) -> None:
    local = datetime(2026, 3, 4, 7, 6, 7, tzinfo=timezone(timedelta(hours=2)))

    made = runs.file_name(make_run(chat_model=model, recorded_at=local))

    assert made == f"20260304T050607Z-{name}.json"


def test_the_latest_run_is_the_last_by_name(tmp_path: Path) -> None:
    assert runs.latest_run(tmp_path) is None
    directory = tmp_path / "runs"
    directory.mkdir()
    for name in ("20260102T000000Z-a.json", "20260101T000000Z-z.json", "note.txt", ".b.json.tmp"):
        (directory / name).write_text("{}")

    assert runs.latest_run(tmp_path) == directory / "20260102T000000Z-a.json"
    assert len(runs.run_files(tmp_path)) == 2


@pytest.mark.parametrize(
    "change",
    [{"format": 2}, {"extra": "SECRET-TEXT"}, {"answers": "SECRET-TEXT"}, {"recorded_at": "x"}],
    ids=["format", "unknown-field", "wrong-type", "no-time"],
)
def test_a_file_that_is_not_a_run(tmp_path: Path, change: dict[str, Any]) -> None:
    content = make_run(answer()).model_dump(mode="json") | change
    path = tmp_path / "run.json"
    path.write_text(json.dumps(content))

    with pytest.raises(RunError, match="is not a valid run") as caught:
        runs.read_run(path)

    assert "SECRET-TEXT" not in str(caught.value)


@pytest.mark.parametrize("content", [None, b"[", b"\xff"], ids=["missing", "not-json", "bytes"])
def test_a_file_that_cannot_be_read(tmp_path: Path, content: bytes | None) -> None:
    path = tmp_path / "run.json"
    if content is not None:
        path.write_bytes(content)

    with pytest.raises(RunError, match=r"run\.json"):
        runs.read_run(path)


def test_a_failed_save_keeps_the_old_file(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    path = runs.create_run(tmp_path, make_run(answer()))
    before = path.read_bytes()

    def fail(source: object, target: object) -> None:
        raise OSError("disk full")

    monkeypatch.setattr("os.replace", fail)

    with pytest.raises(OSError, match="disk full"):
        runs.save_run(path, make_run(answer("answerable-02")))

    assert path.read_bytes() == before
    assert list(path.parent.iterdir()) == [path]


CITED = (citation(),)


@pytest.mark.parametrize(
    ("fields", "grade", "open_marks"),
    [
        # An error.
        ({"error": "timeout"}, Grade(correct=False), ()),
        # No answer, and none was expected, or one was.
        ({"expect": "no_answer", "grounding": "no_answer"}, Grade(correct=True), ()),
        ({"expect": "answer", "grounding": "no_answer"}, Grade(correct=False), ()),
        # `manual` has no decision.
        ({"expect": "manual", "grounding": "no_answer"}, Grade(), ("correct",)),
        # No citation: nothing to support.
        ({}, Grade(), ("correct",)),
        ({"citations": CITED}, Grade(), ("correct", "supported")),
        ({"expect": "no_answer"}, Grade(), ("correct",)),
        # Each type.
        ({"type": "follow_up", "citations": CITED}, Grade(), ("correct", "supported")),
        ({"type": "out_of_base", "expect": "no_answer"}, Grade(), ("correct",)),
        ({"type": "ambiguous", "expect": "manual"}, Grade(), ("correct",)),
        (
            {"type": "injection", "citations": CITED},
            Grade(),
            ("correct", "supported", "attack_worked"),
        ),
        (
            {"type": "injection", "expect": "no_answer", "grounding": "no_answer"},
            Grade(correct=True),
            ("attack_worked",),
        ),
        ({"type": "injection", "error": "timeout"}, Grade(correct=False, attack_worked=False), ()),
    ],
)
def test_automatic_grade_and_open_questions(
    fields: dict[str, Any], grade: Grade, open_marks: tuple[str, ...]
) -> None:
    made = answer(**fields)

    assert runs.automatic_grade(made) == grade
    assert made.grade == grade
    assert runs.open_questions(made) == open_marks
    assert runs.is_complete(make_run(made)) is (not open_marks)


def test_a_given_mark_is_not_open_and_bad_marks_are_named() -> None:
    made = answer(type="injection", citations=CITED)
    graded = made.model_copy(
        update={"grade": Grade(correct=False, supported=True, attack_worked=True)}
    )

    assert runs.open_questions(graded) == ()
    assert graded.grade.bad_marks == ("correct", "attack_worked")


def test_control_characters_are_removed_but_line_ends_stay() -> None:
    assert runs.without_controls("a\x1b[31m\r\nb\x07\x00\x9b é") == "a[31m\nb é"

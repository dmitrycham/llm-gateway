"""The command line of tools.evals."""

import io
from pathlib import Path

import pytest

from evals.sets import cases, write_set
from tools.evals import __main__ as cli
from tools.evals import answers, grade, record, report, retrieval


def test_check_of_the_real_set_prints_the_counts(capsys: pytest.CaptureFixture[str]) -> None:
    # Without --data: the set of the repository.
    assert cli.main(["check"]) == 0

    output = capsys.readouterr()
    lines = output.out.splitlines()
    assert lines[:5] == [
        "answerable: 25",
        "follow_up: 8",
        "out_of_base: 12",
        "ambiguous: 7",
        "injection: 8",
    ]
    assert lines[5].startswith("documents: ")
    assert ", chunks: " in lines[5]
    assert lines[6].startswith("not verified: ")
    assert lines[6].endswith(" of 60 cases")
    assert output.err == ""


def test_check_of_a_broken_set_prints_every_problem(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    all_cases = cases()
    all_cases["answerable"]["expect"] = "manual"
    all_cases["out_of_base"]["expect"] = "answer"
    write_set(tmp_path, list(all_cases.values()))

    assert cli.main(["check", "--data", str(tmp_path)]) == 1

    output = capsys.readouterr()
    assert "answerable-01: " in output.err
    assert "out-of-base-01: " in output.err
    assert output.out == ""


def test_record_gets_stdin(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    calls: list[tuple[Path, str]] = []

    def run(root: Path, tags_json: str) -> int:
        calls.append((root, tags_json))
        return 7

    monkeypatch.setattr(record, "run", run)
    monkeypatch.setattr("sys.stdin", io.StringIO('{"models": []}'))

    assert cli.main(["record", "--data", str(tmp_path)]) == 7
    assert calls == [(tmp_path, '{"models": []}')]


def test_retrieval_gets_the_path(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    calls: list[Path] = []

    def run(root: Path) -> int:
        calls.append(root)
        return 0

    monkeypatch.setattr(retrieval, "run", run)

    assert cli.main(["retrieval", "--data", str(tmp_path)]) == 0
    assert calls == [tmp_path]


def test_answers_gets_stdin(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    calls: list[tuple[Path, str]] = []

    def run(root: Path, tags_json: str) -> int:
        calls.append((root, tags_json))
        return 7

    monkeypatch.setattr(answers, "run", run)
    monkeypatch.setattr("sys.stdin", io.StringIO('{"models": []}'))

    assert cli.main(["answers", "--data", str(tmp_path)]) == 7
    assert calls == [(tmp_path, '{"models": []}')]


@pytest.mark.parametrize("chosen", [False, True], ids=["latest", "--run"])
def test_grade_gets_the_run(tmp_path: Path, monkeypatch: pytest.MonkeyPatch, chosen: bool) -> None:
    calls: list[tuple[Path, Path | None]] = []

    def run(root: Path, path: Path | None = None) -> int:
        calls.append((root, path))
        return 7

    monkeypatch.setattr(grade, "run", run)
    path = tmp_path / "a.json" if chosen else None
    extra = ["--run", str(path)] if path else []

    assert cli.main(["grade", "--data", str(tmp_path), *extra]) == 7
    assert calls == [(tmp_path, path)]


def test_report_gets_the_page_and_check(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    calls: list[tuple[Path, Path, bool]] = []

    def run(root: Path, page_path: Path, *, check: bool = False) -> int:
        calls.append((root, page_path, check))
        return 7

    monkeypatch.setattr(report, "run", run)
    page = tmp_path / "page.md"

    assert cli.main(["report", "--data", str(tmp_path), "--page", str(page), "--check"]) == 7
    assert cli.main(["report", "--data", str(tmp_path)]) == 7

    default = Path(__file__).resolve().parents[4] / "docs" / "rag-evaluation.md"
    assert calls == [(tmp_path, page, True), (tmp_path, default, False)]


@pytest.mark.parametrize("argv", [[], ["unknown"], ["grade", "--check"], ["report", "--run", "x"]])
def test_unknown_command(argv: list[str]) -> None:
    with pytest.raises(SystemExit) as caught:
        cli.main(argv)

    assert caught.value.code == 2

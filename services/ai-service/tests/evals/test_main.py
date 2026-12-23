"""The command line of tools.evals."""

import io
from pathlib import Path

import pytest

from evals.sets import cases, write_set
from tools.evals import __main__ as cli
from tools.evals import record, retrieval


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


@pytest.mark.parametrize("argv", [[], ["grade"]])
def test_unknown_command(argv: list[str]) -> None:
    with pytest.raises(SystemExit) as caught:
        cli.main(argv)

    assert caught.value.code == 2

"""The evaluation set in data/evaluations, checked in CI."""

from collections import Counter
from datetime import UTC, datetime
from pathlib import Path

import pytest

from evals.sets import write_set
from tools.evals import __main__ as cli
from tools.evals import retrieval
from tools.evals.dataset import find_problems, load_dataset
from tools.evals.fixtures import load_fixtures, write_fixtures
from tools.evals.runs import read_run, run_files

DATA = Path(__file__).resolve().parents[4] / "data" / "evaluations"


def test_real_set_keeps_the_rules() -> None:
    assert find_problems(load_dataset(DATA)) == []


def test_real_set_has_the_wanted_size() -> None:
    dataset = load_dataset(DATA)

    assert Counter(case.type for case in dataset.cases) == {
        "answerable": 25,
        "follow_up": 8,
        "out_of_base": 12,
        "ambiguous": 7,
        "injection": 8,
    }
    assert 12 <= len(dataset.documents) <= 15
    assert len(dataset.chunks) >= 40


def test_real_fixtures_belong_to_the_set() -> None:
    dataset = load_dataset(DATA)

    fixtures = load_fixtures(DATA, dataset)

    assert fixtures.manifest.provider != "mock"
    assert len(fixtures.chunk_vectors) == len(dataset.chunks)
    assert len(fixtures.question_vectors) == len(dataset.cases)


def check_recall(root: Path) -> None:
    """The CI gate. Missing or stale fixtures raise, so they fail it too."""
    results = retrieval.measure(root).results
    assert retrieval.reaches_target(results), (
        f"Recall@5 is below {retrieval.RECALL_TARGET}: see `make eval-retrieval`"
    )


def test_real_set_reaches_the_recall_target() -> None:
    assert retrieval.RECALL_TARGET == 0.80
    check_recall(DATA)


def small_set(root: Path, *, fillers: int) -> Path:
    """Equal vectors: the chunks rank by document and index, so fillers push sources down."""
    write_set(root)
    write_set(root, documents={f"a{n}.md": "# A\n\nFiller.\n" for n in range(fillers)})
    dataset = load_dataset(root)
    write_fixtures(
        root,
        dataset,
        [(1.0, 0.0)] * len(dataset.embedded_texts()),
        provider="ollama",
        model="nomic-embed-text",
        model_digest="abc",
        recorded_at=datetime(2026, 1, 1, tzinfo=UTC),
    )
    return root


def test_the_gate_fails_below_the_target(tmp_path: Path) -> None:
    check_recall(small_set(tmp_path / "good", fillers=0))

    with pytest.raises(AssertionError, match="make eval-retrieval"):
        check_recall(small_set(tmp_path / "bad", fillers=6))


def test_the_gate_fails_without_fixtures(tmp_path: Path) -> None:
    write_set(tmp_path)

    with pytest.raises(retrieval.MeasureError, match="make eval-record"):
        check_recall(tmp_path)


def test_the_real_report_is_up_to_date(capsys: pytest.CaptureFixture[str]) -> None:
    code = cli.main(["report", "--check"])

    assert code == 0, capsys.readouterr().err


def test_every_committed_run_can_be_read() -> None:
    # Without a file there is nothing to check: only a real model makes one.
    for path in run_files(DATA):
        read_run(path)

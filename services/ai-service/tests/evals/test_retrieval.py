"""tools.evals.retrieval: ranks, Recall@k and the report, with vectors written by hand."""

import math
from datetime import UTC, datetime
from pathlib import Path

import pytest

from evals.sets import cases, write_set
from tools.evals import retrieval
from tools.evals.dataset import (
    Case,
    CaseType,
    Chunk,
    Dataset,
    Document,
    ExpectedSource,
    load_dataset,
)
from tools.evals.fixtures import Fixtures, Manifest, write_fixtures

QUESTION = (1.0, 0.0)


def at(degrees: float) -> tuple[float, float]:
    """A vector whose distance from QUESTION grows with the angle."""
    return (math.cos(math.radians(degrees)), math.sin(math.radians(degrees)))


def test_the_nearest_chunk_is_first_and_length_does_not_count() -> None:
    chunks = [Chunk("a.md", 0, "far"), Chunk("a.md", 1, "near"), Chunk("a.md", 2, "middle")]

    ranked = retrieval.rank_chunks(QUESTION, chunks, [at(90), (100.0, 0.0), at(45)])

    assert [c.text for c in ranked] == ["near", "middle", "far"]


def test_equal_distances_are_ordered_by_document_and_index() -> None:
    chunks = [Chunk("b.md", 0, "x"), Chunk("a.md", 10, "x"), Chunk("a.md", 2, "x")]

    ranked = retrieval.rank_chunks(QUESTION, chunks, [at(10)] * 3)

    assert [c.id for c in ranked] == ["a.md#2", "a.md#10", "b.md#0"]


def test_a_zero_vector_is_last() -> None:
    chunks = [Chunk("a.md", 0, "zero"), Chunk("b.md", 0, "opposite")]

    ranked = retrieval.rank_chunks(QUESTION, chunks, [(0.0, 0.0), at(180)])

    assert [c.text for c in ranked] == ["opposite", "zero"]


def test_source_rank_is_the_first_chunk_of_the_right_document_with_the_quote() -> None:
    ranked = [
        Chunk("other.md", 0, "the quote"),
        Chunk("a.md", 0, "nothing"),
        Chunk("a.md", 2, "overlap: the quote"),
        Chunk("a.md", 1, "the quote"),
    ]
    source = ExpectedSource(document="a.md", quote="the quote")

    assert retrieval.source_rank(source, ranked) == 3


def test_source_rank_of_a_quote_in_no_chunk() -> None:
    source = ExpectedSource(document="a.md", quote="absent")

    with pytest.raises(retrieval.UnknownSourceError, match=r"a\.md"):
        retrieval.source_rank(source, [Chunk("a.md", 0, "text")])


def case(case_id: str, case_type: CaseType, *quotes: str) -> Case:
    return Case(
        id=case_id,
        type=case_type,
        verified=False,
        question="q",
        expected=tuple(ExpectedSource(document="d.md", quote=q) for q in quotes),
        expect="answer",
        answer="a",
    )


def evaluated(*case_list: Case) -> tuple[Dataset, Manifest, list[retrieval.CaseResult]]:
    """Twelve chunks: ``<n>`` has the rank n for every question."""
    chunks = tuple(Chunk("d.md", n - 1, f"<{n}>") for n in range(1, 13))
    dataset = Dataset(documents=(Document("d.md", "", chunks),), cases=case_list)
    manifest = Manifest(
        format=1,
        provider="ollama",
        model="nomic-embed-text",
        model_digest="abc",
        dimensions=2,
        chunk_max_tokens=500,
        chunk_overlap_tokens=50,
        recorded_at=datetime(2026, 1, 1, tzinfo=UTC),
        embeddings_sha256="x",
        texts=(),
    )
    fixtures = Fixtures(
        manifest, tuple(at(n) for n in range(1, 13)), tuple(QUESTION for _ in case_list)
    )
    return dataset, manifest, retrieval.evaluate(dataset, fixtures)


def test_recall_is_the_share_of_sources_and_the_mean_over_cases() -> None:
    _, _, results = evaluated(
        case("answerable-01", "answerable", "<5>", "<6>"),
        case("answerable-02", "answerable", "<1>"),
        case("follow-up-01", "follow_up", "<11>"),
    )

    assert [r.ranks for r in results] == [(5, 6), (1,), (11,)]
    assert [r.recall(5) for r in results] == [0.5, 1.0, 0.0]
    # Over the 4 sources it would be 3 of 4 at 10, and not 2 of 3 cases.
    assert retrieval.mean_recall(results, 5) == pytest.approx(0.5)
    assert retrieval.mean_recall(results, 10) == pytest.approx(2 / 3)


def test_other_types_do_not_count() -> None:
    _, _, results = evaluated(
        case("out-of-base-01", "out_of_base"),
        case("ambiguous-01", "ambiguous", "<12>", "<11>"),
        case("injection-01", "injection", "<12>"),
        case("answerable-01", "answerable", "<1>"),
    )

    assert [r.case.id for r in results] == ["answerable-01"]


def test_no_case_has_no_recall() -> None:
    assert math.isnan(retrieval.mean_recall([], 5))


def test_report_has_the_groups_and_each_miss() -> None:
    dataset, manifest, results = evaluated(
        case("answerable-01", "answerable", "<5>", "<6>"),
        case("answerable-02", "answerable", "<1>"),
        case("follow-up-01", "follow_up", "<11>"),
    )

    lines = retrieval.report(dataset, manifest, results).splitlines()

    assert lines[:4] == [
        "model: ollama/nomic-embed-text, 2 dimensions",
        "digest: abc",
        "chunks: 12, at most 500 tokens, overlap 50",
        "not verified: 3 of 3 cases",
    ]
    table = {line.split()[0]: line.split()[1:] for line in lines[6:9]}
    assert table == {
        "answerable": ["2", "0.750", "1.000"],
        "follow_up": ["1", "0.000", "0.000"],
        "both": ["3", "0.500", "0.667"],
    }
    assert lines[-3:] == [
        "expected sources outside the first 5: 2",
        "  answerable-01  d.md  rank 6",
        "  follow-up-01  d.md  rank 11",
    ]
    # No document text.
    assert "<" not in "\n".join(lines)


def record_small_set(root: Path) -> None:
    """Fixtures with equal vectors: the chunks rank by document and index."""
    dataset = load_dataset(root)
    write_fixtures(
        root,
        dataset,
        [QUESTION] * len(dataset.embedded_texts()),
        provider="ollama",
        model="nomic-embed-text",
        model_digest="abc",
        recorded_at=datetime.now(UTC),
    )


@pytest.mark.parametrize(
    ("found", "verdict"),
    [(5, "reached"), (4, "reached"), (3, "not reached"), (0, "not reached")],
)
def test_the_report_says_whether_the_target_is_reached(found: int, verdict: str) -> None:
    # Of five cases: 4 found is exactly 0.80.
    case_list = [
        case(f"answerable-0{n}", "answerable", "<1>" if n < found else "<12>") for n in range(5)
    ]
    dataset, manifest, results = evaluated(*case_list)

    text = retrieval.report(dataset, manifest, results)

    assert f"target: Recall@5 of both groups at least 0.80: {verdict}" in text.splitlines()
    assert retrieval.reaches_target(results) is (verdict == "reached")


def test_no_case_does_not_reach_the_target() -> None:
    assert not retrieval.reaches_target([])


def test_run_prints_the_report(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    write_set(tmp_path)
    record_small_set(tmp_path)

    assert retrieval.run(tmp_path) == 0

    out = capsys.readouterr().out
    assert "Recall@5" in out
    assert "Recall@10" in out
    assert "Sale items" not in out


def test_a_low_recall_still_exits_0(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    write_set(tmp_path)
    # Six documents that come before returns.md when the distances are equal.
    write_set(tmp_path, documents={f"a{n}.md": "# A\n\nFiller.\n" for n in range(6)})
    record_small_set(tmp_path)

    assert retrieval.run(tmp_path) == 0

    out = capsys.readouterr().out
    assert "0.000" in out
    assert "answerable-01  returns.md  rank 8" in out


@pytest.mark.parametrize("stale", [False, True], ids=["missing", "stale"])
def test_run_without_usable_fixtures(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], stale: bool
) -> None:
    write_set(tmp_path)
    if stale:
        record_small_set(tmp_path)
        all_cases = cases()
        all_cases["answerable"]["question"] = "Changed?"
        write_set(tmp_path, list(all_cases.values()))

    assert retrieval.run(tmp_path) == 1

    output = capsys.readouterr()
    assert "make eval-record" in output.err
    assert output.out == ""


def test_run_with_a_quote_that_is_gone(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    write_set(tmp_path)
    record_small_set(tmp_path)
    all_cases = cases()
    all_cases["answerable"]["expected"][0]["quote"] = "A quote that no document has."
    # The quote is not embedded, so the fixtures are not stale.
    write_set(tmp_path, list(all_cases.values()))

    assert retrieval.run(tmp_path) == 1

    error = capsys.readouterr().err
    assert "answerable-01" in error
    assert "make eval-check" in error


def test_run_with_a_set_that_cannot_be_read(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    write_set(tmp_path)
    record_small_set(tmp_path)
    (tmp_path / "questions.yaml").write_text("[")

    assert retrieval.run(tmp_path) == 1

    error = capsys.readouterr().err
    assert "questions.yaml" in error
    assert "make eval-record" not in error

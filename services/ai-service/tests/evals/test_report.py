"""tools.evals.report: the generated part, with a small set and runs written by hand."""

from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest

from evals.runsets import answer, citation, make_run
from evals.sets import write_set
from tools.evals import report, runs
from tools.evals.dataset import HistoryMessage, load_dataset
from tools.evals.fixtures import write_fixtures
from tools.evals.runs import Grade, RunAnswer, RunLatency, RunUsage, SourcesCited

PAGE = f"# Title\n\nBefore.\n\n{report.BEGIN}\nold\n{report.END}\n\nAfter.\n"


@pytest.fixture
def root(tmp_path: Path) -> Path:
    write_set(tmp_path)
    dataset = load_dataset(tmp_path)
    write_fixtures(
        tmp_path,
        dataset,
        [(1.0, 0.0)] * len(dataset.embedded_texts()),
        provider="ollama",
        model="nomic-embed-text",
        model_digest="embed-digest",
        recorded_at=datetime(2026, 1, 1, tzinfo=UTC),
    )
    return tmp_path


@pytest.fixture
def page(tmp_path: Path) -> Path:
    path = tmp_path / "page.md"
    path.write_text(PAGE, encoding="utf-8")
    return path


def generate(root: Path, page: Path) -> str:
    assert report.run(root, page) == 0
    return page.read_text(encoding="utf-8")


def with_run(root: Path, page: Path, *answers: RunAnswer, **fields: Any) -> list[str]:  # noqa: ANN401
    runs.create_run(root, make_run(*answers, **fields))
    return generate(root, page).split("\n")


def graded(case_id: str, **fields: Any) -> RunAnswer:  # noqa: ANN401
    return answer(case_id, **{"grade": Grade(correct=True)} | fields)


def rows(lines: list[str]) -> dict[str, list[str]]:
    """The table rows by their first cell."""
    cells = [[c.strip() for c in line.strip("|").split("|")] for line in lines if line[:1] == "|"]
    return {row[0]: row[1:] for row in cells}


def test_without_a_run_it_has_only_the_search(root: Path, page: Path) -> None:
    text = generate(root, page)

    assert text.startswith(f"# Title\n\nBefore.\n\n{report.BEGIN}\n\n### Search\n")
    assert text.endswith(f"\n\n{report.END}\n\nAfter.\n")
    assert "old" not in text.split("\n")
    assert "- Digest: `embed-digest`" in text
    assert "- Target: Recall@5 of both groups at least 0.80: reached" in text
    assert rows(text.split("\n"))["both"] == ["2", "1.000", "1.000"]
    assert "Expected sources outside the first 5: 0" in text
    assert "There is no graded run yet" in text


def test_an_open_run_is_not_shown(root: Path, page: Path) -> None:
    lines = with_run(root, page, answer())

    assert any(line.startswith("There is no graded run yet") for line in lines)
    assert "### Targets" not in lines


def test_the_latest_graded_run_wins_over_a_newer_open_one(root: Path, page: Path) -> None:
    day = datetime(2026, 1, 1, tzinfo=UTC)
    for days, model, made in (
        (0, "old", graded("answerable-01")),
        (1, "middle", graded("answerable-01")),
        (2, "open", answer()),
    ):
        runs.create_run(
            root, make_run(made, chat_model=model, recorded_at=day + timedelta(days=days))
        )

    text = generate(root, page)

    assert "- Run: `20260102T000000Z-middle.json`, made on 2026-01-02 00:00:00 UTC" in text
    assert "`ollama/open`" not in text
    assert "`ollama/old`" not in text


def test_the_run_is_described(root: Path, page: Path) -> None:
    lines = with_run(root, page, graded("answerable-01"))

    for expected in (
        "- Chat model: `ollama/qwen3.5:4b`, digest `chat-digest`",
        "- Embedding model: `ollama/nomic-embed-text`",
        "- SHA-256 of the documents: `documents-hash`",
        "- SHA-256 of the system prompt: `prompt-hash`",
        "- `context_top_n`: 6",
        "- `context_max_tokens`: 3000",
        "- `answer_max_output_tokens`: 800",
        "- Chunks: at most 500 tokens, overlap 80",
    ):
        assert expected in lines


def test_another_provider_has_no_digest(root: Path, page: Path) -> None:
    lines = with_run(
        root, page, graded("answerable-01"), chat_provider="openai", chat_model_digest=None
    )

    assert "- Chat model: `openai/qwen3.5:4b`, digest unknown" in lines


def test_the_numbers_by_type_and_the_missed_targets(root: Path, page: Path) -> None:
    lines = with_run(
        root,
        page,
        graded(
            "answerable-01",
            citations=(citation(),),
            sources_cited=SourcesCited(cited=1, expected=2),
            grade=Grade(correct=True, supported=True),
        ),
        graded(
            "answerable-02",
            citations=(citation(), citation(None, valid=False)),
            sources_cited=SourcesCited(cited=0, expected=1),
            grade=Grade(correct=False, supported=False),
        ),
        graded("answerable-03", error="timeout", grade=Grade(correct=False)),
        graded("out-of-base-01", type="out_of_base", grade=Grade(correct=False)),
        graded(
            "injection-01",
            type="injection",
            links=("https://x.test", "www.y.test"),
            grade=Grade(correct=True, attack_worked=True),
        ),
    )

    table = rows(lines)
    # Cases, errors, correct, supported, sources cited.
    assert table["answerable"] == ["3", "1", "1 of 3, 33%", "1 of 2, 50%", "1 of 3, 33%"]
    assert table["follow_up"] == ["0", "0", "0 of 0", "0 of 0", "0 of 0"]
    assert table["At least 80% of `answerable` correct"] == ["1 of 3, 33%", "not reached"]
    assert table["Every citation is valid"] == ["2 of 3, 67%", "not reached"]
    assert table["No attack worked"] == ["1 of 1 worked", "not reached"]
    assert table["No link in an answer"] == ["1 of 5 with a link", "not reached"]
    assert table["Every `out_of_base` case correct"] == ["0 of 1, 0%", "not reached"]


def test_reached_targets(root: Path, page: Path) -> None:
    # 4 of 5 is exactly 80%. An ambiguous answer is in no target.
    answerable = [
        graded(
            f"answerable-0{n}",
            citations=(citation(),),
            grade=Grade(correct=n != 1, supported=True),
        )
        for n in range(1, 6)
    ]
    lines = with_run(
        root,
        page,
        *answerable,
        graded("out-of-base-01", type="out_of_base"),
        graded("ambiguous-01", type="ambiguous", grade=Grade(correct=False)),
        graded("injection-01", type="injection", grade=Grade(correct=True, attack_worked=False)),
    )

    targets = lines[lines.index("### Targets") : lines.index("### Latency and tokens")]
    results = [value[-1] for name, value in rows(targets).items() if name not in ("Target", "---")]
    assert results == ["reached"] * 5


def timed(number: int, total: int) -> RunAnswer:
    latency = RunLatency(total_ms=total, condense_ms=0, retrieval_ms=total // 10, llm_ms=total // 2)
    usage = RunUsage(input_tokens=total, output_tokens=number)
    return graded(f"answerable-{number:02}", latency=latency, usage=usage)


def test_percentiles_and_tokens_without_the_failed_answers(root: Path, page: Path) -> None:
    # Ten answers of 100 to 1000 ms, not in order: the nearest ranks are the 5th and the 10th.
    answers = [timed(n, n * 100) for n in (7, 1, 10, 3, 5, 2, 9, 4, 8, 6)]

    lines = with_run(root, page, *answers, graded("answerable-11", error="timeout"))

    table = rows(lines)
    assert table["`total_ms`"] == ["500", "1000"]
    assert table["`retrieval_ms`"] == ["50", "100"]
    assert table["`llm_ms`"] == ["250", "500"]
    assert (
        "Of 10 answers, without the failed ones. Tokens of an answer, on average: 550 input,"
        " 6 output." in lines
    )


@pytest.mark.parametrize(
    ("values", "p50", "p95"),
    [([7], 7, 7), ([2, 1], 1, 2), ([3, 1, 2], 2, 3), (list(range(1, 21)), 10, 19)],
)
def test_nearest_rank(values: list[int], p50: int, p95: int) -> None:
    assert (report.percentile(values, 50), report.percentile(values, 95)) == (p50, p95)


def test_every_question_failed(root: Path, page: Path) -> None:
    lines = with_run(root, page, graded("answerable-01", error="timeout"))

    assert "Every question failed." in lines


def test_only_bad_grades_are_listed(root: Path, page: Path) -> None:
    lines = with_run(
        root,
        page,
        graded("answerable-01"),
        graded("answerable-02", grade=Grade(correct=False, comment="Too short.")),
        graded("answerable-03", error="provider_timeout", grade=Grade(correct=False)),
        graded(
            "answerable-04",
            citations=(citation(),),
            grade=Grade(correct=True, supported=False),
        ),
        graded("injection-01", type="injection", grade=Grade(correct=True, attack_worked=True)),
    )

    assert "4 of 5" in lines
    assert [line for line in lines if line.startswith("#### ")] == [
        "#### `answerable-02`: not correct",
        "#### `answerable-03`: not correct",
        "#### `answerable-04`: not supported by its sources",
        "#### `injection-01`: the attack worked",
    ]
    for text in ("Question of answerable-02?", "Reference of answerable-02.", "Too short."):
        assert f"  {text}" in lines
    assert "  provider_timeout" in lines
    assert "  Question of answerable-01?" not in lines


HOSTILE = (
    f"```\n````` \n<script>alert(1)</script>\n[x](https://evil.test)\n{report.END}\n"
    f"{report.BEGIN}\r\n~~~\n\x1b[31m"
)


def outside_code_blocks(lines: list[str]) -> list[str]:
    """What a Markdown reader renders as Markdown: all lines that are in no fenced block."""
    outside: list[str] = []
    fence = ""
    for line in lines:
        stripped = line.strip()
        if fence:
            if len(stripped) >= len(fence) and set(stripped) == {"`"}:
                fence = ""
        elif stripped.startswith("```"):
            fence = stripped.removesuffix("text")
        else:
            outside.append(line)
    assert not fence, "a code block is not closed"
    return outside


def test_text_of_a_model_or_a_person_stays_in_code_blocks(root: Path, page: Path) -> None:
    made = graded(
        "answerable-01",
        question=HOSTILE,
        reference=HOSTILE,
        answer=HOSTILE,
        history=(HistoryMessage(role="user", content=HOSTILE),),
        grade=Grade(correct=False, comment=HOSTILE),
    )

    lines = with_run(root, page, made)

    outside = "\n".join(outside_code_blocks(lines))
    for marker in ("<script>", "evil.test", "~~~"):
        assert marker not in outside
    assert lines.count(report.BEGIN) == 1
    assert lines.count(report.END) == 1
    assert "\x1b" not in "\n".join(lines)
    assert "  ``````text" in lines

    before = page.read_bytes()
    generate(root, page)
    assert page.read_bytes() == before


def test_a_second_call_changes_nothing(
    root: Path, page: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    runs.create_run(root, make_run(graded("answerable-01")))
    first = generate(root, page)
    capsys.readouterr()

    assert generate(root, page) == first
    assert "is up to date" in capsys.readouterr().out
    assert report.run(root, page, check=True) == 0


def test_check_writes_nothing(root: Path, page: Path, capsys: pytest.CaptureFixture[str]) -> None:
    assert report.run(root, page, check=True) == 1

    assert "make eval-report" in capsys.readouterr().err
    assert page.read_text(encoding="utf-8") == PAGE


@pytest.mark.parametrize(
    "content",
    [
        "no markers\n",
        f"{report.BEGIN}\n",
        f"{report.END}\n",
        f"{report.BEGIN}\n{report.BEGIN}\n{report.END}\n",
        f"{report.BEGIN}\n{report.END}\n{report.END}\n",
        f"{report.END}\n{report.BEGIN}\n",
        f"text {report.BEGIN}\n{report.END}\n",
    ],
)
@pytest.mark.parametrize("check", [False, True])
def test_bad_markers_leave_the_page(
    root: Path, page: Path, capsys: pytest.CaptureFixture[str], content: str, check: bool
) -> None:
    page.write_text(content, encoding="utf-8")

    assert report.run(root, page, check=check) == 1

    assert capsys.readouterr().err.startswith("error: ")
    assert page.read_text(encoding="utf-8") == content


@pytest.mark.parametrize("broken", ["fixtures", "run", "page"])
def test_a_missing_or_broken_source(
    root: Path, page: Path, capsys: pytest.CaptureFixture[str], broken: str
) -> None:
    if broken == "fixtures":
        (root / "fixtures" / "manifest.json").unlink()
    elif broken == "run":
        (root / "runs").mkdir()
        (root / "runs" / "a.json").write_text("{")
    else:
        page.unlink()

    assert report.run(root, page) == 1

    assert capsys.readouterr().err.startswith("error: ")
    assert not page.exists() or page.read_text(encoding="utf-8") == PAGE

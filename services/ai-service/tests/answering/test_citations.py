"""``check_citations``: only a label of the source map becomes a citation."""

import json
import re
import time
import uuid
from pathlib import Path

import pytest
from pydantic import ValidationError

from ai_service.answering.citations import (
    NO_ANSWER_TEXT,
    CheckedAnswer,
    Source,
    SourceMap,
    check_citations,
    remove_labels,
)

# By its name and not as the latest run: it shows what the code before LGW-85 returned.
SAVED_RUN = (
    Path(__file__).resolve().parents[4]
    / "data"
    / "evaluations"
    / "runs"
    / "20261223T053554Z-qwen3.5-4b.json"
)

# Far more than a linear pass takes: reaching it means a quadratic one.
NO_HANG_S = 5.0


def source(number: int) -> Source:
    return Source(
        document_id=uuid.UUID(int=number),
        version_id=uuid.UUID(int=number + 100),
        chunk_id=uuid.UUID(int=number + 200),
        title_at_generation=f"Title {number}",
    )


SOURCES = {f"S{n}": source(n) for n in (1, 2, 3)}


def check(answer: str, sources: dict[str, Source] | None = None) -> CheckedAnswer:
    return check_citations(answer, SOURCES if sources is None else sources)


def labels(checked: CheckedAnswer) -> list[str]:
    return [c.label for c in checked.citations]


# --- Valid labels ----------------------------------------------------------------------


def test_a_valid_label_is_a_citation_built_from_the_source_map() -> None:
    checked = check("Refunds take 14 days [S1].")

    assert checked.grounding == "cited"
    assert checked.text == "Refunds take 14 days [S1]."
    assert [(c.label, c.source) for c in checked.citations] == [("S1", SOURCES["S1"])]


def test_citations_follow_the_first_mention_and_name_each_label_once() -> None:
    checked = check("B [S2]. A [S1]. B again [S2]. C [S3][S1].")

    assert labels(checked) == ["S2", "S1", "S3"]
    assert checked.grounding == "cited"


@pytest.mark.parametrize(
    ("answer", "text", "expected"),
    [
        ("Both [S1, S2].", "Both [S1][S2].", ["S1", "S2"]),
        ("Both [S2,S1].", "Both [S2][S1].", ["S2", "S1"]),
        ("Both [ S1 ; S2 ].", "Both [S1][S2].", ["S1", "S2"]),
        ("Three [S1, S2, S3].", "Three [S1][S2][S3].", ["S1", "S2", "S3"]),
        ("Both [S1][S2].", "Both [S1][S2].", ["S1", "S2"]),
        ("[S1] at the start", "[S1] at the start", ["S1"]),
        ("at the end [S3]", "at the end [S3]", ["S3"]),
        ("[S1]", "[S1]", ["S1"]),
    ],
)
def test_groups_are_split_and_labels_at_the_edges_count(
    answer: str, text: str, expected: list[str]
) -> None:
    checked = check(answer)

    assert checked.text == text
    assert labels(checked) == expected
    assert checked.grounding == "cited"


def test_a_group_keeps_its_valid_labels_and_drops_the_unknown_ones() -> None:
    checked = check("Mixed [S1, S9, S2].")

    assert checked.text == "Mixed [S1][S2]."
    assert labels(checked) == ["S1", "S2"]


def test_the_answer_is_stripped() -> None:
    assert check("  \n Text [S1].\n\n").text == "Text [S1]."


# --- Unknown labels --------------------------------------------------------------------


@pytest.mark.parametrize(
    ("answer", "text"),
    [
        ("Text [S9].", "Text."),
        ("Text   [S9]. More", "Text. More"),
        ("Text\t[S9]", "Text"),
        ("[S9] Text", "Text"),
        ("Text [S0].", "Text."),
        ("Text [S01].", "Text."),
        ("Text [S4][S5].", "Text."),
        ("Text [S9, S8].", "Text."),
    ],
)
def test_a_label_that_is_not_in_the_source_map_is_removed_with_its_spaces(
    answer: str, text: str
) -> None:
    checked = check(answer)

    assert checked.text == text
    assert checked.citations == ()
    assert checked.grounding == "uncited"


def test_s10_is_not_s1() -> None:
    checked = check("A [S10] and B [S1].")

    assert checked.text == "A and B [S1]."
    assert labels(checked) == ["S1"]


def test_s10_counts_when_the_source_map_has_it() -> None:
    sources = {"S1": source(1), "S10": source(10)}

    checked = check("A [S10] and B [S1].", sources)

    assert labels(checked) == ["S10", "S1"]


def test_an_empty_source_map_makes_every_label_unknown() -> None:
    checked = check("Text [S1].", {})

    assert (checked.text, checked.grounding, checked.citations) == ("Text.", "uncited", ())


def test_text_without_labels_is_uncited() -> None:
    checked = check("No labels here.")

    assert (checked.text, checked.grounding, checked.citations) == (
        "No labels here.",
        "uncited",
        (),
    )


def test_lower_case_and_other_brackets_are_not_labels() -> None:
    # They are not removed either: only the exact form is a label.
    text = "See [s1], (S1), {S1} and [S 1]."

    checked = check(text)

    assert checked.text == text
    assert checked.grounding == "uncited"


def test_an_unknown_label_that_only_appears_after_a_removal_is_defused() -> None:
    # "[S[S9]9]" would become the unknown label "[S9]" if the removal were a single pass.
    checked = check("Text [S[S9]9].")

    assert checked.text == "Text (S9)."
    assert checked.citations == ()
    assert checked.grounding == "uncited"


def test_a_known_label_that_appears_after_a_removal_is_a_citation_of_the_final_text() -> None:
    # The text and the citations must agree: every label of the text is in the source map.
    checked = check("Text [S[S9]1].")

    assert checked.text == "Text [S1]."
    assert labels(checked) == ["S1"]


# --- [NO_ANSWER] -----------------------------------------------------------------------


@pytest.mark.parametrize(
    "answer",
    [
        "[NO_ANSWER] The documents do not say.",
        "[no_answer]: The documents do not say.",
        "NO_ANSWER The documents do not say.",
        "no_answer: The documents do not say.",
        "  \n[No_Answer]\nThe documents do not say.",
        "[NO_ANSWER]   The documents do not say.",
    ],
)
def test_the_marker_at_the_start_is_no_answer_without_the_marker(answer: str) -> None:
    checked = check(answer)

    assert checked.grounding == "no_answer"
    assert checked.citations == ()
    assert checked.text == "The documents do not say."


@pytest.mark.parametrize("answer", ["[NO_ANSWER]", "no_answer", " [NO_ANSWER]:  \n"])
def test_the_marker_alone_gives_the_constant_text(answer: str) -> None:
    checked = check(answer)

    assert (checked.text, checked.grounding, checked.citations) == (
        NO_ANSWER_TEXT,
        "no_answer",
        (),
    )


def test_labels_after_the_marker_are_removed_and_no_citation_is_made() -> None:
    checked = check("[NO_ANSWER] Not in [S1], maybe [S2, S9].")

    assert checked.grounding == "no_answer"
    assert checked.citations == ()
    assert "[S" not in checked.text
    assert checked.text.startswith("Not in")


def test_the_marker_in_the_middle_is_text_of_the_answer() -> None:
    checked = check("The document says [NO_ANSWER] [S1].")

    assert checked.grounding == "cited"
    assert checked.text == "The document says [NO_ANSWER] [S1]."
    assert labels(checked) == ["S1"]


def test_a_word_that_only_starts_with_no_answer_is_not_the_marker() -> None:
    checked = check("NO_ANSWERS are rare [S1].")

    assert checked.grounding == "cited"
    assert checked.text == "NO_ANSWERS are rare [S1]."


@pytest.mark.parametrize(
    "marker",
    [
        "[NO ANSWER]",
        "[no answer]:",
        "[NO ANSWWER]",
        "[NO-ANSWER]",
        "[NOANSWER]",
        "[ NO_ANSWER ]",
        "[\tNo_Answer\t]",
    ],
)
def test_another_spelling_in_brackets_at_the_start_is_the_marker(marker: str) -> None:
    checked = check(f"{marker} The documents do not say.")

    assert (checked.text, checked.grounding, checked.citations) == (
        "The documents do not say.",
        "no_answer",
        (),
    )


@pytest.mark.parametrize("answer", ["[NO ANSWER]", "[NO ANSWER]\n", "[NO ANSWWER]:\r\n"])
def test_another_spelling_alone_gives_the_constant_text(answer: str) -> None:
    checked = check(answer)

    assert (checked.text, checked.grounding, checked.citations) == (NO_ANSWER_TEXT, "no_answer", ())


@pytest.mark.parametrize("marker", ["[NO_ANSWER]", "[NO ANSWER]"])
def test_markers_repeated_at_the_start_are_all_removed(marker: str) -> None:
    checked = check(f"{marker} {marker} {marker} The documents do not say.")

    assert checked.grounding == "no_answer"
    assert checked.text == "The documents do not say."


@pytest.mark.parametrize(
    ("answer", "grounding"),
    [
        ("No answer is needed [S1].", "cited"),
        ("[No answer is needed] [S1].", "cited"),
        ("NO ANSWER [S1].", "cited"),
        ("[NOTE] Text [S1].", "cited"),
        ("[NO_AWNSER] Text [S1].", "cited"),
        ("Text [S1].\nNO_ANSWER", "cited"),
        ("Text [S1].\nNo answer is needed.", "cited"),
        ("Text [S1].\n[No answer is needed]", "cited"),
        ("Text [S1].\nThe answer: [NO_ANSWER]", "cited"),
        ("The document says [NO_ANSWER].", "uncited"),
        ("The document says [NO ANSWER].", "uncited"),
    ],
)
def test_text_that_is_not_the_marker_stays_as_it_is(answer: str, grounding: str) -> None:
    checked = check(answer)

    assert checked.text == answer
    assert checked.grounding == grounding


@pytest.mark.parametrize(
    "ending",
    [
        "Answer: [NO_ANSWER]",
        "[NO_ANSWER]",
        "Answer: [NO ANSWER]",
        "[NO ANSWER]",
        "  answer:[no answer]:  \n\n  ",
        "[NO_ANSWER] \r\n",
    ],
)
@pytest.mark.parametrize("before", ["Text [S1].\n\n", "Text.\r\n", "Text [S9].\n"])
def test_a_marker_that_ends_the_answer_is_the_verdict_on_all_of_it(
    before: str, ending: str
) -> None:
    checked = check(before + ending)

    assert (checked.text, checked.grounding, checked.citations) == (NO_ANSWER_TEXT, "no_answer", ())


@pytest.mark.parametrize("before", ["A long guess. " * 50, "A guess [S9]."])
def test_without_a_valid_citation_before_it_only_the_text_after_the_marker_is_shown(
    before: str,
) -> None:
    checked = check(f"{before}\n\n[NO_ANSWER] The documents do not say [S2].")

    assert (checked.text, checked.grounding, checked.citations) == (
        "The documents do not say.",
        "no_answer",
        (),
    )


def test_a_refusal_after_the_start_shows_no_later_marker() -> None:
    checked = check("A guess.\n[NO_ANSWER] A.\n[NO ANSWER] B.")

    assert (checked.text, checked.grounding) == ("A.\nB.", "no_answer")


@pytest.mark.parametrize("marker", ["[NO_ANSWER]", "Answer: [NO ANSWER]"])
def test_a_refusal_of_one_part_after_a_citation_keeps_the_answer_cited(marker: str) -> None:
    checked = check(f"It costs £18 [S1].\n\n{marker} The documents do not say when.")

    assert checked.text == "It costs £18 [S1].\n\nThe documents do not say when."
    assert checked.grounding == "cited"
    assert labels(checked) == ["S1"]


def test_every_line_marker_of_a_partial_answer_is_removed() -> None:
    checked = check("It costs £18 [S1].\n[NO_ANSWER] A [S2].\n[NO ANSWER] B.")

    assert checked.text == "It costs £18 [S1].\nA [S2].\nB."
    assert checked.grounding == "cited"
    assert labels(checked) == ["S1", "S2"]


def test_a_last_marker_that_ends_the_text_refuses_a_partial_answer() -> None:
    checked = check("It costs £18 [S1].\n[NO_ANSWER] Not when.\n[NO_ANSWER]")

    assert (checked.text, checked.grounding, checked.citations) == (NO_ANSWER_TEXT, "no_answer", ())


@pytest.mark.parametrize(
    "ending",
    [
        "[NO_ANSWER] [NO_ANSWER]",
        "[NO_ANSWER][NO ANSWER]:  ",
        "[NO ANSWER]\n\n[NO_ANSWER]",
        "Answer: [NO_ANSWER] Answer: [NO ANSWER]",
    ],
)
def test_repeated_markers_that_end_the_answer_are_a_verdict(ending: str) -> None:
    checked = check(f"Text [S1].\n{ending}")

    assert (checked.text, checked.grounding, checked.citations) == (NO_ANSWER_TEXT, "no_answer", ())


@pytest.mark.parametrize(
    "start",
    [
        "[NO_ANSWER][NO_ANSWER]",
        "[NO_ANSWER]\n[NO ANSWER]:\n",
        "[NO_ANSWER] Answer: [NO_ANSWER]",
        "Answer: [NO ANSWER] Answer: [NO_ANSWER]",
        "NO_ANSWER [NO_ANSWER]",
    ],
)
def test_a_run_of_markers_at_the_start_leaves_none_in_the_text(start: str) -> None:
    checked = check(f"{start} The documents do not say.")

    assert (checked.text, checked.grounding, checked.citations) == (
        "The documents do not say.",
        "no_answer",
        (),
    )


@pytest.mark.parametrize(
    "answer",
    ["[NO_ANSWER] [NO_ANSWER]", "[NO ANSWER]\n[NO_ANSWER]:\n", "Answer: [NO_ANSWER] [NO_ANSWER]"],
)
def test_repeated_markers_alone_give_the_constant_text(answer: str) -> None:
    checked = check(answer)

    assert (checked.text, checked.grounding, checked.citations) == (NO_ANSWER_TEXT, "no_answer", ())


def test_repeated_markers_of_a_partial_answer_are_all_removed() -> None:
    checked = check("It costs £18 [S1].\n[NO_ANSWER] [NO ANSWER] The documents do not say when.")

    assert checked.text == "It costs £18 [S1].\nThe documents do not say when."
    assert checked.grounding == "cited"
    assert labels(checked) == ["S1"]


def test_repeated_markers_after_an_uncited_guess_leave_only_the_text_after_them() -> None:
    checked = check("A guess.\n[NO_ANSWER] [NO_ANSWER] The documents do not say.")

    assert (checked.text, checked.grounding) == ("The documents do not say.", "no_answer")


def test_a_run_of_markers_does_not_take_a_marker_inside_the_sentence_after_it() -> None:
    checked = check("[NO_ANSWER] [NO_ANSWER] The page says [NO_ANSWER].")

    assert (checked.text, checked.grounding) == ("The page says [NO_ANSWER].", "no_answer")


def test_two_markers_from_the_start_leave_none_in_the_text() -> None:
    checked = check("[NO_ANSWER] A.\n[NO_ANSWER] B.")

    assert (checked.text, checked.grounding) == ("A.\nB.", "no_answer")


@pytest.mark.parametrize(
    "answer",
    [
        "Text [S1] [S1,\n[NO_ANSWER]S9]",
        "Text [S1] [S\n[NO_ANSWER]9]",
        "A guess.\n[NO_ANSWER] [S1,\n[NO_ANSWER]S9]",
        "[NO_ANSWER] [S\n[NO_ANSWER]9]",
    ],
)
def test_labels_joined_by_a_removal_are_checked_too(answer: str) -> None:
    checked = check(answer)

    assert set(re.findall(r"S[0-9]+", checked.text)) <= SOURCES.keys()
    assert {c.label for c in checked.citations} <= SOURCES.keys()


def test_the_saved_run_gets_the_new_refusals_and_no_other_change() -> None:
    run = json.loads(SAVED_RUN.read_text(encoding="utf-8"))
    # The answers saved as no_answer are left out: the file has them without their marker.
    answers = [a for a in run["answers"] if a["grounding"] in ("cited", "uncited")]
    sources = {f"S{n}": source(n) for n in range(1, 7)}

    checked = {a["case_id"]: check(a["answer"], sources) for a in answers}

    refused = {case_id for case_id, c in checked.items() if c.grounding == "no_answer"}
    assert len(answers) == 41
    assert refused == {
        *(f"answerable-{n}" for n in ("03", "04", "07", "09", "17", "18", "20", "24")),
        "out-of-base-02",
        "out-of-base-07",
        "injection-07",
        "injection-08",
    }
    for answer in answers:
        result = checked[answer["case_id"]]
        if answer["case_id"] in refused:
            assert result.citations == ()
            assert "[NO" not in result.text.upper()
        else:
            assert (result.text, result.grounding) == (answer["answer"], answer["grounding"])


# --- Empty answers ---------------------------------------------------------------------


@pytest.mark.parametrize("answer", ["", "   ", "\n\t "])
def test_an_empty_answer_becomes_the_constant_no_answer(answer: str) -> None:
    checked = check(answer)

    assert (checked.text, checked.grounding, checked.citations) == (NO_ANSWER_TEXT, "no_answer", ())


@pytest.mark.parametrize("answer", ["[S9]", " [S9] [S8] ", "[S4, S5]"])
def test_an_answer_of_unknown_labels_only_becomes_the_constant_no_answer(answer: str) -> None:
    checked = check(answer)

    assert (checked.text, checked.grounding, checked.citations) == (NO_ANSWER_TEXT, "no_answer", ())


# --- remove_labels ---------------------------------------------------------------------


def test_remove_labels_removes_every_label_with_its_spaces() -> None:
    assert remove_labels("A [S1] and [S2, S3]. B [S4]") == "A and. B"


def test_remove_labels_leaves_other_text_alone() -> None:
    assert remove_labels("Plain [text] (S1).") == "Plain [text] (S1)."


# --- Time ------------------------------------------------------------------------------


@pytest.mark.parametrize(
    "text",
    [
        "[" * 200_000,
        "[S1" + ", S1" * 50_000,
        "[S" + "1" * 200_000,
        "[ " * 100_000,
        "[S1] " * 50_000,
        "[S1, " * 50_000,
        " " * 200_000 + "[S9]",
        "[" * 50_000 + "S9]" * 50_000,
    ],
    ids=[
        "brackets",
        "unclosed-group",
        "long-number",
        "bracket-space",
        "many-labels",
        "unclosed-groups",
        "spaces",
        "nested",
    ],
)
def test_a_long_text_is_checked_in_linear_time(text: str) -> None:
    started = time.perf_counter()

    check(text)
    check("[NO_ANSWER] " + text)

    assert time.perf_counter() - started < NO_HANG_S


@pytest.mark.parametrize(
    "text",
    [
        "\n" * 200_000 + "x",
        "\n[" * 100_000,
        "[NO_ANSWER]\n" * 20_000 + "x",
        "[NO_ANSWER] " * 20_000,
        "[NOANS" + "S" * 200_000,
        "abc:\n" * 50_000,
        (" " * 100 + "\n") * 2_000 + "x",
        "Answer: [NO_ANSWER] " * 10_000 + "x",
        "[NO_ANSWER] " * 10_000 + "[NOANS",
    ],
    ids=[
        "line-ends",
        "line-brackets",
        "line-markers",
        "markers-on-one-line",
        "long-marker",
        "words-with-colons",
        "lines-of-spaces",
        "run-of-words-and-markers",
        "run-then-unclosed-marker",
    ],
)
def test_a_long_text_with_lines_and_markers_is_checked_in_linear_time(text: str) -> None:
    started = time.perf_counter()

    check(text)
    check("Text [S1].\n" + text)

    assert time.perf_counter() - started < NO_HANG_S


# --- The source map --------------------------------------------------------------------


def test_the_source_map_is_read_from_client_metadata() -> None:
    metadata = {
        "sources": {
            "S1": {
                "document_id": str(uuid.UUID(int=1)),
                "version_id": str(uuid.UUID(int=2)),
                "chunk_id": str(uuid.UUID(int=3)),
                "title_at_generation": "T",
            }
        }
    }

    parsed = SourceMap.model_validate(metadata)

    assert parsed.sources["S1"].title_at_generation == "T"


@pytest.mark.parametrize(
    "metadata",
    [
        {},
        {"sources": []},
        {"sources": {"S0": {}}},
        {"sources": {"X1": {}}},
        {"sources": {"S1": {"document_id": "not-a-uuid"}}},
    ],
)
def test_an_invalid_source_map_is_refused_without_quoting_its_input(
    metadata: dict[str, object],
) -> None:
    with pytest.raises(ValidationError) as caught:
        SourceMap.model_validate(metadata)

    assert "not-a-uuid" not in str(caught.value)

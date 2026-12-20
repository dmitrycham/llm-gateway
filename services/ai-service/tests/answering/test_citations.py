"""``check_citations``: only a label of the source map becomes a citation."""

import time
import uuid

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

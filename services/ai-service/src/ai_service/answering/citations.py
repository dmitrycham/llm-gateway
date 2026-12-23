"""Checks the citations of a model's answer (FR-04). Pure, with no I/O.

Only a label of the source map can become a citation, and the answer keeps no other label.
Every step is linear in the length of the text: a document can make the model write anything.
"""

import re
import uuid
from collections.abc import Collection, Mapping
from dataclasses import dataclass, field
from typing import Annotated, Final, Literal

from pydantic import BaseModel, ConfigDict, Field

NO_ANSWER_MARKER: Final = "[NO_ANSWER]"
NO_ANSWER_TEXT: Final = "I could not find this in the available documents."

# One label, [S1], or a group, [S1, S2], which models often write. The quantifiers are
# possessive (*+, ++): without backtracking, a long unclosed group is read only once.
LABELS_PATTERN: Final = r"\[\s*+(S[0-9]++(?:\s*+[,;]\s*+S[0-9]++)*+)\s*+\]"

_LABELS: Final = re.compile(LABELS_PATTERN)
_LABEL: Final = re.compile(r"S[0-9]+")
# Models also write the marker as [NO ANSWER] or [NO ANSWWER]. The brackets show that it is a
# marker, so the spelling in them is loose. Without them only NO_ANSWER at the start of the answer
# counts: "No answer is needed" is normal text.
_MARKER: Final = r"\[[ \t]*+NO[ _-]?+ANS[A-Z]*+[ \t]*+\]"
_REFUSAL: Final = re.compile(rf"(?:{_MARKER}|NO_ANSWER\b)[\s:]*+", re.IGNORECASE)
# After the start, a marker must begin a line, where one word with a colon may stand before it
# ("Answer:"). Inside a sentence it can be the text of a document. Markers that follow each other
# are one match: otherwise the second one would count as the text after the first.
_LINE_MARKER: Final = re.compile(
    rf"^(?:[ \t]*+(?:[^\W\d_]{{1,20}}+:[ \t]*+)?{_MARKER}[\s:]*+)++",
    re.IGNORECASE | re.MULTILINE,
)

type Grounding = Literal["cited", "uncited", "no_answer"]
type Label = Annotated[str, Field(pattern=r"^S[1-9][0-9]*$")]


class Source(BaseModel):
    """What a label stood for when the answer was generated."""

    model_config = ConfigDict(frozen=True, hide_input_in_errors=True)

    document_id: uuid.UUID
    version_id: uuid.UUID
    chunk_id: uuid.UUID
    title_at_generation: str = Field(repr=False)


class SourceMap(BaseModel):
    """The ``client_metadata`` of a generation: the gateway stores it with the answer."""

    model_config = ConfigDict(frozen=True, hide_input_in_errors=True)

    sources: dict[Label, Source]


@dataclass(frozen=True, slots=True)
class Citation:
    label: str
    source: Source


@dataclass(frozen=True, slots=True)
class CheckedAnswer:
    text: str = field(repr=False)
    grounding: Grounding
    citations: tuple[Citation, ...]


def check_citations(answer: str, sources: Mapping[str, Source]) -> CheckedAnswer:
    """Keep the labels that are in ``sources``, and build the citations from them."""
    text = answer.strip()
    if marker := _REFUSAL.match(text):
        return _refusal(text[marker.end() :])
    if markers := list(_LINE_MARKER.finditer(text)):
        # With nothing after it, a marker is the verdict on the whole answer: the model says that
        # it has no answer, so the text before it is not shown, even with citations.
        if markers[-1].end() == len(text):
            return _refusal("")
        # With text after it, a marker can be about one part of the question. A valid citation
        # before it shows that another part has an answer.
        if not _LABELS.search(_keep_labels(text[: markers[0].start()], sources.keys())):
            return _refusal(text[markers[0].end() :])
        # Before the labels are checked: removing a marker can join the text around it to a label.
        text = _LINE_MARKER.sub("", text)
    text = _keep_labels(text, sources.keys()).strip()
    if not text:
        return _refusal("")
    # A dict and not a set: it keeps the order of the first mention.
    labels = dict.fromkeys(
        label for group in _LABELS.finditer(text) for label in _LABEL.findall(group[1])
    )
    citations = tuple(Citation(label, sources[label]) for label in labels)
    return CheckedAnswer(text, "cited" if citations else "uncited", citations)


def _refusal(text: str) -> CheckedAnswer:
    """A refusal that shows ``text`` without its markers and labels."""
    text = remove_labels(_LINE_MARKER.sub("", text)).strip()
    return CheckedAnswer(text or NO_ANSWER_TEXT, "no_answer", ())


def remove_labels(text: str) -> str:
    return _keep_labels(text, ())


def _keep_labels(text: str, known: Collection[str]) -> str:
    """Split the groups, and remove every label that is not ``known``."""
    parts: list[str] = []
    end = 0
    for group in _LABELS.finditer(text):
        before = text[end : group.start()]
        kept = [f"[{label}]" for label in _LABEL.findall(group[1]) if label in known]
        # With the spaces before it: "text [S9]." becomes "text." and not "text .".
        parts.append(before if kept else before.rstrip(" \t"))
        parts += kept
        end = group.end()
    parts.append(text[end:])

    def defuse(group: re.Match[str]) -> str:
        labels = _LABEL.findall(group[1])
        return "".join(f"[{label}]" if label in known else f"({label})" for label in labels)

    # Removing a label can join the text around it to a new one: "[S[S9]8]" becomes "[S8]".
    # One more pass is enough, because it removes nothing.
    return _LABELS.sub(defuse, "".join(parts))

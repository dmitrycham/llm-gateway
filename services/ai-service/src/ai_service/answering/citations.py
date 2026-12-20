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
# Models also write the marker without its brackets or in lower case. Only at the start of the
# answer: elsewhere it can be the text of a document.
_NO_ANSWER: Final = re.compile(r"(?:\[NO_ANSWER\]|NO_ANSWER\b)[\s:]*", re.IGNORECASE)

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
    if marker := _NO_ANSWER.match(text):
        text = remove_labels(text[marker.end() :]).strip()
        return CheckedAnswer(text or NO_ANSWER_TEXT, "no_answer", ())
    text = _keep_labels(text, sources.keys()).strip()
    if not text:
        return CheckedAnswer(NO_ANSWER_TEXT, "no_answer", ())
    # A dict and not a set: it keeps the order of the first mention.
    labels = dict.fromkeys(
        label for group in _LABELS.finditer(text) for label in _LABEL.findall(group[1])
    )
    citations = tuple(Citation(label, sources[label]) for label in labels)
    return CheckedAnswer(text, "cited" if citations else "uncited", citations)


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

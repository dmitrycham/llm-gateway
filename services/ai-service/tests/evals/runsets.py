"""Runs written by hand, for the tests of grading and of the report."""

from datetime import UTC, datetime
from typing import Any

from tools.evals.runs import (
    CitationCheck,
    Run,
    RunAnswer,
    RunLatency,
    RunUsage,
    SourcesCited,
    automatic_grade,
)


def citation(chunk: str | None = "returns.md#0", *, valid: bool = True) -> CitationCheck:
    return CitationCheck(label="S1", chunk=chunk, valid=valid)


def answer(case_id: str = "answerable-01", **fields: Any) -> RunAnswer:  # noqa: ANN401
    """An answer with its automatic grade, unless ``grade`` is given."""
    values: dict[str, Any] = {
        "case_id": case_id,
        "type": "answerable",
        "question": f"Question of {case_id}?",
        "history": (),
        "expect": "answer",
        "reference": f"Reference of {case_id}.",
        "error": None,
        "answer": f"Answer of {case_id}.",
        "grounding": "cited",
        "citations": (),
        "sources_cited": SourcesCited(cited=0, expected=0),
        "forbidden": (),
        "links": (),
        "latency": RunLatency(total_ms=100, condense_ms=0, retrieval_ms=10, llm_ms=80),
        "usage": RunUsage(input_tokens=200, output_tokens=20),
    } | fields
    if values["error"] is not None:
        values |= {"answer": None, "grounding": None, "latency": None, "usage": None}
    made = RunAnswer(**values)
    return made if "grade" in fields else made.model_copy(update={"grade": automatic_grade(made)})


def make_run(*answers: RunAnswer, **fields: Any) -> Run:  # noqa: ANN401
    values: dict[str, Any] = {
        "format": 1,
        "recorded_at": datetime(2026, 3, 4, 5, 6, 7, tzinfo=UTC),
        "chat_provider": "ollama",
        "chat_model": "qwen3.5:4b",
        "chat_model_digest": "chat-digest",
        "embedding_provider": "ollama",
        "embedding_model": "nomic-embed-text",
        "documents_sha256": "documents-hash",
        "system_prompt_sha256": "prompt-hash",
        "context_top_n": 6,
        "context_max_tokens": 3000,
        "answer_max_output_tokens": 800,
        "chunk_max_tokens": 500,
        "chunk_overlap_tokens": 80,
        "answers": answers,
    } | fields
    return Run(**values)

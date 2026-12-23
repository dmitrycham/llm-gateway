"""Command line of the evaluation set (the ``eval-*`` targets of the Makefile).

Usage::

    python -m tools.evals {check,record,retrieval,answers} [--data PATH]
    python -m tools.evals grade [--data PATH] [--run PATH]
    python -m tools.evals report [--data PATH] [--page PATH] [--check]
"""

import argparse
import sys
from collections import Counter
from pathlib import Path

from tools.evals import answers, grade, record, report, retrieval
from tools.evals.dataset import WANTED_COUNTS, find_problems, load_dataset


def _repository() -> Path:
    # Not a constant: in the container of `record` there is no repository above this file.
    return Path(__file__).resolve().parents[4]


def check(root: Path) -> int:
    """The ``check`` command: returns its exit code."""
    dataset = load_dataset(root)
    if problems := find_problems(dataset):
        print("\n".join(problems), file=sys.stderr)
        return 1
    counts = Counter(case.type for case in dataset.cases)
    for case_type in WANTED_COUNTS:
        print(f"{case_type}: {counts[case_type]}")
    print(f"documents: {len(dataset.documents)}, chunks: {len(dataset.chunks)}")
    print(f"not verified: {dataset.unverified} of {len(dataset.cases)} cases")
    return 0


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(prog="python -m tools.evals")
    commands = parser.add_subparsers(dest="command", required=True)
    for name, text in (
        ("check", "check the rules of the evaluation set"),
        ("record", "record the embeddings, with the answer of Ollama's /api/tags on stdin"),
        ("retrieval", "print Recall@5 and Recall@10 from the recorded embeddings"),
        ("answers", "ask a real model all questions, with the answer of /api/tags on stdin"),
        ("grade", "grade the answers of a run in the terminal"),
        ("report", "write the results into docs/rag-evaluation.md"),
    ):
        command = commands.add_parser(name, help=text)
        command.add_argument("--data", type=Path, help="default: data/evaluations")
        if name == "grade":
            command.add_argument("--run", type=Path, help="default: the latest file in runs/")
        if name == "report":
            command.add_argument("--page", type=Path, help="default: docs/rag-evaluation.md")
            command.add_argument(
                "--check", action="store_true", help="change nothing, fail if it is not up to date"
            )
    args = parser.parse_args(argv)
    root: Path = args.data or _repository() / "data" / "evaluations"
    match args.command:
        case "check":
            return check(root)
        case "record":
            return record.run(root, sys.stdin.read())
        case "answers":
            return answers.run(root, sys.stdin.read())
        case "grade":
            return grade.run(root, args.run)
        case "report":
            page: Path = args.page or _repository() / "docs" / "rag-evaluation.md"
            return report.run(root, page, check=args.check)
        case _:
            return retrieval.run(root)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

"""Command line of the evaluation set (``make eval-check``, ``eval-record``, ``eval-retrieval``).

Usage::

    python -m tools.evals {check,record,retrieval} [--data PATH]
"""

import argparse
import sys
from collections import Counter
from pathlib import Path

from tools.evals import record, retrieval
from tools.evals.dataset import WANTED_COUNTS, find_problems, load_dataset


def _default_data() -> Path:
    # Not a constant: in the container of `record` there is no repository above this file.
    return Path(__file__).resolve().parents[4] / "data" / "evaluations"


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
    ):
        command = commands.add_parser(name, help=text)
        command.add_argument("--data", type=Path, help="default: data/evaluations")
    args = parser.parse_args(argv)
    root: Path = args.data or _default_data()
    if args.command == "check":
        return check(root)
    if args.command == "record":
        return record.run(root, sys.stdin.read())
    return retrieval.run(root)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

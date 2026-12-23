"""The evaluation set in data/evaluations, checked in CI."""

from collections import Counter
from pathlib import Path

import pytest

from tools.evals.dataset import find_problems, load_dataset
from tools.evals.fixtures import EMBEDDINGS_FILE, FIXTURES_DIR, MANIFEST_FILE, load_fixtures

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
    directory = DATA / FIXTURES_DIR
    # One file without the other is a broken recording, not "no fixtures".
    if not any((directory / name).exists() for name in (MANIFEST_FILE, EMBEDDINGS_FILE)):
        pytest.skip("no fixtures yet: record them with `make eval-record`")
    dataset = load_dataset(DATA)

    fixtures = load_fixtures(DATA, dataset)

    assert fixtures.manifest.provider != "mock"
    assert len(fixtures.chunk_vectors) == len(dataset.chunks)
    assert len(fixtures.question_vectors) == len(dataset.cases)

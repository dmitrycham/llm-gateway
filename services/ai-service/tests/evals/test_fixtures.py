"""tools.evals.fixtures: writing and loading the recorded embeddings."""

import dataclasses
import json
import os
import struct
from collections.abc import Callable
from datetime import UTC, datetime
from pathlib import Path

import pytest

from evals.sets import DOCUMENTS, SALE, Cases, cases, write_set
from tools.evals.dataset import Dataset, load_dataset
from tools.evals.fixtures import (
    Manifest,
    MissingFixturesError,
    StaleFixturesError,
    load_fixtures,
    write_fixtures,
)


def vectors_for(dataset: Dataset, offset: float = 0.0) -> list[list[float]]:
    return [[offset + i, 0.1, -1 / 3] for i in range(len(dataset.embedded_texts()))]


def write(root: Path, dataset: Dataset, vectors: list[list[float]]) -> Manifest:
    return write_fixtures(
        root,
        dataset,
        vectors,
        provider="ollama",
        model="nomic-embed-text",
        model_digest="abc123",
        recorded_at=datetime(2026, 1, 2, 3, 4, 5, tzinfo=UTC),
    )


@pytest.fixture
def recorded(tmp_path: Path) -> Path:
    write_set(tmp_path)
    dataset = load_dataset(tmp_path)
    write(tmp_path, dataset, vectors_for(dataset))
    return tmp_path


def files(root: Path) -> dict[str, bytes]:
    return {path.name: path.read_bytes() for path in (root / "fixtures").iterdir()}


def float32(vector: list[float]) -> tuple[float, ...]:
    return struct.unpack(f"<{len(vector)}f", struct.pack(f"<{len(vector)}f", *vector))


def test_load_gives_the_written_vectors_in_float32(recorded: Path) -> None:
    dataset = load_dataset(recorded)

    fixtures = load_fixtures(recorded, dataset)

    expected = [float32(v) for v in vectors_for(dataset)]
    assert list(fixtures.chunk_vectors + fixtures.question_vectors) == expected
    assert len(fixtures.chunk_vectors) == 2
    assert len(fixtures.question_vectors) == 5
    data = (recorded / "fixtures" / "embeddings.f32").read_bytes()
    assert data == b"".join(struct.pack("<3f", *v) for v in vectors_for(dataset))


def test_manifest_describes_the_recording_without_any_text(recorded: Path) -> None:
    raw = (recorded / "fixtures" / "manifest.json").read_text(encoding="utf-8")
    manifest = json.loads(raw)

    assert list(manifest) == sorted(manifest)
    assert raw.startswith('{\n  "')
    assert manifest["format"] == 1
    assert manifest["provider"] == "ollama"
    assert manifest["model"] == "nomic-embed-text"
    assert manifest["model_digest"] == "abc123"
    assert manifest["dimensions"] == 3
    assert manifest["recorded_at"] == "2026-01-02T03:04:05Z"
    assert [t["id"] for t in manifest["texts"]][:3] == [
        "delivery.md#0",
        "returns.md#0",
        "answerable-01",
    ]
    assert all(set(t) == {"kind", "id", "sha256"} for t in manifest["texts"])
    assert SALE not in raw
    for text in load_dataset(recorded).embedded_texts():
        assert text.text.split("\n")[-1] not in raw


def _document(root: Path, all_cases: Cases) -> None:
    write_set(root, documents={"delivery.md": DOCUMENTS["delivery.md"] + "\nMore text.\n"})


def _case(case_type: str, **fields: object) -> Callable[[Path, Cases], None]:
    def change(root: Path, all_cases: Cases) -> None:
        all_cases[case_type].update(fields)
        write_set(root, list(all_cases.values()))

    return change


def _reorder(root: Path, all_cases: Cases) -> None:
    write_set(root, list(all_cases.values())[::-1])


def _remove_last(root: Path, all_cases: Cases) -> None:
    write_set(root, list(all_cases.values())[:-1])


def _add(root: Path, all_cases: Cases) -> None:
    extra = all_cases["out_of_base"] | {"id": "out-of-base-02", "question": "Another?"}
    write_set(root, [*all_cases.values(), extra])


def _truncate(root: Path, all_cases: Cases) -> None:
    path = root / "fixtures" / "embeddings.f32"
    path.write_bytes(path.read_bytes()[:-1])


def _flip_a_byte(root: Path, all_cases: Cases) -> None:
    path = root / "fixtures" / "embeddings.f32"
    data = bytearray(path.read_bytes())
    data[0] ^= 1
    path.write_bytes(bytes(data))


def _manifest(**fields: object) -> Callable[[Path, Cases], None]:
    def change(root: Path, all_cases: Cases) -> None:
        path = root / "fixtures" / "manifest.json"
        path.write_text(json.dumps(json.loads(path.read_text()) | fields))

    return change


def _garbage_manifest(root: Path, all_cases: Cases) -> None:
    (root / "fixtures" / "manifest.json").write_bytes(b"\xff{")


@pytest.mark.parametrize(
    ("change", "reason"),
    [
        (_document, "delivery.md#0 has changed"),
        (_case("answerable", question="Another question?"), "answerable-01 has changed"),
        (
            _case(
                "follow_up",
                history=[
                    {"role": "user", "content": "Another topic?"},
                    {"role": "assistant", "content": "Yes."},
                ],
            ),
            "follow-up-01 has changed",
        ),
        (_reorder, "is at the place of"),
        (_remove_last, "injection-01 does not exist"),
        (_add, "out-of-base-02 is new"),
        (_truncate, "wrong size"),
        (_flip_a_byte, "is not the file"),
        (_manifest(format=2), "not valid"),
        (_manifest(dimensions=0), "not valid"),
        (_manifest(extra=1), "not valid"),
        (_manifest(chunk_max_tokens=1), "chunk sizes"),
        (_manifest(chunk_overlap_tokens=1), "chunk sizes"),
        (_garbage_manifest, "not valid"),
    ],
)
def test_stale_fixtures(recorded: Path, change: Callable[[Path, Cases], None], reason: str) -> None:
    change(recorded, cases())

    with pytest.raises(StaleFixturesError, match="make eval-record") as caught:
        load_fixtures(recorded, load_dataset(recorded))

    assert reason in str(caught.value)


@pytest.mark.parametrize("field", ["chunk_max_tokens", "chunk_overlap_tokens"])
def test_new_chunk_sizes_make_the_fixtures_stale(recorded: Path, field: str) -> None:
    dataset = load_dataset(recorded)
    changed = dataclasses.replace(dataset, **{field: getattr(dataset, field) + 1})

    with pytest.raises(StaleFixturesError, match="chunk sizes"):
        load_fixtures(recorded, changed)


def test_answer_note_and_verified_need_no_recording(recorded: Path) -> None:
    all_cases = cases()
    all_cases["answerable"].update(answer="Two weeks.", note="Checked.", verified=True)
    write_set(recorded, list(all_cases.values()))

    load_fixtures(recorded, load_dataset(recorded))


@pytest.mark.parametrize("name", ["manifest.json", "embeddings.f32"])
def test_missing_file(recorded: Path, name: str) -> None:
    (recorded / "fixtures" / name).unlink()

    with pytest.raises(MissingFixturesError, match="make eval-record") as caught:
        load_fixtures(recorded, load_dataset(recorded))

    assert name in str(caught.value)


@pytest.mark.parametrize("target", ["write_bytes", "write_text", "replace"])
def test_a_failed_write_keeps_the_old_files(
    recorded: Path, monkeypatch: pytest.MonkeyPatch, target: str
) -> None:
    before = files(recorded)
    dataset = load_dataset(recorded)

    def fail(*args: object, **kwargs: object) -> None:
        raise OSError("disk full")

    with monkeypatch.context() as patch:
        patch.setattr(os if target == "replace" else Path, target, fail)
        with pytest.raises(OSError, match="disk full"):
            write(recorded, dataset, vectors_for(dataset, offset=100))

    assert files(recorded) == before


def test_a_crash_between_the_two_files_is_found(
    recorded: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    real_replace = os.replace
    dataset = load_dataset(recorded)

    def fail_on_manifest(old: Path, new: Path) -> None:
        if new.name == "manifest.json":
            raise OSError("crash")
        real_replace(old, new)

    with monkeypatch.context() as patch:
        patch.setattr(os, "replace", fail_on_manifest)
        with pytest.raises(OSError, match="crash"):
            write(recorded, dataset, vectors_for(dataset, offset=100))

    assert set(files(recorded)) == {"manifest.json", "embeddings.f32"}
    with pytest.raises(StaleFixturesError, match="is not the file"):
        load_fixtures(recorded, dataset)


@pytest.mark.parametrize(
    "change",
    [lambda v: v[:-1], lambda v: [*v, v[0]], lambda v: [*v[:-1], [1.0]], lambda v: []],
    ids=["one-less", "one-more", "other-dimensions", "none"],
)
def test_wrong_vectors_write_nothing(
    recorded: Path, change: Callable[[list[list[float]]], list[list[float]]]
) -> None:
    before = files(recorded)
    dataset = load_dataset(recorded)

    with pytest.raises(ValueError, match="vectors"):
        write(recorded, dataset, change(vectors_for(dataset)))

    assert files(recorded) == before

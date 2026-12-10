"""The health files and the probe command that reads them."""

import os
import tempfile
import time
from pathlib import Path

import pytest

from ai_service.worker.health import ALIVE_MAX_AGE_S, ENV_DIR, HealthFiles, main


def age_alive_file(directory: Path, seconds: float) -> None:
    then = time.time() - seconds
    os.utime(directory / "alive", (then, then))


def test_missing_files_are_neither_live_nor_ready(health: HealthFiles) -> None:
    assert not health.is_live()
    assert not health.is_ready()


def test_started_worker_is_live_but_not_ready(health: HealthFiles) -> None:
    health.start()

    assert health.is_live()
    assert not health.is_ready()


def test_ready_follows_set_ready(health: HealthFiles) -> None:
    health.start()

    health.set_ready(True)
    assert health.is_ready()
    health.set_ready(False)
    assert not health.is_ready()
    # Already removed: not an error.
    health.set_ready(False)
    assert health.is_live()


def test_start_removes_a_leftover_ready_file(health: HealthFiles) -> None:
    health.start()
    health.set_ready(True)

    health.start()

    assert health.is_live()
    assert not health.is_ready()


@pytest.mark.parametrize(
    ("age_s", "live"), [(ALIVE_MAX_AGE_S - 10, True), (ALIVE_MAX_AGE_S + 10, False)]
)
def test_stale_alive_file_is_neither_live_nor_ready(
    health: HealthFiles, health_dir: Path, age_s: float, live: bool
) -> None:
    health.start()
    health.set_ready(True)
    age_alive_file(health_dir, age_s)

    assert health.is_live() is live
    # A hung worker cannot remove its ready file.
    assert health.is_ready() is live


def test_touch_makes_a_stale_file_fresh(health: HealthFiles, health_dir: Path) -> None:
    health.start()
    age_alive_file(health_dir, ALIVE_MAX_AGE_S + 10)

    health.touch_alive()

    assert health.is_live()


def test_default_directory_is_in_the_temp_directory(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    monkeypatch.delenv(ENV_DIR)
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))

    HealthFiles().start()

    assert HealthFiles(tmp_path / "ai-worker").is_live()


# --- The probe command -----------------------------------------------------------------


def test_probe_exit_codes_follow_the_files(health: HealthFiles, health_dir: Path) -> None:
    assert (main(["live"]), main(["ready"])) == (1, 1)

    health.start()
    assert (main(["live"]), main(["ready"])) == (0, 1)

    health.set_ready(True)
    assert (main(["live"]), main(["ready"])) == (0, 0)

    age_alive_file(health_dir, ALIVE_MAX_AGE_S + 10)
    assert (main(["live"]), main(["ready"])) == (1, 1)


@pytest.mark.parametrize("argv", [[], ["alive"], ["live", "ready"]], ids=["none", "unknown", "two"])
def test_probe_with_wrong_arguments_exits_2(
    health: HealthFiles, capsys: pytest.CaptureFixture[str], argv: list[str]
) -> None:
    health.start()
    health.set_ready(True)

    assert main(argv) == 2
    assert "usage" in capsys.readouterr().err

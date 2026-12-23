"""scripts/eval-run.sh, with stand-ins for curl, docker and make in PATH."""

import os
import subprocess
from pathlib import Path

import pytest

SCRIPT = Path(__file__).resolve().parents[4] / "scripts" / "eval-run.sh"
TAGS = '{"models": []}'


def stand_ins(directory: Path, *, curl_exit: int = 0) -> dict[str, str]:
    """Each stand-in writes its arguments to ``<name>.args``, and docker its stdin too."""
    bodies = {
        "curl": f"printf '%s' '{TAGS}'\nexit {curl_exit}",
        "docker": f"cat > '{directory}/docker.stdin'",
        "make": ":",
    }
    for name, body in bodies.items():
        path = directory / name
        path.write_text(f"#!/bin/sh\nprintf '%s\\n' \"$@\" > '{directory}/{name}.args'\n{body}\n")
        path.chmod(0o755)
    return {"PATH": f"{directory}:{os.environ['PATH']}"}


def run_script(env: dict[str, str], *args: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(  # noqa: S603
        ["bash", str(SCRIPT), *args],  # noqa: S607
        env=env,
        capture_output=True,
        text=True,
        timeout=30,
        check=False,
    )


def arguments(directory: Path, name: str) -> list[str]:
    path = directory / f"{name}.args"
    return path.read_text().splitlines() if path.exists() else []


@pytest.mark.parametrize("args", [[], ["grade"], [""]])
def test_an_unknown_command_prints_the_usage(tmp_path: Path, args: list[str]) -> None:
    done = run_script(stand_ins(tmp_path), *args)

    assert done.returncode == 2
    assert "record|answers" in done.stderr
    assert arguments(tmp_path, "curl") == []
    assert arguments(tmp_path, "docker") == []


@pytest.mark.parametrize("command", ["record", "answers"])
def test_the_command_runs_in_the_container(tmp_path: Path, command: str) -> None:
    done = run_script(stand_ins(tmp_path), command)

    assert done.returncode == 0, done.stderr
    curl = arguments(tmp_path, "curl")
    assert curl[curl.index("--max-time") + 1] == "10"
    assert curl[-1] == "http://127.0.0.1:11434/api/tags"
    docker = arguments(tmp_path, "docker")
    assert docker[-6:] == ["python", "-m", "tools.evals", command, "--data", "/evals/data"]
    assert (tmp_path / "docker.stdin").read_text() == TAGS
    # Only a recording ends with the recall.
    assert arguments(tmp_path, "make") == (["eval-retrieval"] if command == "record" else [])


def test_without_ollama_nothing_runs(tmp_path: Path) -> None:
    done = run_script(stand_ins(tmp_path, curl_exit=28), "answers")

    assert done.returncode == 1
    assert "eval-answers: Ollama does not answer" in done.stderr
    assert arguments(tmp_path, "docker") == []

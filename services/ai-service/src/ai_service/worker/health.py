"""Health files of the worker, and the probe that reads them.

The worker has no HTTP listener, so it reports through two files:

- ``alive``: touched every few seconds by the event loop. A stale file means the loop is
  blocked or the process hangs, and a restart helps. A database outage does not stop it.
- ``ready``: exists while the last reaper pass reached the database.

``python -m ai_service.worker.health live|ready`` exits 0 when the check passes. Compose
and the Helm chart run it as their probe. Standard library only, so it starts fast.
"""

import os
import sys
import tempfile
import time
from pathlib import Path
from typing import Final

ENV_DIR: Final = "AI_SERVICE_WORKER_HEALTH_DIR"
ALIVE_INTERVAL_S: Final = 5.0
# Several missed touches: one slow moment must not restart the worker.
ALIVE_MAX_AGE_S: Final = 30.0


def health_dir() -> Path:
    """Where both the worker and the probe look; they share the environment."""
    configured = os.environ.get(ENV_DIR)
    return Path(configured) if configured else Path(tempfile.gettempdir()) / "ai-worker"


class HealthFiles:
    def __init__(self, directory: Path | None = None) -> None:
        self._dir = health_dir() if directory is None else directory
        self._alive = self._dir / "alive"
        self._ready = self._dir / "ready"

    def start(self) -> None:
        """Create the directory. A restarted container may still have the old files."""
        self._dir.mkdir(parents=True, exist_ok=True)
        self.set_ready(False)
        self.touch_alive()

    def touch_alive(self) -> None:
        self._alive.touch()

    def set_ready(self, ready: bool) -> None:
        if ready:
            self._ready.touch()
        else:
            self._ready.unlink(missing_ok=True)

    def is_live(self) -> bool:
        try:
            modified = self._alive.stat().st_mtime
        except FileNotFoundError:
            return False
        return time.time() - modified <= ALIVE_MAX_AGE_S

    def is_ready(self) -> bool:
        # A hung worker cannot remove its ready file, so readiness needs liveness too.
        return self.is_live() and self._ready.exists()


def main(argv: list[str]) -> int:
    files = HealthFiles()
    checks = {"live": files.is_live, "ready": files.is_ready}
    if len(argv) != 1 or argv[0] not in checks:
        print("usage: python -m ai_service.worker.health live|ready", file=sys.stderr)
        return 2
    if checks[argv[0]]():
        return 0
    print(f"not {argv[0]}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

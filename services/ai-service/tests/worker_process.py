"""Runs a worker in a process of its own, for the tests about signals and exit codes."""

import asyncio
import os
import signal
import sys
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager

import pytest

# Far more than a start, a stop or one log line takes: reaching it means a hang.
LIMIT_S = 20.0


def clean_environment(**variables: str) -> dict[str, str]:
    """This process's environment without its worker and libpq settings, plus ``variables``."""
    kept = {
        name: value
        for name, value in os.environ.items()
        if not name.startswith(("AI_SERVICE_", "PG"))
    }
    return {**kept, "PYTHONUNBUFFERED": "1", **variables}


class WorkerProcess:
    def __init__(self, process: asyncio.subprocess.Process) -> None:
        assert process.stdout is not None
        self._process = process
        self._stdout = process.stdout
        # stdout and stderr, as far as they were read.
        self.output = ""

    async def wait_for_line(self, text: str) -> str:
        """Read the output up to the next line that contains ``text``."""
        try:
            async with asyncio.timeout(LIMIT_S):
                while line := (await self._stdout.readline()).decode():
                    self.output += line
                    if text in line:
                        return line
        except TimeoutError:
            pytest.fail(f"no line with {text!r} in {LIMIT_S:.0f}s:\n{self.output}")
        pytest.fail(f"the process ended without a line with {text!r}:\n{self.output}")

    def send(self, number: signal.Signals) -> None:
        self._process.send_signal(number)

    async def wait_for_exit(self) -> int:
        """Return the exit code (minus the number of the signal that ended the process)."""
        try:
            async with asyncio.timeout(LIMIT_S):
                self.output += (await self._stdout.read()).decode()
                return await self._process.wait()
        except TimeoutError:
            pytest.fail(f"still running after {LIMIT_S:.0f}s:\n{self.output}")


@asynccontextmanager
async def python_process(*args: str, env: dict[str, str]) -> AsyncIterator[WorkerProcess]:
    """Start ``python *args``; kill it at the end of the block if it still runs."""
    process = await asyncio.create_subprocess_exec(
        sys.executable,
        *args,
        env=env,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.STDOUT,
    )
    try:
        yield WorkerProcess(process)
    finally:
        if process.returncode is None:
            process.kill()
            await process.wait()

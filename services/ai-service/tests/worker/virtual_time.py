"""An event loop whose clock jumps to the next timer instead of waiting for it.

The worker is all intervals, leases and timeouts. On this loop its tests use the real
default settings (a 300s lease, a 30s backoff), take no real time, and see exact
durations, however slow the machine is.
"""

import asyncio
import selectors
from selectors import SelectorKey


class _JumpingSelector(selectors.SelectSelector):
    def __init__(self) -> None:
        super().__init__()
        self.now = 1_000.0

    def select(self, timeout: float | None = None) -> list[tuple[SelectorKey, int]]:
        # Real events first: signals reach the loop through a socket.
        events = super().select(0)
        if events or timeout == 0:
            return events
        if timeout is None:
            raise RuntimeError("no timer is scheduled: the test would wait forever")
        self.now += timeout
        return events


class VirtualTimeLoop(asyncio.SelectorEventLoop):
    def __init__(self) -> None:
        self._jumping = _JumpingSelector()
        super().__init__(self._jumping)

    def time(self) -> float:
        return self._jumping.now

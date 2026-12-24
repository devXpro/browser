"""The live view's focus reports (JK): while the person controls the screen, the worker tells main which kind of field
has the focus and where (BrowserSession.focus), so the person's phone raises the matching keyboard. It reads after the
person's pointer up, keys and text, and every POLL_S (a page may move the focus itself), and sends on change only.
Never while the person only watches, and never once the screen closed."""

from __future__ import annotations

import asyncio
import contextlib
import logging
import time
from collections.abc import Awaitable, Callable
from typing import Any

log = logging.getLogger("worker.focus")

POLL_S = 0.5
MIN_GAP_S = 0.15  # between two reads: a burst of keys does not read every frame for each
MOVED = 0.005  # a field's box that moved less than this (of the page's area) is where it was
RECT = ("x", "y", "w", "h")

Focus = dict[str, Any]


def changed(last: Focus | None, now: Focus) -> bool:
    if last is None or {k: v for k, v in last.items() if k not in RECT} != {
        k: v for k, v in now.items() if k not in RECT
    }:
        return True
    return any(abs(last[k] - now[k]) > MOVED for k in RECT if k in now)


class FocusWatch:
    def __init__(self, read: Callable[[], Awaitable[Focus | None]], emit: Callable[..., None]) -> None:
        self._read = read
        self._emit = emit
        self._task: asyncio.Task[None] | None = None
        self._kick = asyncio.Event()
        self._last: Focus | None = None

    @property
    def on(self) -> bool:
        return self._task is not None and not self._task.done()

    def start(self, alive: Callable[[], bool]) -> None:
        """The person controls the screen (again, or from a new viewer): the focus as it is now goes at once, then
        on change, for as long as alive() (the live stream runs)."""
        self._last = None
        self._kick.set()
        if not self.on:
            self._task = asyncio.get_running_loop().create_task(self._run(alive))

    async def stop(self) -> None:
        task, self._task = self._task, None
        if task is not None:
            task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await task

    def kick(self) -> None:
        """The person's input may have moved the focus: read it soon."""
        if self.on:
            self._kick.set()

    async def _run(self, alive: Callable[[], bool]) -> None:
        read_at = 0.0
        while alive():
            with contextlib.suppress(TimeoutError):
                await asyncio.wait_for(self._kick.wait(), POLL_S)
            self._kick.clear()
            wait = read_at + MIN_GAP_S - time.monotonic()
            if wait > 0:
                await asyncio.sleep(wait)
            read_at = time.monotonic()
            try:
                now = await self._read()
            except Exception as exc:
                log.warning("focus read: %s", type(exc).__name__)
                continue
            if now is not None and alive() and changed(self._last, now):
                self._last = now
                self._emit("focus", **now)

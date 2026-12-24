"""The WebSocket link to main: dial with retries, read frames, serialise writes, reconnect after a drop."""

from __future__ import annotations

import asyncio
import logging
import time
from collections.abc import Awaitable, Callable

from websockets.asyncio.client import ClientConnection, connect
from websockets.exceptions import ConnectionClosed, ConnectionClosedOK, InvalidStatus

from . import __version__
from .config import Settings

log = logging.getLogger("worker.link")

# Chunks of streams are at most 256 KiB; live frames stay under 512 KiB. Main may send chunks of up to 4 MiB.
MAX_INBOUND = 8 * 1024 * 1024


class LinkDown(Exception):
    """There is no connection to main right now."""


class Rejected(Exception):
    """Main refused this worker (HTTP status at the handshake). Never retried."""


class Link:
    def __init__(
        self,
        settings: Settings,
        on_text: Callable[[str], None],
        on_binary: Callable[[bytes], None],
        on_connected: Callable[[bool], Awaitable[None]],
    ) -> None:
        self._s = settings
        self._on_text = on_text
        self._on_binary = on_binary
        self._on_connected = on_connected
        self._ws: ClientConnection | None = None
        self._send_lock = asyncio.Lock()
        self.connected = asyncio.Event()

    def write_buffer_size(self) -> int:
        ws = self._ws
        if ws is None or ws.transport is None:
            return 0
        return int(ws.transport.get_write_buffer_size())

    async def send_text(self, text: str) -> None:
        await self._send(text)

    async def send_binary(self, frame: bytes) -> None:
        await self._send(frame)

    async def _send(self, message: str | bytes) -> None:
        ws = self._ws
        if ws is None:
            raise LinkDown()
        async with self._send_lock:
            try:
                await ws.send(message)
            except ConnectionClosed as exc:
                raise LinkDown() from exc

    async def _dial(self, deadline: float) -> ClientConnection:
        delay = 0.05
        headers = {"Authorization": "Bearer " + self._s.token, "X-Worker-Id": self._s.worker_id}
        while True:
            try:
                return await connect(
                    self._s.connect_url,
                    additional_headers=headers,
                    user_agent_header="browser-worker/" + __version__,
                    compression=None,
                    proxy=None,
                    max_size=MAX_INBOUND,
                    max_queue=64,
                    open_timeout=10,
                    ping_interval=20,
                    ping_timeout=30,
                    close_timeout=5,
                    write_limit=1024 * 1024,
                )
            except InvalidStatus as exc:
                status = exc.response.status_code
                if 400 <= status < 500 and status not in (408, 429):
                    raise Rejected(f"main refused the worker with HTTP {status}") from exc
                err: Exception = exc
            except (OSError, TimeoutError) as exc:
                err = exc
            if time.monotonic() + delay > deadline:
                raise LinkDown(f"cannot reach main: {type(err).__name__}") from err
            await asyncio.sleep(delay)
            delay = min(delay * 2, 2.0)

    async def run(self) -> None:
        """Serves until main closes the link normally, rejects the worker, or stays away too long."""
        deadline = time.monotonic() + self._s.connect_timeout_s
        resumed = False
        while True:
            ws = await self._dial(deadline)
            self._ws = ws
            self.connected.set()
            log.info("connected to main%s", " again" if resumed else "")
            try:
                await self._on_connected(resumed)
                async for message in ws:
                    if isinstance(message, str):
                        self._on_text(message)
                    else:
                        self._on_binary(message)
                return  # the iterator ends only on a normal close
            except ConnectionClosedOK:
                return
            except ConnectionClosed as exc:
                log.warning("link to main dropped (code %s)", exc.rcvd.code if exc.rcvd else "none")
            except LinkDown:
                log.warning("link to main dropped before ready was sent")
            finally:
                self.connected.clear()
                self._ws = None
            resumed = True
            deadline = time.monotonic() + self._s.reconnect_s

    async def close(self) -> None:
        ws = self._ws
        if ws is not None:
            await ws.close()

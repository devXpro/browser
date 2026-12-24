"""Live view: X-level capture of the Xvfb display as JPEG frames, with an adaptive frame rate and quality.

A frame is the page's area of the display only (the region), never the browser's own window around it; the
viewer's input maps into the same region (xinput). The region is measured when the stream starts and every few
seconds while it runs.

Frames go out only when the screen changed (and when main asks, as a viewer connects), never faster than requested and
never above the hub's limits (20 frames/s, 2 MiB/s, 512 KiB per frame). A growing send backlog lowers the rate.
"""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import io
import logging
import time
from collections.abc import Awaitable, Callable
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from typing import Any

from PIL import Image

from .protocol import KIND_LIVE_FRAME, pack_binary

log = logging.getLogger("worker.live")

MAX_FPS = 15.0
MIN_FPS = 1.0
MIN_QUALITY = 30
MAX_QUALITY = 90
MAX_FRAME_BYTES = 500_000  # under the hub's 512 KiB per binary message, header included
BANDWIDTH = 1.5 * 1024 * 1024  # bytes/s, under the hub's 2 MiB/s
BACKLOG_LIMIT = 1024 * 1024
SETTLE_S = 1.0  # a changed screen goes once more this long after, when it stayed as it was
REGION_S = 2.0  # how often a running stream measures the page's area again

Region = tuple[int, int, int, int]  # x, y, width, height on the display


@dataclass
class RateControl:
    """Additive increase, multiplicative decrease on fps; quality follows the bandwidth budget."""

    target_fps: float
    target_quality: int
    fps: float = 0.0
    quality: int = 0
    avg_size: float = 0.0
    good_since: float = 0.0

    def __post_init__(self) -> None:
        self.fps = self.target_fps
        self.quality = self.target_quality

    def on_sent(self, size: int, backlog: int, now: float) -> None:
        self.avg_size = size if self.avg_size == 0 else 0.8 * self.avg_size + 0.2 * size
        if backlog > BACKLOG_LIMIT // 2:
            self.on_congestion(now)
            return
        if self.avg_size * self.fps > BANDWIDTH:
            if self.quality > MIN_QUALITY:
                self.quality = max(MIN_QUALITY, self.quality - 5)
            else:
                self.fps = max(MIN_FPS, BANDWIDTH / max(self.avg_size, 1.0))
            self.good_since = now
            return
        if now - self.good_since >= 2.0:
            self.good_since = now
            if self.fps < self.target_fps:
                self.fps = min(self.target_fps, self.fps + 1.0)
            elif self.quality < self.target_quality and self.avg_size * self.fps < 0.7 * BANDWIDTH:
                self.quality = min(self.target_quality, self.quality + 2)

    def on_congestion(self, now: float) -> None:
        self.fps = max(MIN_FPS, self.fps * 0.6)
        self.quality = max(MIN_QUALITY, self.quality - 10)
        self.good_since = now


def encode_jpeg(raw: bytes | bytearray, size: tuple[int, int], quality: int) -> bytes:
    img = Image.frombuffer("RGB", size, bytes(raw), "raw", "BGRX", 0, 1)
    buf = io.BytesIO()
    img.save(buf, format="JPEG", quality=quality, optimize=False, subsampling=2)
    return buf.getvalue()


class _Grabber:
    """Owns the mss instance; used only from the live thread."""

    def __init__(self, display: str) -> None:
        import mss

        self._sct: Any = mss.MSS(display=display)

    def grab(self, region: Region) -> bytes:
        x, y, w, h = region
        return bytes(self._sct.grab({"left": x, "top": y, "width": w, "height": h}).raw)

    def close(self) -> None:
        with contextlib.suppress(Exception):
            self._sct.close()


class LiveStream:
    def __init__(
        self,
        display: str,
        width: int,
        height: int,
        send: Callable[[bytes], Awaitable[None]],
        backlog: Callable[[], int],
        on_rate: Callable[[float, int], None],
        keepalive_s: float = 30.0,
    ) -> None:
        self._display = display
        # The page's area of the display (BrowserSession.viewport), the whole display until it is measured.
        self.region: Region = (0, 0, width, height)
        self.measure: Callable[[], Awaitable[Region | None]] | None = None
        self._measured_at = 0.0
        self._send = send
        self._backlog = backlog
        self._on_rate = on_rate
        self._pool = ThreadPoolExecutor(max_workers=1, thread_name_prefix="live")
        self._grabber: _Grabber | None = None
        self._task: asyncio.Task[None] | None = None
        self._rc = RateControl(target_fps=8.0, target_quality=60)
        self._force = asyncio.Event()
        self.frames = 0
        self._started = 0.0
        self._reported = (0.0, 0)
        self._keepalive_s = keepalive_s
        self._alive_at = 0.0

    @property
    def running(self) -> bool:
        return self._task is not None and not self._task.done()

    def _grab(self, region: Region) -> bytes:
        if self._grabber is None:
            self._grabber = _Grabber(self._display)
        return self._grabber.grab(region)

    async def remeasure(self) -> Region:
        """Measures the page's area again; one that cannot be measured keeps the area known."""
        self._measured_at = time.monotonic()
        if self.measure is not None:
            with contextlib.suppress(Exception):
                got = await self.measure()
                if got is not None:
                    if got != self.region:
                        log.info("live view region %s", got)
                    self.region = got
        return self.region

    async def capture_jpeg(self, quality: int) -> bytes:
        """One frame of the page's area now, for screenshots when the page cannot take one."""
        region = await self.remeasure()
        loop = asyncio.get_running_loop()
        return await loop.run_in_executor(self._pool, lambda: encode_jpeg(self._grab(region), region[2:], quality))

    async def start(self, fps: float, quality: int) -> dict[str, Any]:
        fps = max(MIN_FPS, min(MAX_FPS, float(fps)))
        quality = max(MIN_QUALITY, min(MAX_QUALITY, int(quality)))
        self._rc = RateControl(target_fps=fps, target_quality=quality)
        _, _, w, h = await self.remeasure()
        self._force.set()
        self._alive_at = time.monotonic()
        if not self.running:
            self.frames = 0
            self._started = time.monotonic()
            self._task = asyncio.get_running_loop().create_task(self._run())
        return {"w": w, "h": h, "fps": fps, "quality": quality}

    def keepalive(self) -> dict[str, Any]:
        """Main keeps the stream alive while a viewer is attached (live.keepalive, and the viewer's input)."""
        self._alive_at = time.monotonic()
        return {"running": self.running}

    async def stop(self) -> dict[str, Any]:
        """Stops the stream; with none running it does nothing and answers no frames (main sends it again after a
        reconnect)."""
        task, self._task = self._task, None
        if task is None:
            return {"frames": 0, "seconds": 0}
        task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await task
        return {"frames": self.frames, "seconds": round(time.monotonic() - self._started, 1) if self._started else 0}

    def _report(self) -> None:
        fps, q = round(self._rc.fps, 1), self._rc.quality
        last_fps, last_q = self._reported
        if abs(fps - last_fps) >= 1.0 or abs(q - last_q) >= 5:
            self._reported = (fps, q)
            self._on_rate(fps, q)

    async def _run(self) -> None:
        loop = asyncio.get_running_loop()
        sent_digest = b""  # what the viewer was sent last
        settle_at = 0.0  # when to send the screen once more after it changed; 0: none due
        try:
            while True:
                tick = time.monotonic()
                if tick - self._alive_at > self._keepalive_s:
                    log.info("live view stopped: main kept it alive last %.0f s ago", tick - self._alive_at)
                    return
                if tick - self._measured_at >= REGION_S:
                    await self.remeasure()
                region = self.region
                raw = await loop.run_in_executor(self._pool, self._grab, region)
                digest = hashlib.blake2b(raw, digest_size=16).digest()
                forced = self._force.is_set()
                self._force.clear()
                now = time.monotonic()
                changed = digest != sent_digest
                settle = not changed and settle_at > 0 and now >= settle_at
                # A frame goes only when the screen changed, when main asks (a viewer connected or came back), and
                # once more a moment after a change settled (in case the hub dropped the last one on a slow link):
                # a static page sends nothing, so the hub can close a screen nobody uses.
                if forced or changed or settle:
                    if self._backlog() > BACKLOG_LIMIT:
                        self._rc.on_congestion(now)  # not sent: the next round tries again
                    else:
                        q = self._rc.quality
                        size = region[2:]
                        jpeg = await loop.run_in_executor(self._pool, encode_jpeg, raw, size, q)
                        while len(jpeg) > MAX_FRAME_BYTES and q > 10:
                            q = max(10, q - 15)
                            jpeg = await loop.run_in_executor(self._pool, encode_jpeg, raw, size, q)
                        await self._send(pack_binary(KIND_LIVE_FRAME, 0, jpeg))
                        self.frames += 1
                        sent_digest = digest
                        last_sent = time.monotonic()
                        settle_at = last_sent + SETTLE_S if changed and not forced else 0.0
                        self._rc.on_sent(len(jpeg), self._backlog(), last_sent)
                    self._report()
                interval = 1.0 / self._rc.fps
                delay = interval - (time.monotonic() - tick)
                if delay > 0:
                    with contextlib.suppress(TimeoutError):
                        await asyncio.wait_for(self._force.wait(), delay)
        except asyncio.CancelledError:
            raise
        except Exception:
            log.exception("live capture stopped")

    async def close(self) -> None:
        await self.stop()
        if self._grabber is not None:
            grabber, self._grabber = self._grabber, None
            await asyncio.get_running_loop().run_in_executor(self._pool, grabber.close)
        self._pool.shutdown(wait=False)

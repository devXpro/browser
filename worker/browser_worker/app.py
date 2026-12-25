"""Wiring: start Xvfb and the engine's driver, dial main, serve ops until main lets the worker go."""

from __future__ import annotations

import asyncio
import contextlib
import faulthandler
import logging
import os
import signal
import sys
import tempfile
import time
from typing import Any

from . import __version__
from .browser import BrowserSession
from .config import ConfigError, Settings, load
from .conn import Link, LinkDown, Rejected
from .display import DisplayError, Xvfb
from .engines import load_engine
from .focus import FocusWatch
from .live import LiveStream
from .ops import ENGINE_PREFIX, MAX_STREAM, STREAM_OPS, Ops
from .protocol import (
    KIND_FILE_CHUNK,
    KIND_PROFILE_CHUNK,
    PROTOCOL_VERSION,
    BadFrame,
    ErrorCode,
    OpError,
    Request,
    answer_error,
    answer_ok,
    event,
    parse_request,
    unpack_binary,
)
from .streams import InboundStreams
from .xinput import XInput

log = logging.getLogger("worker")
# What main reads from a worker (its worker.MaxMessage and MaxEvent): a bigger message would end the link.
MAX_ANSWER = (1 << 20) - 4096
MAX_EVENT = 64 << 10


class Worker:
    def __init__(self, settings: Settings) -> None:
        self.s = settings
        self.started = time.monotonic()
        self.engine = load_engine(settings)
        self.display = Xvfb(settings.display, settings.screen_w, settings.screen_h)
        self.link = Link(settings, self._on_text, self._on_binary, self._on_connected)
        self.streams = InboundStreams(settings.tmp_dir, MAX_STREAM)
        self.live = LiveStream(
            settings.display,
            settings.screen_w,
            settings.screen_h,
            self.link.send_binary,
            self.link.write_buffer_size,
            lambda fps, q: self.emit("live_frame_rate", fps=fps, quality=q),
            settings.live_keepalive_s,
        )
        self.session = BrowserSession(
            settings, self.engine, self.emit, self.live.capture_jpeg, lambda: self.live.running
        )
        self.live.measure = self.session.viewport
        if settings.test_secure_hosts:
            # Tests only (WORKER_TEST_SECURE_HOSTS): such a host's pages are secure contexts, and Firefox's warning page
            # for a secure page sending a form to an insecure one is off.
            self.session.extra_prefs = {
                "dom.securecontext.allowlist": ",".join(settings.test_secure_hosts),
                "security.warn_submit_secure_to_insecure": False,
            }
        self._xinput: XInput | None = None
        self.focus = FocusWatch(self.session.focus, self.emit)
        self.ops = Ops(settings, self.session, self.streams, self.live, self.xinput, self.focus, self.link.send_binary)
        self._tasks: set[asyncio.Task[Any]] = set()
        self._display_task: asyncio.Task[None] | None = None
        self._stopping = False

    def _spawn(self, coro: Any) -> asyncio.Task[Any]:
        task = asyncio.get_running_loop().create_task(coro)
        self._tasks.add(task)
        task.add_done_callback(self._tasks.discard)
        return task

    def xinput(self) -> XInput:
        if self._xinput is None:
            if not self.display.running:
                raise OpError(ErrorCode.NOT_AVAILABLE, "the display is not running")
            self._xinput = XInput(
                self.s.display,
                self.s.screen_w,
                self.s.screen_h,
                region=lambda: self.live.region,
                right_button=self.engine.context_menu_hidden,
            )
        return self._xinput

    # ------------------------------------------------------------ frames from main

    def emit(self, ev_name: str, /, **fields: Any) -> None:
        safe = self.session.redactor.redact(fields)

        async def send() -> None:
            text = event(ev_name, **safe)
            if len(text.encode()) > MAX_EVENT:
                log.warning("event %s dropped: %d bytes", ev_name, len(text.encode()))
                return
            with contextlib.suppress(LinkDown):
                await self.link.send_text(text)

        self._spawn(send())

    def _on_text(self, text: str) -> None:
        try:
            req = parse_request(text)
        except BadFrame as exc:
            self._spawn(self._send_answer(answer_error(exc.rid, exc.code, exc.message)))
            return
        except OpError as exc:
            log.warning("dropped a frame without a usable id: %s", exc.message)
            return
        if req.op in STREAM_OPS:
            req.args["__had_chunks"] = self.streams.announce(req.id)
        self._spawn(self._handle(req))

    def _on_binary(self, frame: bytes) -> None:
        try:
            kind, rid, payload = unpack_binary(frame)
        except OpError as exc:
            log.warning("dropped a binary frame: %s", exc.message)
            return
        if kind in (KIND_PROFILE_CHUNK, KIND_FILE_CHUNK) and rid:
            self.streams.feed(rid, payload)
        else:
            log.warning("dropped a binary frame of kind %#x", kind)

    async def _send_answer(self, text: str) -> None:
        with contextlib.suppress(LinkDown):
            await self.link.send_text(text)

    async def _handle(self, req: Request) -> None:
        started = time.monotonic()
        # Every string that leaves the worker has the values filled from Vault masked, but for the answers of the fill
        # engine's own ops (SR-B L4): only main's Vault fill sends them, and it never logs or forwards them. Masked,
        # an earlier value inside a URL, a snapshot or a page function's JSON would blind the engine's own checks.
        # Their error messages are masked all the same.
        redact = self.session.redactor.redact
        try:
            result = await self.ops.run(req)
            text = answer_ok(req.id, result if req.op.startswith(ENGINE_PREFIX) else redact(result))
            outcome = "ok"
            if len(text.encode()) > MAX_ANSWER:
                text = answer_error(req.id, ErrorCode.TOO_LARGE, "the answer is over 1 MiB: ask for less")
                outcome = ErrorCode.TOO_LARGE
        except OpError as exc:
            text = answer_error(req.id, exc.code, redact(exc.message))
            outcome = exc.code
        log.info("op %s %s %dms", req.op, outcome, (time.monotonic() - started) * 1000)
        await self._send_answer(text)

    async def _on_connected(self, resumed: bool) -> None:
        if self._display_task is not None:
            await self._display_task
        await self.link.send_text(
            event(
                "ready",
                worker=self.s.worker_id,
                protocol=PROTOCOL_VERSION,
                worker_version=__version__,
                engine=self.engine.name,
                screen={"w": self.s.screen_w, "h": self.s.screen_h},
                resumed=resumed,
                browser=self.session.running,
                uptime_ms=int((time.monotonic() - self.started) * 1000),
            )
        )

    # ------------------------------------------------------------ lifecycle

    async def _watch_display(self) -> None:
        if self._display_task is not None:
            try:
                await self._display_task
            except DisplayError:
                return
        code = await self.display.wait()
        if not self._stopping:
            log.error("Xvfb exited with %s", code)
            self.emit("crashed", what="display", message="the display server exited")

    async def _janitor(self) -> None:
        while True:
            await asyncio.sleep(30)
            self.streams.drop_stale()

    async def _memory_watch(self) -> None:
        while True:
            await asyncio.sleep(self.s.memory_check_s)
            try:
                await self.session.memory_check()
            except Exception as exc:
                log.warning("memory watchdog: %s", type(exc).__name__)

    async def run(self) -> int:
        for d in (self.s.work, self.s.profile_dir, self.s.downloads_dir, self.s.uploads_dir, self.s.tmp_dir):
            d.mkdir(parents=True, exist_ok=True)
        self.s.home_dir.mkdir(parents=True, exist_ok=True)
        self._display_task = self._spawn(self.display.start())
        prepare = self._spawn(self.engine.prepare())
        self._spawn(self._janitor())
        self._spawn(self._memory_watch())
        loop = asyncio.get_running_loop()
        # Xvfb starts while the link dials; `ready` waits for both.
        self._spawn(self._watch_display())
        link = loop.create_task(self.link.run())
        for sig in (signal.SIGTERM, signal.SIGINT):
            loop.add_signal_handler(sig, link.cancel)
        code = 0
        try:
            await link
        except asyncio.CancelledError:
            log.info("stopping on a signal")
            with contextlib.suppress(Exception):
                await asyncio.wait_for(self.link.close(), 3)
        except Rejected as exc:
            log.error("%s", exc)
            code = 3
        except (LinkDown, DisplayError) as exc:
            log.error("%s", exc)
            code = 1
        finally:
            self._stopping = True
            await self._shutdown(prepare)
        return code

    async def _shutdown(self, prepare: asyncio.Task[Any]) -> None:
        with contextlib.suppress(Exception):
            await self.focus.stop()
        with contextlib.suppress(Exception):
            await self.live.close()
        with contextlib.suppress(Exception):
            await asyncio.wait_for(self.session.close(), 20)
        # A driver cancelled half-way leaves tasks behind that never end: let it finish starting, then stop it.
        with contextlib.suppress(BaseException):
            await asyncio.wait_for(asyncio.shield(prepare), 20)
        with contextlib.suppress(Exception):
            await asyncio.wait_for(self.engine.stop(), 10)
        if self._xinput is not None:
            with contextlib.suppress(Exception):
                self._xinput.close()
        with contextlib.suppress(Exception):
            await self.session.proxy.stop()
        await self.display.stop()
        for task in list(self._tasks):
            task.cancel()


def own_dirs(settings: Settings) -> None:
    """HOME, the XDG dirs and TMPDIR under /work: the hub's box sets no HOME, its root is read-only, and /work,
    /tmp and /dev/shm are noexec tmpfs (nothing here is ever executed from them)."""
    home = settings.home_dir
    for key, path in (
        ("HOME", home),
        ("XDG_CACHE_HOME", home / ".cache"),
        ("XDG_CONFIG_HOME", home / ".config"),
        ("XDG_DATA_HOME", home / ".local" / "share"),
        ("XDG_RUNTIME_DIR", home / ".run"),
        ("TMPDIR", settings.tmp_dir),
    ):
        os.environ[key] = str(path)
    for path in (home / ".cache", home / ".config", home / ".local" / "share", settings.tmp_dir):
        path.mkdir(parents=True, exist_ok=True)
    (home / ".run").mkdir(mode=0o700, parents=True, exist_ok=True)
    tempfile.tempdir = None


def main() -> int:
    # `kill -USR1` dumps every thread's stack to stderr: for a worker that hangs.
    faulthandler.register(signal.SIGUSR1)
    logging.basicConfig(level=logging.INFO, stream=sys.stderr, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    logging.getLogger("websockets").setLevel(logging.WARNING)
    try:
        settings = load()
    except ConfigError as exc:
        log.error("configuration: %s", exc)
        return 2
    # The browser, its driver and Xvfb never see the token.
    os.environ.pop("HUB_WORKER_TOKEN", None)
    own_dirs(settings)
    log.info("browser worker %s, engine %s", __version__, settings.engine)
    loop = asyncio.new_event_loop()
    asyncio.set_event_loop(loop)
    code = loop.run_until_complete(Worker(settings).run())
    log.info("worker exits with %d", code)
    # The worker has closed the browser, its driver and Xvfb itself. A library task that ignores cancellation must
    # not keep a throw-away container alive, so the loop's own teardown is skipped.
    logging.shutdown()
    sys.stdout.flush()
    sys.stderr.flush()
    os._exit(code)

"""Every op of design section 2: argument checks, timeouts, error mapping, streams."""

from __future__ import annotations

import asyncio
import contextlib
import logging
import re
import shutil
import threading
import time
from collections.abc import Awaitable, Callable, Coroutine
from typing import TYPE_CHECKING, Any

from . import profiles
from .engine_ops import EngineError, EngineOps, decode_files
from .protocol import KIND_FILE_CHUNK, KIND_PROFILE_CHUNK, KIND_SCREENSHOT, ErrorCode, OpError, Request
from .sites import site_of
from .streams import send_bytes, send_file

if TYPE_CHECKING:
    from .browser import BrowserSession
    from .config import Settings
    from .focus import FocusWatch
    from .live import LiveStream
    from .streams import InboundStreams
    from .xinput import XInput

log = logging.getLogger("worker.ops")

DEFAULT_TIMEOUT_S = 30.0
NAV_TIMEOUT_S = 45.0
STREAM_TIMEOUT_S = 300.0
OP_TIMEOUTS: dict[str, float] = {
    "page.navigate": NAV_TIMEOUT_S,
    "page.back": NAV_TIMEOUT_S,
    "page.forward": NAV_TIMEOUT_S,
    "page.reload": NAV_TIMEOUT_S,
    "tabs.open": NAV_TIMEOUT_S,
    "browser.launch": 90.0,
    "browser.close": 60.0,  # up to 30 s of it waiting for downloads (15 s by default)
    "profile.put": STREAM_TIMEOUT_S,
    "profile.get": STREAM_TIMEOUT_S,
    "downloads.get": STREAM_TIMEOUT_S,
    "upload": STREAM_TIMEOUT_S,
    "input.text": 60.0,
    # The fill engine's operations answer browser_timeout themselves after 15 s, as Paseo does.
    "engine.tabs": 20.0,
    "engine.new_tab": 20.0,
    "engine.close_tab": 20.0,
    "engine.evaluate": 20.0,
    "engine.reload": 20.0,
    "engine.snapshot": 20.0,
    "engine.upload": 20.0,
    "engine.protect": 20.0,
    "engine.begin": 20.0,
    "engine.end": 20.0,
}
STREAM_OPS = frozenset({"profile.put", "upload"})
# The fill engine's ops (engine_ops.py): main's Vault fill alone sends them, and their answers are not masked (app.py).
ENGINE_PREFIX = "engine."
MAX_DOWNLOAD_WAIT_S = 30.0
# Ops that have the browser alone (the lifecycle), and ops that share it with each other. A Vault fill is many engine
# ops: main holds the session alone for all of them (its own gate), and the person's input waits there too; the
# lifecycle waits for the fill's window to close (Gate.exclusive's hold).
EXCLUSIVE_OPS = frozenset({"browser.launch", "browser.close", "profile.get", "profile.put", "site.clear"})
UNGATED_OPS = frozenset({"downloads.list", "downloads.get", "live.keepalive"})
# Lifecycle ops that stop the page ops running instead of waiting for them (SR2 round 2, N-L1).
PREEMPTING_OPS = frozenset({"profile.get", "browser.close", "site.clear"})
# Page ops the person's screen stops when it opens (live.start): none of them may go on reading or acting on the page
# the person now uses (SR3 L3). Never a Vault fill, the lifecycle, downloads, the live view or the person's input.
SCREEN_STOPPED_PREFIXES = ("page.", "tabs.")
SCREEN_STOPPED_OPS = frozenset({"upload"})
MAX_STREAM = 1536 * 1024 * 1024
MAX_TEXT = 4096
MAX_PASTE = 8192  # one part of a paste: main passes parts of at most LivePastePartBytes (6000) on
MAX_TYPE = 20000
_FILE_NAME = re.compile(r"^[^/\\\x00]{1,200}$")


# ---------------------------------------------------------------- argument helpers


def _get(
    args: dict[str, Any], key: str, kind: type | tuple[type, ...], default: Any = None, required: bool = False
) -> Any:
    if key not in args or args[key] is None:
        if required:
            raise OpError(ErrorCode.BAD_REQUEST, f"{key} is required")
        return default
    value = args[key]
    if isinstance(value, bool) and kind in (int, float, (int, float)):
        raise OpError(ErrorCode.BAD_REQUEST, f"{key} has the wrong type")
    if not isinstance(value, kind):
        raise OpError(ErrorCode.BAD_REQUEST, f"{key} has the wrong type")
    return value


def _num(args: dict[str, Any], key: str, default: float, lo: float, hi: float) -> float:
    value = float(_get(args, key, (int, float), default))
    if not lo <= value <= hi:
        raise OpError(ErrorCode.BAD_REQUEST, f"{key} must be within {lo:g}..{hi:g}")
    return value


def _sent(sent: bool) -> dict[str, Any]:
    """The answer of a viewer's input: `dropped` when it would have reached the browser itself, not the page."""
    return {} if sent else {"dropped": True}


def _text(args: dict[str, Any], key: str, required: bool = True, limit: int = 4096) -> str:
    value: str = _get(args, key, str, "", required)
    if len(value) > limit:
        raise OpError(ErrorCode.TOO_LARGE, f"{key} is longer than {limit} characters")
    return value


def map_error(
    exc: BaseException, engine_errors: tuple[type[BaseException], ...], timeouts: tuple[type[BaseException], ...]
) -> OpError:
    if isinstance(exc, OpError):
        return exc
    if isinstance(exc, (TimeoutError, *timeouts)):
        return OpError(ErrorCode.TIMEOUT, "the op did not finish in time")
    if isinstance(exc, engine_errors):
        msg = str(getattr(exc, "message", "") or exc).split("\n", 1)[0].strip()
        low = msg.lower()
        if "has been closed" in low or "target closed" in low or "browser has disconnected" in low:
            return OpError(ErrorCode.NO_BROWSER, "the page or browser was closed")
        if "net::err_" in low or "ns_error" in low or "ns_binding" in low:
            m = re.search(r"(net::ERR_[A-Z_]+|NS_ERROR_[A-Z_]+|NS_BINDING_[A-Z_]+)", msg)
            return OpError(ErrorCode.NAVIGATION_FAILED, m.group(1) if m else "navigation failed")
        if "not attached to the dom" in low or "element is not attached" in low:
            return OpError(ErrorCode.STALE_REF, "the element is gone; take a new snapshot")
        return OpError(ErrorCode.INTERNAL, msg[:300] or type(exc).__name__)
    log.exception("unexpected error in op")
    return OpError(ErrorCode.INTERNAL, type(exc).__name__)


class Ops:
    def __init__(
        self,
        settings: Settings,
        session: BrowserSession,
        streams: InboundStreams,
        live: LiveStream,
        xinput: Callable[[], XInput],
        focus: FocusWatch,
        send_binary: Callable[[bytes], Awaitable[None]],
    ) -> None:
        self._s = settings
        self._b = session
        self._streams = streams
        self._live = live
        self._xinput = xinput
        self._focus = focus
        # The agent's clicks show in the live view as taps while its stream runs.
        session.taps = lambda: self._live.running
        # The person's input goes to the page one op at a time, in the order it came: a text typed at a person's
        # cadence takes a while, and the next key waits for it.
        self._input = asyncio.Lock()
        self._send = send_binary
        self._lifecycle = asyncio.Lock()
        self._baseline: dict[str, tuple[int, int]] | None = None  # the stores of the profile main put in
        # The page ops running now, and those live.start stopped (SR3 L3).
        self._page_ops: set[asyncio.Task[Any]] = set()
        self._screen_stopped: set[asyncio.Task[Any]] = set()
        # The fill engine's browser operations (engine_ops.py), for main's own fill engine only.
        self.engine = EngineOps(session)
        self._table: dict[str, Callable[[Request], Awaitable[dict[str, Any]]]] = {
            "profile.put": self.profile_put,
            "profile.get": self.profile_get,
            "site.clear": self.site_clear,
            "browser.launch": self.browser_launch,
            "browser.close": self.browser_close,
            "page.navigate": self.page_navigate,
            "page.back": lambda r: self._b.history("back", self._timeout(r)),
            "page.forward": lambda r: self._b.history("forward", self._timeout(r)),
            "page.reload": lambda r: self._b.history("reload", self._timeout(r)),
            "page.snapshot": self.page_snapshot,
            "page.screenshot": self.page_screenshot,
            "page.click": self.page_click,
            "page.hover": lambda r: self._b.hover(r.args.get("ref")),
            "page.drag": lambda r: self._b.drag(r.args.get("from_ref"), r.args.get("to_ref")),
            "page.type": self.page_type,
            "page.fill": self.page_fill,
            "page.select": self.page_select,
            "page.press": self.page_press,
            "page.scroll": self.page_scroll,
            "page.find": self.page_find,
            "page.wait": self.page_wait,
            "page.dialog": self.page_dialog,
            "tabs.list": lambda r: self._b.tabs(),
            "tabs.open": self.tabs_open,
            "tabs.select": lambda r: self._b.tab_select(r.args.get("index")),
            "tabs.close": lambda r: self._b.tab_close(r.args.get("index")),
            "engine.tabs": lambda r: self._engine(self.engine.list_tabs()),
            "engine.new_tab": lambda r: self._engine(self.engine.new_tab(r.args.get("url"))),
            "engine.close_tab": lambda r: self._engine(self.engine.close_tab(r.args.get("browserId"))),
            "engine.evaluate": lambda r: self._engine(
                self.engine.evaluate(r.args.get("browserId"), r.args.get("function"), r.args.get("ref"))
            ),
            "engine.reload": lambda r: self._engine(self.engine.reload(r.args.get("browserId"))),
            "engine.snapshot": self.engine_snapshot,
            "engine.upload": self.engine_upload,
            "engine.protect": self.engine_protect,
            "engine.begin": lambda r: self._engine_now(self.engine.begin),
            "engine.end": lambda r: self._engine_now(lambda: self.engine.end(r.args.get("browserId"))),
            "downloads.list": self.downloads_list,
            "downloads.get": self.downloads_get,
            "upload": self.upload,
            "live.start": self.live_start,
            "live.stop": self.live_stop,
            "live.keepalive": self.live_keepalive,
            "input.pointer": self.input_pointer,
            "input.wheel": self.input_wheel,
            "input.key": self.input_key,
            "input.text": self.input_text,
            "input.paste": self.input_paste,
        }

    def known(self, op: str) -> bool:
        return op in self._table

    def _timeout(self, req: Request) -> float:
        base = OP_TIMEOUTS.get(req.op, DEFAULT_TIMEOUT_S)
        t = req.args.get("timeout_ms")
        if isinstance(t, int | float) and not isinstance(t, bool) and t > 0 and req.op != "page.wait":
            return min(float(t) / 1000.0, base * 4)
        return base

    async def run(self, req: Request) -> dict[str, Any]:
        handler = self._table.get(req.op)
        if handler is None:
            raise OpError(ErrorCode.UNKNOWN_OP, f"unknown op {req.op[:60]}")
        timeout = self._timeout(req)
        if req.op == "page.wait":
            timeout = _num(req.args, "timeout_ms", 10000, 0, 30000) / 1000.0 + 5.0
        gate = self._b.gate
        guarded: contextlib.AbstractAsyncContextManager[Any]
        if req.op in UNGATED_OPS:
            guarded = contextlib.nullcontext()
        elif req.op in EXCLUSIVE_OPS:
            # A fill's window open now holds the op off (SR-B L2): its own time starts after the window.
            timeout += self._b.fill_left()
            guarded = gate.exclusive(preempt=req.op in PREEMPTING_OPS, hold=self._b.fill_left)
        else:
            guarded = gate.shared()

        async def gated() -> dict[str, Any]:
            async with guarded:
                return await handler(req)

        task = asyncio.current_task()
        stoppable = task is not None and (req.op.startswith(SCREEN_STOPPED_PREFIXES) or req.op in SCREEN_STOPPED_OPS)
        if stoppable and task is not None:
            self._page_ops.add(task)
        try:
            out = await asyncio.wait_for(gated(), timeout)
            self._b.note_tabs()
            return out
        except BaseException as exc:
            if isinstance(exc, asyncio.CancelledError) and not isinstance(exc, TimeoutError):
                if task is not None and task in gate.preempted:
                    gate.preempted.discard(task)
                    task.uncancel()
                    raise OpError(ErrorCode.BUSY, "stopped: the browser is being saved or closed") from None
                if task is not None and task in self._screen_stopped:
                    self._screen_stopped.discard(task)
                    task.uncancel()
                    raise OpError(ErrorCode.SCREEN_OPENED, "stopped: the person opened the browser's screen") from None
                raise
            raise map_error(exc, self._b.engine.error_types, self._b.engine.timeout_types) from exc
        finally:
            if task is not None:
                self._page_ops.discard(task)
                self._screen_stopped.discard(task)

    # ------------------------------------------------------------ profile and lifecycle

    async def profile_put(self, req: Request) -> dict[str, Any]:
        size = _get(req.args, "size", int)
        sha = _get(req.args, "sha256", str)
        had = bool(req.args.get("__had_chunks"))
        received = await self._streams.receive(req.id, size, sha, self._timeout(req), had)
        try:
            async with self._lifecycle:
                if self._b.running:
                    raise OpError(ErrorCode.BROWSER_RUNNING, "close the browser before putting a profile")
                try:
                    files = await asyncio.to_thread(
                        profiles.unpack, received.path, self._s.profile_dir, self._b.engine.layout, self._s.work
                    )
                    # What came in: a save leaves out first what grew since (a page cannot choose the victim).
                    self._baseline = await asyncio.to_thread(
                        profiles.measure, self._s.profile_dir, self._b.engine.layout
                    )
                except profiles.ProfileTooLarge as exc:
                    raise OpError(ErrorCode.TOO_LARGE, f"the profile was refused: {exc}") from exc
                except profiles.ProfileError as exc:
                    raise OpError(ErrorCode.BAD_REQUEST, f"the profile was refused: {exc}") from exc
        finally:
            with contextlib.suppress(OSError):
                received.path.unlink()
        return {"files": files, "size": received.size, "sha256": received.sha256}

    async def profile_get(self, req: Request) -> dict[str, Any]:
        # main's cap for the person's archive: the save is trimmed to fit it rather than refused
        max_bytes = int(_num(req.args, "max_bytes", profiles.MAX_ARCHIVE_BYTES, 1, profiles.MAX_ARCHIVE_BYTES))
        # How long running downloads may still take, within main's budget for a save: its downloads_wait_s, else
        # WORKER_DOWNLOAD_WAIT_S (15 s), at most 30 s. The rest are reported failed.
        wait = _num(
            req.args, "downloads_wait_s", min(self._s.download_wait_s, MAX_DOWNLOAD_WAIT_S), 0, MAX_DOWNLOAD_WAIT_S
        )
        async with self._lifecycle:
            if self._b.incognito:
                raise OpError(ErrorCode.INCOGNITO, "an incognito profile is never saved")
            if self._b.running:
                await self._b.close(wait_downloads_s=wait)
            root = self._s.profile_dir
            root.mkdir(parents=True, exist_ok=True)
            self._s.tmp_dir.mkdir(parents=True, exist_ok=True)
            out = self._s.tmp_dir / f"profile-{req.id}.tar.zst"
            layout = self._b.engine.layout
            try:
                try:
                    size, digest, files, trimmed = await asyncio.to_thread(
                        profiles.pack, root, out, layout, self._s.work, max_bytes, self._baseline
                    )
                except profiles.ProfileTooLarge as exc:
                    raise OpError(ErrorCode.TOO_LARGE, f"the profile cannot be saved: {exc}") from exc
                if trimmed:
                    log.warning("the profile was over its limits: %d stores were left out of the save", len(trimmed))
                sites = await asyncio.to_thread(layout.sites, root)
                sent_size, sent_digest = await send_file(self._send, KIND_PROFILE_CHUNK, req.id, out)
            finally:
                with contextlib.suppress(OSError):
                    out.unlink()
        if (sent_size, sent_digest) != (size, digest):
            raise OpError(ErrorCode.INTEGRITY, "the archive changed while it was sent")
        # `trimmed`: what was left out because the profile was over its limits (origins, or a store's name).
        return {"size": size, "sha256": digest, "files": files, "sites": sites, "trimmed": trimmed}

    async def site_clear(self, req: Request) -> dict[str, Any]:
        site = site_of(_text(req.args, "site", limit=2048))
        async with self._lifecycle:
            if self._b.running:
                raise OpError(ErrorCode.BROWSER_RUNNING, "site.clear runs before the browser starts")
            stats = await asyncio.to_thread(self._b.engine.layout.clear_site, self._s.profile_dir, site)
        return {"site": site, **stats}

    async def browser_launch(self, req: Request) -> dict[str, Any]:
        incognito = bool(_get(req.args, "incognito", bool, False))
        async with self._lifecycle:
            started = time.monotonic()
            try:
                out = await self._b.launch(incognito)
            except self._b.engine.error_types as exc:
                # The browser's own last words (a FATAL line) say more than "the browser was closed".
                lines = [x.strip() for x in str(exc).splitlines() if x.strip()]
                why = next((x for x in lines if "FATAL" in x or "Error" in x), lines[0] if lines else "")
                log.warning("the browser did not start: %s", why[:300])
                raise OpError(ErrorCode.INTERNAL, "the browser did not start: " + why[:300]) from exc
        out["launch_ms"] = int((time.monotonic() - started) * 1000)
        return out

    async def browser_close(self, req: Request) -> dict[str, Any]:
        async with self._lifecycle:
            await self._b.close(wait_downloads_s=self._s.download_wait_s)
        return {}

    # ------------------------------------------------------------ page

    async def page_navigate(self, req: Request) -> dict[str, Any]:
        return await self._b.navigate(req.args.get("url"), self._timeout(req))

    async def page_snapshot(self, req: Request) -> dict[str, Any]:
        max_chars = int(_num(req.args, "max_chars", 20000, 200, 400000))
        interactive = bool(_get(req.args, "interactive_only", bool, False))
        return await self._b.snapshot(max_chars, interactive, self._timeout(req))

    async def page_screenshot(self, req: Request) -> dict[str, Any]:
        quality = int(_num(req.args, "quality", 70, 10, 95))
        data, meta = await self._b.screenshot(quality)
        size, digest = await send_bytes(self._send, KIND_SCREENSHOT, req.id, data)
        meta.update(size=size, sha256=digest)
        return meta

    async def page_click(self, req: Request) -> dict[str, Any]:
        button = _get(req.args, "button", str, "left")
        if button not in ("left", "right", "middle"):
            raise OpError(ErrorCode.BAD_REQUEST, "button must be left, right or middle")
        count = int(_num(req.args, "count", 1, 1, 3))
        return await self._b.click(req.args.get("ref"), button, count)

    async def page_type(self, req: Request) -> dict[str, Any]:
        text = _text(req.args, "text", limit=MAX_TYPE)
        submit = bool(_get(req.args, "submit", bool, False))
        human = bool(_get(req.args, "human", bool, False))
        return await self._b.type(req.args.get("ref"), text, submit, human)

    async def page_fill(self, req: Request) -> dict[str, Any]:
        fields = _get(req.args, "fields", list, required=True)
        if not fields or len(fields) > 50:
            raise OpError(ErrorCode.BAD_REQUEST, "fields must hold 1..50 items")
        for f in fields:
            if not isinstance(f, dict) or not isinstance(f.get("value"), str | int | float | bool):
                raise OpError(ErrorCode.BAD_REQUEST, "each field needs a ref and a value")
            if len(str(f["value"])) > MAX_TYPE:
                raise OpError(ErrorCode.TOO_LARGE, "a field value is too long")
        return await self._b.fill(fields)

    async def page_select(self, req: Request) -> dict[str, Any]:
        values = _get(req.args, "values", (list, str), required=True)
        if isinstance(values, str):
            values = [values]
        if not values or len(values) > 100 or not all(isinstance(v, str) for v in values):
            raise OpError(ErrorCode.BAD_REQUEST, "values must be a list of strings")
        return await self._b.select(req.args.get("ref"), values)

    async def page_press(self, req: Request) -> dict[str, Any]:
        keys = _get(req.args, "keys", (list, str), required=True)
        if isinstance(keys, str):
            keys = [keys]
        if not keys or len(keys) > 50 or not all(isinstance(k, str) and 0 < len(k) <= 64 for k in keys):
            raise OpError(ErrorCode.BAD_REQUEST, "keys must be key names like Enter or Control+A")
        return await self._b.press(keys)

    async def page_scroll(self, req: Request) -> dict[str, Any]:
        dx = _num(req.args, "dx", 0, -100000, 100000)
        dy = _num(req.args, "dy", 0, -100000, 100000)
        ref = req.args.get("ref")
        if ref is None and not dx and not dy:
            raise OpError(ErrorCode.BAD_REQUEST, "give dx, dy or a ref")
        return await self._b.scroll(dx, dy, ref)

    async def page_find(self, req: Request) -> dict[str, Any]:
        return await self._b.find(_text(req.args, "text", limit=500), self._timeout(req))

    async def page_wait(self, req: Request) -> dict[str, Any]:
        timeout_s = _num(req.args, "timeout_ms", 10000, 0, 30000) / 1000.0
        text = _get(req.args, "text", str)
        ref = _get(req.args, "ref", str)
        url_contains = _get(req.args, "url_contains", str)
        state = _get(req.args, "state", str, "visible")
        if state not in ("visible", "hidden"):
            raise OpError(ErrorCode.BAD_REQUEST, "state must be visible or hidden")
        return await self._b.wait(text, ref, url_contains, state, timeout_s)

    async def page_dialog(self, req: Request) -> dict[str, Any]:
        accept = _get(req.args, "accept", bool, required=True)
        text = _get(req.args, "text", str)
        return await self._b.answer_dialog(bool(accept), text)

    async def tabs_open(self, req: Request) -> dict[str, Any]:
        return await self._b.tab_open(req.args.get("url"), self._timeout(req))

    # ------------------------------------------------------------ the fill engine and files

    async def _engine(self, call: Coroutine[Any, Any, dict[str, Any]]) -> dict[str, Any]:
        """An engine operation: its errors answer with Paseo's codes (browser_tab_not_found, browser_stale_ref,
        browser_timeout...), which main's engine maps as it maps Paseo's. No browser: no_browser (or crashed)."""
        if self._b.ctx is None:
            call.close()
            self._b.page()
        try:
            return await call
        except EngineError as exc:
            raise exc.op_error() from None

    async def _engine_now(self, call: Callable[[], dict[str, Any]]) -> dict[str, Any]:
        """A synchronous engine operation (begin, end): no browser answers no_browser."""
        if self._b.ctx is None:
            self._b.page()
        try:
            return call()
        except EngineError as exc:
            raise exc.op_error() from None

    async def engine_protect(self, req: Request) -> dict[str, Any]:
        args = dict(req.args)
        req.args.clear()  # the values live only in this call (main sends them as a secret frame)
        try:
            return await self._engine(
                self.engine.protect(args.get("browserId"), args.get("origin"), args.get("login"), args.get("password"))
            )
        finally:
            args.clear()

    async def engine_snapshot(self, req: Request) -> dict[str, Any]:
        quirks = _get(req.args, "quirks", bool, None)
        return await self._engine(self.engine.snapshot(req.args.get("browserId"), quirks))

    async def engine_upload(self, req: Request) -> dict[str, Any]:
        files = decode_files(req.args.get("files"))
        return await self._engine(self.engine.upload(req.args.get("browserId"), req.args.get("ref"), files))

    async def downloads_list(self, req: Request) -> dict[str, Any]:
        return self._b.downloads()

    async def downloads_get(self, req: Request) -> dict[str, Any]:
        info = self._b.download(req.args.get("id"))
        assert info.path is not None
        size, digest = await send_file(self._send, KIND_FILE_CHUNK, req.id, info.path)
        return {"id": info.id, "name": info.name, "mime": info.mime, "size": size, "sha256": digest}

    async def upload(self, req: Request) -> dict[str, Any]:
        name = _text(req.args, "file", limit=200)
        if not _FILE_NAME.match(name) or name in (".", ".."):
            raise OpError(ErrorCode.BAD_REQUEST, "file must be a plain file name")
        size = _get(req.args, "size", int)
        sha = _get(req.args, "sha256", str)
        had = bool(req.args.get("__had_chunks"))
        dest_dir = self._s.uploads_dir
        dest_dir.mkdir(parents=True, exist_ok=True)
        dest = dest_dir / name
        received = await self._streams.receive(req.id, size, sha, self._timeout(req), had)
        if received.size == 0 and size is None and dest.is_file():
            received.path.unlink()  # no bytes came: use the file a previous upload left
        else:
            shutil.move(str(received.path), dest)
        out = await self._b.upload(req.args.get("ref"), dest)
        out["sha256"] = received.sha256 if received.size else ""
        return out

    # ------------------------------------------------------------ live and input

    async def live_start(self, req: Request) -> dict[str, Any]:
        fps = _num(req.args, "fps", 8, 1, 30)
        quality = int(_num(req.args, "quality", 60, 10, 95))
        # The person's screen opens (or a viewer comes back): the page ops still running stop at once (SR3 L3). A
        # screen the person only watches (W0) leaves them running, and has no focus reports.
        watch = _get(req.args, "watch", bool, False)
        if watch:
            await self._focus.stop()
        else:
            for task in list(self._page_ops):
                if not task.done():
                    self._screen_stopped.add(task)
                    task.cancel()
        out = await self._live.start(fps, quality)
        if not watch:
            self._focus.start(lambda: self._live.running)
        return out

    async def live_keepalive(self, req: Request) -> dict[str, Any]:
        return self._live.keepalive()

    async def live_stop(self, req: Request) -> dict[str, Any]:
        await self._focus.stop()
        out = await self._live.stop()
        await self._b.note_shown()
        return out

    async def input_pointer(self, req: Request) -> dict[str, Any]:
        phase = _get(req.args, "phase", str, required=True)
        x = _num(req.args, "x", 0, 0, 1)
        y = _num(req.args, "y", 0, 0, 1)
        button = _get(req.args, "button", str, "left")
        self._live.keepalive()  # the viewer's input keeps the stream alive too
        async with self._input:
            if phase == "down":
                await self._b.note_typed()  # a click may send what was typed key by key
            sent = self._xinput().pointer(phase, x, y, button)
        if phase == "up":
            self._focus.kick()
        return _sent(sent)

    async def input_wheel(self, req: Request) -> dict[str, Any]:
        x = _num(req.args, "x", 0.5, 0, 1)
        y = _num(req.args, "y", 0.5, 0, 1)
        dx = _num(req.args, "dx", 0, -100000, 100000)
        dy = _num(req.args, "dy", 0, -100000, 100000)
        self._live.keepalive()
        async with self._input:  # its notches go apart in time: off the event loop
            return _sent(await asyncio.to_thread(self._xinput().wheel, x, y, dx, dy))

    async def input_key(self, req: Request) -> dict[str, Any]:
        phase = _get(req.args, "phase", str, "press")
        key = _text(req.args, "key", limit=64)
        code = _get(req.args, "code", str, "")
        mods = _get(req.args, "mods", list, [])
        if not all(isinstance(m, str) for m in mods):
            raise OpError(ErrorCode.BAD_REQUEST, "mods must be strings")
        self._live.keepalive()
        async with self._input:
            if phase in ("down", "press") and key in ("Enter", "Tab"):
                await self._b.note_typed()  # the key may send, or leave, what was typed key by key
            # A key outside the keyboard map waits for the browser to read the new map: off the event loop.
            sent = await asyncio.to_thread(self._xinput().key, phase, key, code, mods)
        if phase != "up":
            self._focus.kick()
        return _sent(sent)

    async def input_paste(self, req: Request) -> dict[str, Any]:
        """The person's paste in the live view, one part of it: inserted at once at the caret of the focused field.
        Answers focused, inserted and sent (BrowserSession.paste)."""
        text = _get(req.args, "text", str, required=True)
        if len(text.encode()) > MAX_PASTE:
            raise OpError(ErrorCode.TOO_LARGE, "a part of a paste is over 8 KiB")
        self._live.keepalive()
        async with self._input:
            out = await self._b.paste(text)
            if out["focused"]:
                await self._b.note_typed(text)
        self._focus.kick()
        return out

    async def input_text(self, req: Request) -> dict[str, Any]:
        text = _get(req.args, "text", str, required=True)
        if len(text.encode()) > MAX_TEXT:
            raise OpError(ErrorCode.TOO_LARGE, "text is over 4 KiB")
        self._live.keepalive()
        async with self._input:
            xi = self._xinput()
            stop = threading.Event()
            try:
                await asyncio.to_thread(xi.text, text, stop)
            except asyncio.CancelledError:
                stop.set()  # a save or close stopped this op: the thread stops typing too
                raise
            await self._b.note_typed(text)
        self._focus.kick()
        return {"typed": len(text)}

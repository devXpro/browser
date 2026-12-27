"""One browser session: the persistent context, its tabs, dialogs, downloads, and every page op."""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import io
import json
import logging
import math
import mimetypes
import re
import shutil
import time
import weakref
from collections.abc import AsyncIterator, Awaitable, Callable
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any, TypeVar

from PIL import Image

from . import memory
from . import snapshot as snap
from .engines import Engine, LaunchSpec
from .guard import GUARD_ON_DOCUMENT, Redactor
from .navguard import GuardProxy, NavGuard, Refusal
from .pacing import Pacing
from .protocol import ErrorCode, OpError
from .sites import origin_of

if TYPE_CHECKING:
    from playwright.async_api import (
        BrowserContext,
        Dialog,
        Download,
        ElementHandle,
        FileChooser,
        Frame,
        Locator,
        Page,
    )

    from .config import Settings

log = logging.getLogger("worker.browser")
T = TypeVar("T")
# A browser's tabs, for a restart: (each tab's address and, when the assistant put it there, the address to reopen;
# the active tab's index).
Tabs = tuple[list[tuple[str, str | None]], int]

ALLOWED_SCHEMES = ("http://", "https://")
# Paseo's dialog policy while it runs a command (dialog-handling.js), which the fill engine's page functions expect:
# during a Vault fill's window (fill_begin) a dialog is answered as it opens, so that no page function waits behind it.
FILL_DIALOGS = {"alert": True, "confirm": False, "prompt": False}
# The longest a fill's window stays open when main never closes it (a fill takes at most 45 s, its clear 5 s more).
FILL_WINDOW_S = 90.0
# Events that may carry a page's address or a download's name: while a fill's window is open they wait, for a value
# may be in them that the worker masks only once main handed it over (engine.protect); fill_end sends them.
HELD_IN_FILL = frozenset({"restarted", "download_started", "download_done"})
SETTLE_S = 3.0
# After text went into fields, the page's editors get this long to take it (or to put back their own copy of the text)
# before the fields are read back.
INPUT_SETTLE_S = 0.3
# Camoufox's trusted insert is a person's paste (Control+V, about 0.3 s). When the page refuses the paste, Camoufox
# types the text key by key at a person's rate instead (about 0.24 s a key: minutes for a long text, the 4pda case).
# A paste not done after this long is that typing: it is stopped and the text goes in through the fallback.
PASTE_WAIT_S = 2.0
# How an insert ended (BrowserSession._insert_text).
INSERT_DONE = "done"
INSERT_STOPPED = "stopped"
INSERT_FAILED = "failed"
INSERT_RUNNING = "running"
# browser_type with human: typing key by key stops this long after the op began, within the op's 30 s.
HUMAN_TYPE_BUDGET_S = 20.0
# The element a fill or type acts on (a label stands for its control, as Playwright retargets): its kind.
_TARGET_JS = r"""(e) => {
  if (e instanceof HTMLInputElement || e instanceof HTMLTextAreaElement || e instanceof HTMLSelectElement ||
      e.isContentEditable) return e;
  const l = e instanceof HTMLLabelElement ? e : e.closest('label');
  return (l && l.control) || e;
}"""
_INPUT_KIND_JS = (
    """(e) => {
  const t = ("""
    + _TARGET_JS
    + """)(e);
  const role = e.getAttribute('role') || '';
  if (t instanceof HTMLSelectElement) return 'select';
  if ((t instanceof HTMLInputElement && ['checkbox', 'radio'].includes(t.type)) || role === 'checkbox' ||
      role === 'switch') return 'check';
  if (t instanceof HTMLInputElement &&
      ['date', 'time', 'datetime-local', 'month', 'week', 'color', 'range'].includes(t.type)) return 'set';
  if (t instanceof HTMLInputElement || t instanceof HTMLTextAreaElement) return 'text';
  return t.isContentEditable ? 'rich' : 'other';
}"""
)
# Reads a text field back against the value meant for it: {length, expected, complete, reformatted?}, lengths in
# characters (code points). A field's value as the browser keeps it: line breaks as \n, and a single-line input holds
# none (a paste makes them spaces, a value set drops them). A field the page reformats (a mask: 50001 → 50-001, a
# phone's +48, upper case; a colour, a range's step, a date) holds the requested content when its letters and digits
# hold it, case aside, with at most 4 more: complete, reformatted. A contenteditable's rendered text must equal the
# value, its non-breaking spaces and trailing line breaks aside.
_READ_BACK_JS = (
    """(e, want) => {
  const t = ("""
    + _TARGET_JS
    + r""")(e);
  const cp = (s) => [...s].length;
  const alnum = (s) => s.replace(/[^\p{L}\p{N}]/gu, '').toLowerCase();
  if (t instanceof HTMLInputElement || t instanceof HTMLTextAreaElement) {
    let w = want.replace(/\r\n?/g, '\n');
    const v = t.value;
    if (t instanceof HTMLInputElement) {
      const stripped = w.replace(/\n/g, '');
      w = v === stripped || v.trim() === stripped.trim() ? stripped : w.replace(/\n/g, ' ');
    }
    const out = { length: cp(v), expected: cp(w), complete: v === w || v.trim() === w.trim() };
    if (!out.complete) {
      const a = alnum(v), b = alnum(w);
      const nums = (s) => (s.match(/\d+/g) || []).map(Number);
      const nv = nums(v), nw = nums(w);
      const set = t instanceof HTMLInputElement &&
        ['date', 'time', 'datetime-local', 'month', 'week', 'color', 'range'].includes(t.type);
      const range = set && t.type === 'range' && Math.abs(Number(v) - Number(w)) <= (Number(t.step) || 1);
      const same = set && (a === b || (nw.length > 0 && nw.every((n, i) => n === nv[i])));
      if (range || same || (b !== '' && a.includes(b) && cp(a) - cp(b) <= 4)) {
        out.complete = true;
        out.reformatted = true;
      }
    }
    return out;
  }
  const norm = (s) => s.replace(/\r\n?/g, '\n').replace(/ /g, ' ').replace(/\n+$/, '');
  const v = norm(t.innerText || '');
  const w = norm(want);
  return { length: cp(v), expected: cp(w), complete: v === w };
}"""
)
# The fallback, in the isolated world (nothing of it is the page's to see): a field's value through the native
# setter, then input and change events; a contenteditable's text as one insert into its whole selection. A value
# longer than the field's maxlength is left alone: the site's own limit stands. The field keeps the focus: a trusted
# no-op key follows (_check_texts), for editors that take the text on key events.
_SET_TEXT_JS = (
    """(e, v) => {
  const t = ("""
    + _TARGET_JS
    + r""")(e);
  if (t instanceof HTMLInputElement || t instanceof HTMLTextAreaElement) {
    v = v.replace(/\r\n?/g, '\n');
    if (t instanceof HTMLInputElement) v = v.replace(/\n/g, ' ');
    if (t.maxLength >= 0 && v.length > t.maxLength) return false;
    const proto = t instanceof HTMLInputElement ? HTMLInputElement.prototype : HTMLTextAreaElement.prototype;
    Object.getOwnPropertyDescriptor(proto, 'value').set.call(t, v);
    t.dispatchEvent(new Event('input', { bubbles: true }));
    t.dispatchEvent(new Event('change', { bubbles: true }));
    t.focus();
    return true;
  }
  if (!t.isContentEditable) return false;
  const doc = t.ownerDocument;
  t.focus();
  const r = doc.createRange();
  r.selectNodeContents(t);
  const sel = doc.getSelection();
  sel.removeAllRanges();
  sel.addRange(r);
  if (!doc.execCommand('insertText', false, v)) {
    t.textContent = v;
    t.dispatchEvent(new Event('input', { bubbles: true }));
  }
  return true;
}"""
)
# Takes the focus from the deepest focused element of e's document (into open shadow roots): Camoufox's typing of a
# refused paste checks that its field still has the focus before every key.
_BLUR_JS = """(e) => {
  let a = e.ownerDocument.activeElement;
  while (a && a.shadowRoot && a.shadowRoot.activeElement) a = a.shadowRoot.activeElement;
  if (a) a.blur();
}"""
# The live view's paste (BrowserSession.paste), in the isolated world: the focused editable field of this frame (into
# open shadow roots), or null; how many characters a field holds and how many its selection covers; and the fallback,
# text at the caret (a maxlength stands), the field focused again for the next part.
_FOCUSED_EDITABLE_JS = r"""() => {
  if (!document.hasFocus()) return null;
  let a = document.activeElement;
  while (a && a.shadowRoot && a.shadowRoot.activeElement) a = a.shadowRoot.activeElement;
  if (!a || a.disabled || a.readOnly) return null;
  if (a instanceof HTMLTextAreaElement) return a;
  if (a instanceof HTMLInputElement) {
    return ['text', 'search', 'url', 'tel', 'email', 'password', 'number'].includes(a.type) ? a : null;
  }
  return a.isContentEditable ? a : null;
}"""
_FIELD_LENGTH_JS = r"""(e) => {
  const cp = (s) => [...s].length;
  if (e instanceof HTMLInputElement || e instanceof HTMLTextAreaElement) {
    let sel = '';
    try { sel = e.value.slice(e.selectionStart ?? 0, e.selectionEnd ?? 0); } catch (_) { sel = ''; }
    return { length: cp(e.value), selected: cp(sel) };
  }
  const s = e.ownerDocument.getSelection();
  const inside = s && s.rangeCount && e.contains(s.getRangeAt(0).commonAncestorContainer);
  return { length: cp((e.innerText || '').replace(/\n+$/, '')), selected: inside ? cp(s.toString()) : 0 };
}"""
_INSERT_AT_CARET_JS = r"""(e, v) => {
  if (e instanceof HTMLInputElement || e instanceof HTMLTextAreaElement) {
    if (e instanceof HTMLInputElement) v = v.replace(/\n/g, ' ');
    let s = e.value.length, end = e.value.length;
    try { s = e.selectionStart ?? s; end = e.selectionEnd ?? end; } catch (_) { /* no caret in this type */ }
    if (e.maxLength >= 0 && e.value.length - (end - s) + v.length > e.maxLength) return false;
    try {
      e.setRangeText(v, s, end, 'end');
    } catch (_) {
      const proto = e instanceof HTMLInputElement ? HTMLInputElement.prototype : HTMLTextAreaElement.prototype;
      Object.getOwnPropertyDescriptor(proto, 'value').set.call(e, e.value + v);
    }
    e.focus();
    e.dispatchEvent(new Event('input', { bubbles: true }));
    e.dispatchEvent(new Event('change', { bubbles: true }));
    return true;
  }
  if (!e.isContentEditable) return false;
  e.focus();
  return e.ownerDocument.execCommand('insertText', false, v);
}"""
_SAFE_NAME = re.compile(r"[^A-Za-z0-9._ ()\-]+")
# Inputs whose values are never shown: passwords, payment card data and one-time codes (by autocomplete, or by a
# name, id, label or placeholder that clearly means a card number, a CVV/CVC or an SMS/OTP code).
_SENSITIVE_PRED = r"""(e) => {
  if (!(e instanceof HTMLInputElement || e instanceof HTMLTextAreaElement)) return false;
  if ((e.getAttribute('type') || '').toLowerCase() === 'password') return true;
  const ac = (e.getAttribute('autocomplete') || '').toLowerCase();
  if (/(^|\s)(cc-number|cc-csc|cc-exp|cc-exp-month|cc-exp-year|one-time-code)(\s|$)/.test(ac)) return true;
  const labels = e.labels ? Array.from(e.labels).map((l) => l.textContent || '') : [];
  const words = [e.name, e.id, e.getAttribute('aria-label'), e.getAttribute('placeholder'), ...labels]
    .join(' ').toLowerCase();
  return new RegExp([
    'card.?num', 'cardnumber', 'cc.?num', 'credit.?card', 'numer.?kart', 'nr.?kart',
    '\\bpin\\b', 'kod.?pin', 'blik', 'expir', 'exp.?date', 'data.?wa[zż]no', 'wa[zż]n[ay].?do', 'mm.?/.?(yy|rr)',
    'pesel', 'nr.?dowodu', 'numer.?dowodu', 'id.?number', 'passport', 'paszport',
    '\\bcvv2?\\b', '\\bcvc2?\\b', '\\bcsc\\b', 'security.?code', 'kod.?cvv', 'kod.?cvc', 'kod.?bezpiecze',
    '\\botp\\b', 'one.?time', 'sms.?code', 'kod.?sms', 'kod.?z.?sms', 'verification.?code', 'kod.?weryfik',
    '\\b2fa\\b', '\\bmfa\\b', '\\btotp\\b', 'auth.?code', 'kod.?autoryz', 'kod.?jednoraz',
    'password', 'passwd', 'has[lł]o',
  ].join('|')).test(words);
}"""
# Fields that hold a card, a CVV or a one-time code beyond doubt: by autocomplete, or by those words alone.
_CLEARLY_SENSITIVE_PRED = r"""(e) => {
  if (!(e instanceof HTMLInputElement || e instanceof HTMLTextAreaElement)) return false;
  const ac = (e.getAttribute('autocomplete') || '').toLowerCase();
  if (/(^|\s)(cc-number|cc-csc|cc-exp|cc-exp-month|cc-exp-year|one-time-code)(\s|$)/.test(ac)) return true;
  const labels = e.labels ? Array.from(e.labels).map((l) => l.textContent || '') : [];
  const words = [e.name, e.id, e.getAttribute('aria-label'), e.getAttribute('placeholder'), ...labels]
    .join(' ').toLowerCase();
  return /card.?num|cardnumber|cc.?num|numer.?kart|\bcvv2?\b|\bcvc2?\b|\bcsc\b|\botp\b|one.?time|sms.?code|kod.?sms/
    .test(words);
}"""
_MASKED_INPUT_VALUES_JS = (
    """() => {
  const sensitive = """
    + _SENSITIVE_PRED
    + """;
  const clearly = """
    + _CLEARLY_SENSITIVE_PRED
    + """;
  const shown = (e) => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
  const out = [];
  const walk = (root) => {
    for (const el of root.querySelectorAll('input, textarea')) {
      // What was typed or filled; a value the page shipped in its markup (a hidden field, a default) only in a
      // field that clearly holds a card, a CVV or a one-time code (a server-rendered one is still the person's).
      if (el.value && shown(el) && sensitive(el) && (el.value !== el.defaultValue || clearly(el))) out.push(el.value);
    }
    for (const el of root.querySelectorAll('*')) if (el.shadowRoot) walk(el.shadowRoot);
  };
  walk(document);
  return out;
}"""
)
_VISIBLE_TEXT_JS = """() => {
  const text = [document.title || ''];
  const fields = [];
  if (document.body) text.push(document.body.innerText || '');
  const walk = (root) => {
    for (const el of root.querySelectorAll('input, textarea')) {
      const t = (el.getAttribute('type') || '').toLowerCase();
      if (t === 'password' || t === 'hidden' || !el.value) continue;
      if (el.offsetWidth || el.offsetHeight || el.getClientRects().length) fields.push(el.value);
    }
    for (const n of root.querySelectorAll('*')) {
      if (n.shadowRoot) { text.push(n.shadowRoot.textContent || ''); walk(n.shadowRoot); }
    }
  };
  walk(document);
  return { text: text.join('\\n'), fields };
}"""
_IS_MASKED_INPUT_JS = _SENSITIVE_PRED
_FOCUSED_SENSITIVE_JS = (
    """() => {
  const sensitive = """
    + _SENSITIVE_PRED
    + """;
  const el = document.activeElement;
  return document.hasFocus() && el && sensitive(el) ? el.value : null;
}"""
)
# The focused field of one frame for the live view's keyboard (JK): its kind, input mode, Enter key and whether it
# takes a one-time code, and its box in the frame's viewport; never its value nor its length. `f` is null when the
# focus is not in this frame (or is in a child frame, which answers for itself), {editable: false} when it is on no
# field. vw and vh are the frame's viewport.
_FOCUS_JS = r"""() => {
  const out = { vw: innerWidth, vh: innerHeight, f: null };
  if (!document.hasFocus()) return out;
  let el = document.activeElement;
  while (el && el.shadowRoot && el.shadowRoot.activeElement) el = el.shadowRoot.activeElement;
  if (el instanceof HTMLIFrameElement || (el && el.tagName === 'FRAME')) return out;
  const TYPES = { text: 'text', email: 'email', password: 'password', number: 'number', tel: 'tel', url: 'url',
    search: 'search' };
  let kind = null;
  if (el instanceof HTMLInputElement) {
    if (!el.readOnly && !el.disabled && Object.hasOwn(TYPES, el.type)) kind = TYPES[el.type];
  } else if (el instanceof HTMLTextAreaElement) {
    if (!el.readOnly && !el.disabled) kind = 'textarea';
  } else if (el && (el.isContentEditable || ['textbox', 'searchbox'].includes(el.getAttribute('role')))) {
    kind = 'other';
  }
  if (!kind) { out.f = { editable: false }; return out; }
  const attr = (n) => (el.getAttribute(n) || '').trim().toLowerCase();
  const mode = attr('inputmode');
  const enter = attr('enterkeyhint');
  const r = el.getBoundingClientRect();
  out.f = { editable: true, kind,
    mode: ['none', 'text', 'decimal', 'numeric', 'tel', 'search', 'email', 'url'].includes(mode) ? mode : '',
    enter: ['enter', 'done', 'go', 'next', 'previous', 'search', 'send'].includes(enter) ? enter : '',
    otp: /(^|\s)one-time-code(\s|$)/.test(attr('autocomplete')),
    x: r.left, y: r.top, w: r.width, h: r.height };
  return out;
}"""
FOCUS_KINDS = frozenset({"text", "email", "password", "number", "tel", "url", "search", "textarea", "other"})
# The page's area on the display. The window sits at the display's top left; the page starts below whatever
# toolbar the window keeps (Camoufox's hidden one; none in Chrome's kiosk window). Firefox puts a page it has not laid
# out yet (a navigation's new page before its body comes) at 0, 0, inside the window's own bars: no place of a page,
# so null, and the live view keeps the area it knows (L1: for 2 s it showed the bars and shifted the person's input).
VIEWPORT_JS = """() => {
  const bars = outerHeight - innerHeight;
  if (typeof mozInnerScreenY !== "number") return [0, bars, innerWidth, innerHeight];
  if (mozInnerScreenY + 1 < bars) return null;
  return [mozInnerScreenX, mozInnerScreenY, innerWidth, innerHeight];
}"""
TITLE_MAX = 300
URL_MAX = 2048
DIALOG_MAX = 1024
MAX_TABS = 20  # more are closed as they open: the tab list stays small, and so does the browser
REOPEN_MAX = 5  # tabs a restart reopens, at most
REOPEN_TIMEOUT_S = 5
MAX_NOT_REOPENED = 20
SNAPSHOT_MAX_BYTES = 900 * 1024
NAV_TIMEOUT_MS = 45000  # a navigation open_page starts and does not await


def safe_name(name: str) -> str:
    base = _SAFE_NAME.sub("_", name.replace("/", "_").replace("\\", "_")).strip(" .")
    return (base or "download")[:150]


def check_url(url: Any) -> str:
    if not isinstance(url, str) or not url or len(url) > 8192:
        raise OpError(ErrorCode.BAD_URL, "url must be a string")
    u = url.strip()
    if u == "about:blank":
        return u
    if not u.lower().startswith(ALLOWED_SCHEMES):
        raise OpError(ErrorCode.BAD_URL, "only http and https URLs can be opened")
    return u


class Gate:
    """One browser, one writer: page ops share it; the browser's lifecycle has it alone, and a waiting one goes
    before page ops that come after it. A lifecycle op that preempts (a save, a close) stops the page ops that run
    (they are cancelled and answer `busy`), so it never waits behind a long navigation or wait; one that does not
    (a launch, the memory watchdog's restart) waits for them. A Vault fill is many engine ops that share it (main
    holds the session alone for all of them): `hold` keeps a lifecycle op off while a fill's window is open, so that
    it neither cancels nor cuts in between the fill's ops; it waits for the window to close (at most FILL_WINDOW_S)
    before it holds the page ops back."""

    def __init__(self) -> None:
        self._cond = asyncio.Condition()
        self._readers: set[asyncio.Task[Any]] = set()
        self._writer = False
        self._writers_waiting = 0
        self.preempted: weakref.WeakSet[asyncio.Task[Any]] = weakref.WeakSet()

    @contextlib.asynccontextmanager
    async def shared(self) -> AsyncIterator[None]:
        task = asyncio.current_task()
        assert task is not None
        async with self._cond:
            await self._cond.wait_for(lambda: not self._writer and self._writers_waiting == 0)
            self._readers.add(task)
        try:
            yield
        finally:
            async with self._cond:
                self._readers.discard(task)
                self._cond.notify_all()

    @contextlib.asynccontextmanager
    async def exclusive(self, preempt: bool = False, hold: Callable[[], float] | None = None) -> AsyncIterator[None]:
        async with self._cond:
            # hold: the seconds the fill's window has left. Every shared op that ends wakes this up (engine.end
            # closes the window); no await between the last look and the count below, so no window opens unseen.
            while hold is not None and (left := hold()) > 0:
                with contextlib.suppress(TimeoutError):
                    await asyncio.wait_for(self._cond.wait(), left)
            self._writers_waiting += 1
            try:
                if preempt:
                    for task in self._readers:
                        self.preempted.add(task)
                        task.cancel()
                await self._cond.wait_for(lambda: not self._writer and not self._readers)
            finally:
                self._writers_waiting -= 1
            self._writer = True
        try:
            yield
        finally:
            async with self._cond:
                self._writer = False
                self._cond.notify_all()


@dataclass
class DownloadInfo:
    id: str
    name: str
    url: str
    state: str = "in_progress"  # in_progress | done | failed
    path: Path | None = None
    size: int = 0
    sha256: str = ""
    error: str = ""
    download: Any = None
    task: asyncio.Task[None] | None = None
    received: int = 0  # bytes on disk while it runs
    refused: str = ""  # why the worker cancelled it

    @property
    def mime(self) -> str:
        return mimetypes.guess_type(self.name)[0] or "application/octet-stream"

    def public(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "id": self.id,
            "name": self.name,
            "url": self.url,
            "state": self.state,
            "mime": self.mime,
        }
        if self.state == "done":
            out.update(size=self.size, sha256=self.sha256)
        if self.error:
            out["error"] = self.error
        return out


@dataclass
class PendingDialog:
    dialog: Dialog
    type: str
    message: str
    default: str
    opened: float = field(default_factory=time.monotonic)

    def public(self) -> dict[str, Any]:
        return {"type": self.type, "message": self.message, "default": self.default}


class BrowserSession:
    def __init__(
        self,
        settings: Settings,
        engine: Engine,
        emit: Callable[..., None],
        capture_jpeg: Callable[[int], Awaitable[bytes]],
        live_running: Callable[[], bool] = lambda: False,
    ) -> None:
        self._s = settings
        self.engine = engine
        self._out = emit
        self._held: list[tuple[str, dict[str, Any]]] = []  # events HELD_IN_FILL that wait for the fill's end
        self._capture_jpeg = capture_jpeg
        self._live_running = live_running
        self.gate = Gate()
        self.crash_restarts = 0  # automatic relaunches after a crash, this session
        self.memory_restarts = 0  # restarts for memory, this session
        self._restarting = False
        self._memory_armed = True
        self._crash_tabs: Tabs | None = None  # the tabs a crashed browser had
        self._tabs_seen: Tabs = ([], 0)  # the tabs after the last op or page change
        # The tabs whose last top-level navigation the assistant made: (the address it asked for, where it landed).
        self._typed: dict[Page, tuple[str, str]] = {}
        self._crashed_tabs: set[Page] = set()  # renderers that died: their tabs are not reopened
        self._recover_wanted = False  # a crash restart is due; a launch or close by main calls it off
        self.pacing = Pacing(settings.pacing)
        # Dialogs that cut an op short so far (act answers at once with the dialog): an input op that saw one open
        # sends nothing more to the page.
        self._dialog_count = 0
        # Whether the agent's clicks go to the live view as taps (the worker's Ops: while the live stream runs).
        self.taps: Callable[[], bool] = lambda: False
        self.ctx: BrowserContext | None = None
        self.incognito = False
        self.crashed = False
        self._closing = False
        self._profile_dir: Path = settings.profile_dir
        self._pages: list[Page] = []
        self._active: Page | None = None
        self._dialogs: dict[Page, PendingDialog] = {}
        self._dialog_events: dict[Page, asyncio.Event] = {}
        self._downloads: dict[str, DownloadInfo] = {}
        self._download_seq = 0
        self._over_cap_told = False
        self._changed: dict[Page, asyncio.TimerHandle] = {}
        self._background: set[asyncio.Task[Any]] = set()
        self.redactor = Redactor()
        self.navguard = NavGuard(settings.module_url)
        self.proxy = GuardProxy(self.navguard)
        # Dialog type -> accept: dialogs answered as they open instead of held for page.dialog (the Paseo stand-in
        # answers them as Paseo does). None in the worker, which answers them so only during a fill (fill_begin).
        self.auto_dialogs: dict[str, bool] | None = None
        self._fill_until = 0.0  # the monotonic time a Vault fill's window closes by itself; 0 when none is open
        # Test-only launch options: the Paseo stand-in's (a HAR recording, extra prefs) and WORKER_TEST_SECURE_HOSTS's
        # prefs (app.py); never set in the hub.
        self.har_path: Path | None = None
        self.extra_prefs: dict[str, Any] | None = None

    # ------------------------------------------------------------ lifecycle

    @property
    def running(self) -> bool:
        return self.ctx is not None

    @property
    def profile_dir(self) -> Path:
        return self._profile_dir

    def _spawn(self, coro: Awaitable[T]) -> asyncio.Task[T]:
        task: asyncio.Task[T] = asyncio.ensure_future(coro)
        self._background.add(task)
        task.add_done_callback(self._background.discard)
        task.add_done_callback(_log_failure)
        return task

    async def launch(self, incognito: bool, fresh: bool = True) -> dict[str, Any]:
        """Starts the browser. `fresh=False` (a restart) starts an incognito one on the profile it had."""
        if self.ctx is not None:
            raise OpError(ErrorCode.BROWSER_RUNNING, "the browser is already running")
        if fresh:
            self._recover_wanted = False
            self._crash_tabs = None
        keep = not fresh and incognito and self.incognito and self._profile_dir != self._s.profile_dir
        self.incognito = incognito
        if incognito and not keep:
            self._profile_dir = self._s.work / f"incognito-{int(time.time() * 1000)}"
            if self._profile_dir.exists():
                shutil.rmtree(self._profile_dir)
        elif not incognito:
            self._profile_dir = self._s.profile_dir
        self._profile_dir.mkdir(parents=True, exist_ok=True)
        self._s.downloads_dir.mkdir(parents=True, exist_ok=True)
        self._s.home_dir.mkdir(parents=True, exist_ok=True)
        (self._s.home_dir / ".run").mkdir(mode=0o700, exist_ok=True)
        proxy_port = await self.proxy.start()
        spec = LaunchSpec(
            proxy_port=proxy_port,
            profile_dir=self._profile_dir,
            downloads_dir=self._s.downloads_dir / ".incoming",
            home_dir=self._s.home_dir,
            incognito=incognito,
            display=self._s.display,
            screen=(self._s.screen_w, self._s.screen_h),
            pacing=self._s.pacing,
            keep_identity=not fresh,
            har_path=self.har_path,
            prefs=self.extra_prefs,
        )
        spec.downloads_dir.mkdir(parents=True, exist_ok=True)
        ctx = await self.engine.launch(spec)
        self.ctx = ctx
        self.crashed = False
        self._closing = False
        ctx.on("page", self._on_page)
        ctx.on("close", lambda _c: self._on_context_closed())
        for page in list(ctx.pages):
            self._on_page(page, emit=False)
        await self.engine.after_launch(ctx, spec)
        if not self._pages:
            page = await ctx.new_page()
            if page not in self._pages:
                self._on_page(page, emit=False)
        # Keep exactly one blank tab at start, the window's own.
        for extra in self._pages[1:]:
            with contextlib.suppress(Exception):
                await extra.close()
        self._active = self._pages[0] if self._pages else None
        if self._active is not None:
            with contextlib.suppress(Exception):
                await self._active.bring_to_front()
        return {
            "engine": self.engine.name,
            "version": self.engine.version(),
            "incognito": incognito,
            **self.engine.info(),
        }

    async def close(self, wait_downloads_s: float = 0.0, keep: bool = False) -> None:
        """Closes the browser. Downloads still running get up to wait_downloads_s to finish; any that do not are
        reported failed, never dropped silently. `keep` (a restart): the Vault values stay masked and an incognito
        profile stays on disk."""
        if not keep:
            self._recover_wanted = False
            self._crash_tabs = None
        ctx = self.ctx
        if ctx is None:
            return
        await self.finish_downloads(wait_downloads_s)
        self._closing = True
        self._tabs_seen = ([], 0)
        try:
            await asyncio.wait_for(ctx.close(), 20)
        except Exception as exc:
            log.warning("browser close: %s", type(exc).__name__)
        finally:
            self._reset(keep_secrets=keep)
            if self.incognito and not keep:
                await asyncio.to_thread(shutil.rmtree, self._profile_dir, True)

    def _reset(self, keep_secrets: bool = False) -> None:
        self.ctx = None
        if keep_secrets:
            self.redactor.keep_vault()
        else:
            self.redactor.clear()
        self._pages.clear()
        self._active = None
        self._dialogs.clear()
        self._dialog_events.clear()
        for handle in self._changed.values():
            handle.cancel()
        self._changed.clear()

    def _refused_since(self, since: float) -> Refusal | None:
        return self.proxy.refused_since(since)

    async def _goto(self, page: Page, target: str, timeout_s: float) -> Any:
        """page.goto, with a refusal of the navigation guard (for the URL or any redirect) as address_refused."""
        started = time.monotonic()
        try:
            return await page.goto(target, wait_until="domcontentloaded", timeout=timeout_s * 1000)
        except self.engine.error_types:
            ref = self._refused_since(started)
            if ref is not None:
                with contextlib.suppress(Exception):
                    await page.wait_for_load_state("load", timeout=3000)
                raise OpError(ErrorCode.ADDRESS_REFUSED, f"navigation refused: {ref.host} is {ref.reason}") from None
            raise

    def _on_context_closed(self) -> None:
        if self._closing or self.ctx is None:
            return
        # A browser that dies closes its tabs first: they are taken as they were last seen.
        self._crash_tabs = self._tabs_seen
        self._reset(keep_secrets=True)
        if self._restarting:
            return  # a restart is on its way: it reopens these tabs
        if self.crash_restarts < self._s.crash_restarts:
            self.crash_restarts += 1
            self._restarting = self._recover_wanted = True
            self._spawn(self._recover())
            return
        self.crashed = True
        self._emit("crashed", what="browser", message="the browser exited")

    # ------------------------------------------------------------ restarts (crashes, memory)

    def _tab_urls(self) -> Tabs:
        tabs: list[tuple[str, str | None]] = []
        for p in self._pages:
            typed, landed = self._typed.get(p, ("", ""))
            reopen = typed if typed and p.url == landed and p not in self._crashed_tabs else None
            tabs.append((p.url, reopen))
        active = self._pages.index(self._active) if self._active in self._pages else 0
        return tabs, active

    def note_tabs(self) -> None:
        """After every op and page change: the tabs a crash restart reopens."""
        if self.ctx is not None and self._pages and not self._closing:
            self._tabs_seen = self._tab_urls()

    async def restart(self, reason: str) -> None:
        """Restarts the browser on the profile it has in the worker and reopens the tabs the assistant opened
        (where it put them, top-level only), then says so: `restarted {reason, tabs, not_reopened}`; the other tabs'
        addresses are in not_reopened, for the assistant to open again on purpose. The caller has the gate alone."""
        incognito = self.incognito
        if self.ctx is not None:
            tabs, active = self._tab_urls()
            await self.close(keep=True)
        else:
            tabs, active = self._crash_tabs or ([], 0)
        self._crash_tabs = None
        self._crashed_tabs.clear()
        await self.launch(incognito, fresh=False)
        reopened, left = await self._reopen(tabs, active)
        log.warning("the browser restarted (%s): %d tabs reopened, %d not", reason, reopened, len(left))
        self._emit("restarted", reason=reason, tabs=reopened, not_reopened=left)

    async def _reopen(self, tabs: list[tuple[str, str | None]], active: int) -> tuple[int, list[str]]:
        """Reopens the tabs the assistant put where they were, at most REOPEN_MAX, each with a short timeout. One
        that alone takes the memory past the re-arm mark is closed again: the tab that grew is not reopened."""
        left = [url for url, reopen in tabs if reopen is None and url.lower().startswith(ALLOWED_SCHEMES)]
        wanted = [(i, reopen) for i, (_, reopen) in enumerate(tabs) if reopen is not None]
        left += [tabs[i][0] for i, _ in wanted[REOPEN_MAX:]]
        reopened: list[tuple[int, Page]] = []
        for i, url in wanted[:REOPEN_MAX]:
            if self.ctx is None:
                break
            page = self._pages[0] if not reopened and self._pages else await self.ctx.new_page()
            self._on_page(page, emit=False)
            before = self._memory_share()
            with contextlib.suppress(Exception):
                await page.goto(url, wait_until="commit", timeout=REOPEN_TIMEOUT_S * 1000)
                self._typed[page] = (url, page.url)
            with contextlib.suppress(Exception):
                await page.wait_for_load_state("load", timeout=REOPEN_TIMEOUT_S * 1000)
            after = self._memory_share()
            mark = self._s.memory_rearm_at
            if after is not None and after >= mark and (before is None or before < mark):
                left.append(tabs[i][0])
                self._typed.pop(page, None)
                with contextlib.suppress(Exception):
                    if len(self._pages) > 1:
                        await page.close()
                    else:
                        await page.goto("about:blank", timeout=5000)
                continue
            reopened.append((i, page))
        at = next((p for i, p in reopened if i == active), reopened[0][1] if reopened else None)
        if at is not None and not at.is_closed():
            self._active = at
            with contextlib.suppress(Exception):
                await at.bring_to_front()
        return len(reopened), [self.clip(u, URL_MAX) for u in left[:MAX_NOT_REOPENED]]

    async def _recover(self) -> None:
        """After a crash: the browser starts again from its profile in the worker, instead of ending the session.
        The caller set _restarting."""
        try:
            async with self.gate.exclusive(preempt=True):
                if not self._recover_wanted:
                    return  # main closed or started the browser itself meanwhile
                self._recover_wanted = False
                try:
                    await self.restart("crash")
                except Exception as exc:
                    log.error("the browser did not start again after a crash: %s", type(exc).__name__)
                    with contextlib.suppress(Exception):
                        await self.close(keep=True)
                    self.crashed = True
                    self._emit("crashed", what="browser", message="the browser exited and did not start again")
        finally:
            self._restarting = False

    def _emit(self, ev: str, /, **fields: Any) -> None:
        """Sends an event to main; one of HELD_IN_FILL waits while a fill's window is open (fill_end sends it)."""
        if ev in HELD_IN_FILL and self.filling:
            self._held.append((ev, fields))
            return
        self._send_held()
        self._out(ev, **fields)

    def _send_held(self) -> None:
        """Sends the events that waited for a fill, once its window is closed: main's emit masks them then, with the
        fill's values known."""
        if self.filling or not self._held:
            return
        held, self._held = self._held, []
        for ev, fields in held:
            self._out(ev, **fields)

    def _memory_share(self) -> float | None:
        got = memory.usage(self._s.cgroup_dir)
        return None if got is None else got[0] / got[1]

    async def memory_check(self) -> None:
        """The watchdog's look at the container's memory. Past memory_restart_at of the limit, the browser restarts
        between ops: never while a Vault fill's window is open (a restart that comes during one waits for its end),
        the live view is open or a download runs. It does again only once the usage fell under memory_rearm_at (a
        restart that does not help is not repeated)."""
        got = memory.usage(self._s.cgroup_dir)
        if got is None or self.ctx is None or self._restarting:
            return
        share = got[0] / got[1]
        if not self._memory_armed:
            self._memory_armed = share < self._s.memory_rearm_at
            return
        busy = self.filling or self._live_running() or any(d.state == "in_progress" for d in self._downloads.values())
        if share < self._s.memory_restart_at or busy:
            return
        self._restarting = True
        try:
            async with self.gate.exclusive(hold=self.fill_left):  # running ops finish first, a fill's window too
                if self.ctx is None or self._live_running():
                    return
                self._memory_armed = False
                if self.memory_restarts >= self._s.memory_restarts:
                    # A page that fills the memory again after every restart: the browser stops, cleanly (its
                    # profile written), and main ends the session as a release, with a save.
                    log.error("memory at %.0f %% of the limit again: the browser stops", share * 100)
                    await self.close()
                    self._emit("stopped", reason="memory")
                    return
                self.memory_restarts += 1
                log.warning("memory at %.0f %% of the limit: the browser restarts", share * 100)
                try:
                    await self.restart("memory")
                except Exception as exc:
                    log.error("the browser did not start again after a memory restart: %s", type(exc).__name__)
                    with contextlib.suppress(Exception):
                        await self.close(keep=True)
                    self.crashed = True
                    self._emit("crashed", what="browser", message="the browser did not start again")
        finally:
            self._restarting = False

    # ------------------------------------------------------------ pages and events

    def _on_page(self, page: Page, emit: bool = True) -> None:
        if page in self._pages:
            return
        if len(self._pages) >= MAX_TABS:
            log.warning("a page opened past %d tabs: closed", MAX_TABS)
            self._spawn(page.close())
            return
        self._pages.append(page)
        self._dialog_events[page] = asyncio.Event()

        def on_dialog(d: Dialog) -> None:
            self._on_dialog(page, d)

        def on_download(d: Download) -> None:
            self._download_seq += 1
            info = DownloadInfo(
                id=f"d{self._download_seq}",
                name=safe_name(d.suggested_filename),
                url=self.clip(d.url, URL_MAX, d.page),
                download=d,
            )
            if self._download_seq > self._s.downloads_max:
                if self._over_cap_told:
                    # Past the cap and already told once: cancelled, neither listed nor reported (no flood).
                    self._spawn(_cancel_download(d))
                    return
                self._over_cap_told = True
                info.refused = f"more than {self._s.downloads_max} downloads in this session"
            self._downloads[info.id] = info
            self._emit("download_started", id=info.id, name=info.name, url=info.url, mime=info.mime, state=info.state)
            info.task = self._spawn(self._on_download(info))

        def on_navigated(fr: Frame) -> None:
            if fr == page.main_frame:
                self._changed_soon(page)

        def on_load(_p: Page) -> None:
            self._changed_soon(page)
            if self.redactor.passwords(page):
                self._spawn(self._reguard(page))

        def on_close(_p: Page) -> None:
            self._on_page_closed(page)

        def on_crash(_p: Page) -> None:
            # A tab's renderer died (most often killed for memory): the browser restarts, at most crash_restarts
            # times a session; past that the tab stays crashed.
            self._crashed_tabs.add(page)
            if not self._closing and not self._restarting and self.crash_restarts < self._s.crash_restarts:
                self.crash_restarts += 1
                self._restarting = self._recover_wanted = True
                self._spawn(self._recover())
                return
            self._emit(
                "page_changed", tab=self._index(page), url=self.clip(page.url, URL_MAX, page), title="", crashed=True
            )

        page.on("dialog", on_dialog)
        page.on("download", on_download)
        page.on("filechooser", self._on_filechooser)
        page.on("framenavigated", on_navigated)
        page.on("load", on_load)
        page.on("close", on_close)
        page.on("crash", on_crash)
        if emit:
            # A tab the page opened (target=_blank, window.open) comes to the front, as it does for a person.
            self._active = page
            self._changed_soon(page)

    def clip(self, value: str, limit: int, page: Any = None) -> str:
        """A page-set string, masked (Vault values; with `page`, that tab's seen values too) and then cut."""
        v = str(self.redactor.redact(value or "", page))
        return v if len(v) <= limit else v[: limit - 1] + "…"

    def _index(self, page: Page) -> int:
        try:
            return self._pages.index(page)
        except ValueError:
            return -1

    def _on_page_closed(self, page: Page) -> None:
        self.redactor.drop_page(page)
        self._typed.pop(page, None)
        if page in self._pages:
            self._pages.remove(page)
        self._dialogs.pop(page, None)
        self._dialog_events.pop(page, None)
        handle = self._changed.pop(page, None)
        if handle:
            handle.cancel()
        if self._active is page:
            self._active = self._pages[-1] if self._pages else None
            if self._active is not None:
                self._changed_soon(self._active)

    def _changed_soon(self, page: Page) -> None:
        """page_changed, debounced per tab, for the active tab only."""
        old = self._changed.pop(page, None)
        if old:
            old.cancel()
        loop = asyncio.get_running_loop()
        self._changed[page] = loop.call_later(0.25, lambda: self._spawn(self._emit_changed(page)))

    async def _emit_changed(self, page: Page) -> None:
        self._changed.pop(page, None)
        if page.is_closed() or page is not self._active:
            return
        self.note_tabs()
        title = ""
        with contextlib.suppress(Exception):
            title = await asyncio.wait_for(page.title(), 2)
        with contextlib.suppress(Exception):
            await self._password_values(page)
        self._emit(
            "page_changed",
            tab=self._index(page),
            url=self.clip(page.url, URL_MAX, page),
            title=self.clip(title, TITLE_MAX, page),
            tabs=len(self._pages),
        )

    def _on_dialog(self, page: Page, dialog: Dialog) -> None:
        if dialog.type == "beforeunload":
            self._spawn(dialog.accept())
            return
        policy = self.auto_dialogs if self.auto_dialogs is not None else FILL_DIALOGS if self.filling else None
        if policy is not None:
            self._spawn(_answer_dialog(dialog, policy))
            return
        pending = PendingDialog(
            dialog=dialog,
            type=dialog.type,
            message=self.clip(dialog.message, DIALOG_MAX, page),
            default=self.clip(dialog.default_value, DIALOG_MAX, page),
        )
        self._dialogs[page] = pending
        self._dialog_count += 1
        ev = self._dialog_events.get(page)
        if ev is not None:
            ev.set()
        self._emit("dialog_opened", tab=self._index(page), **pending.public())

    def _on_filechooser(self, chooser: FileChooser) -> None:
        # Listening intercepts the native picker; a chooser nobody asked for is left unanswered.
        return None

    def _download_refusal(self, info: DownloadInfo, size: int) -> str:
        """Why a download of this size must stop: its own cap, the session's bytes, or the room kept in /work."""
        if size > self._s.download_max_bytes:
            return f"the download is larger than {_amount(self._s.download_max_bytes)}"
        others = sum(d.size if d.state == "done" else d.received for d in self._downloads.values() if d is not info)
        if others + size > self._s.downloads_total_bytes:
            return f"the session's downloads are over {_amount(self._s.downloads_total_bytes)}"
        with contextlib.suppress(OSError):
            if shutil.disk_usage(self._s.work).free < self._s.work_reserve_bytes:
                return "no room is left for downloads"
        return ""

    async def _watch_download(self, info: DownloadInfo) -> None:
        """Measures a running download on disk and cancels it once it is refused."""
        try:
            base = Path(info.download._impl_obj._artifact.absolute_path)
        except Exception:  # the engine's download object has no file path: only the finished size is checked
            return
        while info.state == "in_progress" and not info.refused:
            await asyncio.sleep(0.2)
            info.received = await asyncio.to_thread(_partial_size, base)
            info.refused = self._download_refusal(info, info.received)
        if info.refused:
            with contextlib.suppress(Exception):
                await asyncio.wait_for(info.download.cancel(), 5)

    async def _on_download(self, info: DownloadInfo) -> None:
        download: Download = info.download
        did = info.id
        dest_dir = self._s.downloads_dir / did
        watch = self._spawn(self._watch_download(info))
        try:
            if info.refused:
                with contextlib.suppress(Exception):
                    await asyncio.wait_for(download.cancel(), 5)
            failure = await download.failure()
            if not info.refused and not failure:
                src = Path(await download.path())
                info.refused = self._download_refusal(info, (await asyncio.to_thread(src.stat)).st_size)
            if info.refused:
                raise OpError(ErrorCode.TOO_LARGE, info.refused)
            if failure:
                raise OpError(ErrorCode.INTERNAL, "download failed: " + failure[:200])
            dest_dir.mkdir(parents=True, exist_ok=True)
            dest = dest_dir / info.name
            await asyncio.to_thread(shutil.move, src, dest)
            size, digest = await asyncio.to_thread(_hash_file, dest)
            info.path, info.size, info.sha256, info.state = dest, size, digest, "done"
            self._emit(
                "download_done", id=did, name=info.name, mime=info.mime, size=size, sha256=digest, state="done", ok=True
            )
        except Exception as exc:
            if info.state == "in_progress":
                info.state = "failed"
                info.error = exc.message if isinstance(exc, OpError) else type(exc).__name__
                self._emit("download_done", id=did, name=info.name, state="failed", ok=False, error=info.error)
            with contextlib.suppress(Exception):
                await download.delete()
        finally:
            watch.cancel()
            info.received = 0

    async def finish_downloads(self, timeout_s: float) -> None:
        running = [d for d in self._downloads.values() if d.state == "in_progress" and d.task is not None]
        if running and timeout_s > 0:
            await asyncio.wait([d.task for d in running if d.task is not None], timeout=timeout_s)
        for d in running:
            if d.state != "in_progress":
                continue
            d.state = "failed"
            d.error = "the browser closed before the download finished"
            if d.task is not None:
                d.task.cancel()
            with contextlib.suppress(Exception):
                await asyncio.wait_for(d.download.cancel(), 5)
            self._emit("download_done", id=d.id, name=d.name, state="failed", ok=False, error=d.error)

    # ------------------------------------------------------------ helpers

    def page(self) -> Page:
        if self.ctx is None:
            raise OpError(ErrorCode.CRASHED if self.crashed else ErrorCode.NO_BROWSER, "the browser is not running")
        if self._active is None or self._active.is_closed():
            raise OpError(ErrorCode.NOT_FOUND, "no open tab")
        return self._active

    def ref(self, ref: Any) -> Locator:
        if not isinstance(ref, str) or not snap.REF_RE.match(ref):
            raise OpError(ErrorCode.BAD_REQUEST, "ref must look like e12 or f1e3")
        return self.page().locator(f"aria-ref={ref}")

    async def _resolve(self, ref: Any) -> Locator:
        loc = self.ref(ref)
        try:
            n = await loc.count()
        except Exception as exc:
            raise OpError(ErrorCode.STALE_REF, "ref not found; take a new snapshot") from exc
        if n == 0:
            raise OpError(ErrorCode.STALE_REF, "ref not found; take a new snapshot")
        return loc

    def _check_no_dialog(self, page: Page) -> None:
        if page in self._dialogs:
            raise OpError(ErrorCode.BUSY, "a dialog is open; answer it with page.dialog first")

    async def _state(self, page: Page) -> dict[str, Any]:
        title = ""
        with contextlib.suppress(Exception):
            title = await asyncio.wait_for(page.title(), 3)
        # A card number or code typed a moment ago may already sit in the title or the URL: learn it first.
        with contextlib.suppress(Exception):
            await self._password_values(page)
        return {
            "url": self.clip(page.url, URL_MAX, page),
            "title": self.clip(title, TITLE_MAX, page),
            "tab": self._index(page),
            "tabs": len(self._pages),
        }

    async def _settle(self, page: Page) -> None:
        with contextlib.suppress(Exception):
            await page.wait_for_load_state("domcontentloaded", timeout=SETTLE_S * 1000)

    async def act(self, page: Page, action: Callable[[], Awaitable[Any]]) -> dict[str, Any]:
        """Runs an input action; if it opens a dialog, answers at once with the dialog (the action finishes in the
        background once the dialog is answered)."""
        self._check_no_dialog(page)
        ev = self._dialog_events.setdefault(page, asyncio.Event())
        ev.clear()
        started = time.monotonic()
        task = asyncio.ensure_future(action())
        waiter = asyncio.ensure_future(ev.wait())
        try:
            done, _ = await asyncio.wait({task, waiter}, return_when=asyncio.FIRST_COMPLETED)
        except BaseException:
            task.cancel()
            waiter.cancel()
            raise
        if task in done:
            waiter.cancel()
            task.result()
            await self._settle(page)
            # A click may have opened a tab, which is now the active one.
            active = self._active if self._active is not None and not self._active.is_closed() else page
            out = await self._state(active)
            ref = self._refused_since(started)
            if ref is not None:
                out["refused"] = {"code": ErrorCode.ADDRESS_REFUSED, "host": ref.host, "reason": ref.reason}
            return out
        self._background.add(task)
        task.add_done_callback(self._background.discard)
        task.add_done_callback(lambda t: t.cancelled() or t.exception())
        pending = self._dialogs.get(page)
        out = (
            await self._state(page)
            if pending is None
            else {"url": self.clip(page.url, URL_MAX, page), "tab": self._index(page)}
        )
        if pending is not None:
            out["dialog"] = pending.public()
        return out

    # ------------------------------------------------------------ navigation

    async def navigate(self, url: Any, timeout_s: float) -> dict[str, Any]:
        target = check_url(url)
        page = self.page()
        self._check_no_dialog(page)
        await self.pacing.pause()
        resp = None
        for attempt in (1, 2):
            try:
                resp = await self._goto(page, target, timeout_s)
                break
            except self.engine.error_types as exc:
                # A navigation still in flight (an error page, a site's own redirect) may cut ours short: once,
                # let it land and go again. Any other failure waits for the error page to settle, then stands.
                interrupted = "interrupted by another navigation" in str(exc)
                with contextlib.suppress(Exception):
                    await page.wait_for_load_state("load", timeout=3000)
                if not interrupted or attempt == 2:
                    raise
        with contextlib.suppress(Exception):
            await page.wait_for_load_state("load", timeout=min(5000, timeout_s * 500))
        self._typed[page] = (target, page.url)
        out = await self._state(page)
        if resp is not None:
            out["status"] = resp.status
        return out

    async def history(self, which: str, timeout_s: float) -> dict[str, Any]:
        page = self.page()
        self._check_no_dialog(page)
        await self.pacing.pause()
        ms = timeout_s * 1000
        # "commit": a page restored from the back-forward cache never fires DOMContentLoaded again (Chromium).
        if which == "back":
            await page.go_back(wait_until="commit", timeout=ms)
        elif which == "forward":
            await page.go_forward(wait_until="commit", timeout=ms)
        else:
            await page.reload(wait_until="commit", timeout=ms)
        await self._settle(page)
        return await self._state(page)

    # ------------------------------------------------------------ reading

    async def _password_values(self, page: Page) -> list[str]:
        """Values of password, card and one-time-code fields in every frame. They are remembered for the tab, so
        they stay masked in every text the worker returns and screenshots are withheld while they show."""

        if page in self._dialogs:
            return []  # a page under a dialog cannot be read

        async def one(frame: Frame) -> list[str]:
            try:
                got = await asyncio.wait_for(frame.evaluate(_MASKED_INPUT_VALUES_JS), 2)
            except Exception:
                return []
            return [v for v in got if isinstance(v, str)] if isinstance(got, list) else []

        values = [v for found in await asyncio.gather(*(one(f) for f in page.frames)) for v in found]
        for v in values:
            self.redactor.add(page, v, origin_of(page.url), False, min_len=4, vault=False)
        return values

    async def note_typed(self, text: str = "") -> None:
        """What the person typed through the live view into a password, card or code field becomes a held value of
        that tab: the focused field's whole value, and a typed run of 3+ characters. Called after input.text, and
        before the keys and clicks that end typing (Enter, Tab, a click), so key-by-key typing is caught too."""
        page = self._active
        if page is None or page.is_closed() or page in self._dialogs:
            return

        async def focused(frame: Frame) -> Any:
            try:
                return await asyncio.wait_for(frame.evaluate(_FOCUSED_SENSITIVE_JS), 1)
            except Exception:
                return None

        for value in await asyncio.gather(*(focused(f) for f in page.frames)):
            if isinstance(value, str) and value:
                origin = origin_of(page.url)
                self.redactor.add(page, value, origin, False, min_len=4, vault=False)
                if len(text) >= 3:
                    self.redactor.add(page, text, origin, False, min_len=3, vault=False)
                return

    async def focus(self) -> dict[str, Any] | None:
        """Where the active tab's focus is, for the person's keyboard in the live view (JK): {"editable": False}, or
        the field's kind, input mode, Enter key, one-time-code flag and box (0..1 of the page's area), read in the
        isolated world of every frame. Never a value nor its length. None when it cannot be told now (no tab, a
        dialog, a frame that did not answer)."""
        page = self._active
        if page is None or page.is_closed() or page in self._dialogs:
            return None

        async def one(frame: Frame) -> Any:
            try:
                return await asyncio.wait_for(frame.evaluate(_FOCUS_JS), 1)
            except Exception:
                return None

        frames = list(page.frames)
        got = await asyncio.gather(*(one(f) for f in frames))
        top = got[frames.index(page.main_frame)] if page.main_frame in frames else None
        if not isinstance(top, dict) or not all(_num(top.get(k)) and top[k] > 0 for k in ("vw", "vh")):
            return None
        for frame, read in zip(frames, got, strict=True):
            if not isinstance(read, dict) or not isinstance(f := read.get("f"), dict):
                continue
            if f.get("editable") is not True:
                return {"editable": False}
            if f.get("kind") not in FOCUS_KINDS or not all(_num(f.get(k)) for k in ("x", "y", "w", "h")):
                return None
            x, y = f["x"], f["y"]
            if frame != page.main_frame:  # the frame's own viewport: where the frame sits on the page
                try:
                    el = await asyncio.wait_for(frame.frame_element(), 1)
                    box = await asyncio.wait_for(el.bounding_box(), 1)
                    await el.dispose()
                except Exception:
                    return None
                if box is None:
                    return None
                x, y = x + box["x"], y + box["y"]
            vw, vh = top["vw"], top["vh"]
            left, right = _unit(x / vw), _unit((x + f["w"]) / vw)
            up, down = _unit(y / vh), _unit((y + f["h"]) / vh)
            out: dict[str, Any] = {
                "editable": True,
                "kind": f["kind"],
                "otp": f.get("otp") is True,
                "x": left,
                "y": up,
                "w": round(right - left, 4),
                "h": round(down - up, 4),
            }
            for k in ("mode", "enter"):
                if isinstance(f.get(k), str) and f[k]:
                    out[k] = f[k]
            return out
        # No frame has a field focused; one that did not answer may have.
        return {"editable": False} if all(isinstance(r, dict) for r in got) else None

    async def note_shown(self) -> None:
        """At the end of a hand-off: every value the person left in a password, card or code field of any tab is
        held for that tab."""
        for page in list(self._pages):
            if not page.is_closed():
                await self._password_values(page)

    async def _is_password_ref(self, page: Page, ref: str) -> bool:
        loc = page.locator(f"aria-ref={ref}")
        return bool(await asyncio.wait_for(loc.evaluate(_IS_MASKED_INPUT_JS, timeout=2000), 3))

    async def masked_tree(self, page: Page, timeout_s: float) -> str:
        tree = await page.aria_snapshot(mode="ai", timeout=timeout_s * 1000)
        values = await self._password_values(page)
        values += sorted(self.redactor.values(page))
        masked = await snap.mask_passwords(tree, lambda r: self._is_password_ref(page, r), values)
        return snap.neutralise(masked)

    async def snapshot(self, max_chars: int, interactive_only: bool, timeout_s: float) -> dict[str, Any]:
        page = self.page()
        self._check_no_dialog(page)
        tree = await self.masked_tree(page, timeout_s)
        if interactive_only:
            tree = snap.interactive_only(tree)
        tree, truncated = snap.truncate(tree, max_chars)
        while len(json.dumps(tree).encode()) > SNAPSHOT_MAX_BYTES:  # main reads at most 1 MiB per message
            tree, truncated = snap.truncate(tree, len(tree) * 4 // 5)[0], True
        out = await self._state(page)
        out.update(tree=tree, truncated=truncated)
        return out

    async def find(self, text: str, timeout_s: float) -> dict[str, Any]:
        page = self.page()
        self._check_no_dialog(page)
        tree = await self.masked_tree(page, timeout_s)
        matches, count = snap.find(tree, text)
        out = await self._state(page)
        out.update(matches=matches, count=count)
        return out

    async def _shows_credential(self, page: Page) -> bool:
        """Whether the tab's visible text (title, rendered text, text fields) holds a value filled from Vault.
        Fails closed: a frame whose text cannot be read counts as showing it."""
        await self._password_values(page)
        values = self.redactor.values(page)
        if not values:
            return False
        if self._dialogs.get(page) is not None:
            return True  # the page cannot be read while a dialog is open
        long_values = [v for v in values if len(v) >= 3]
        for frame in page.frames:
            try:
                seen = await asyncio.wait_for(frame.evaluate(_VISIBLE_TEXT_JS), 5)
            except Exception:
                if frame.is_detached():
                    continue
                return True
            text = seen.get("text", "") if isinstance(seen, dict) else ""
            fields = seen.get("fields", []) if isinstance(seen, dict) else []
            if any(v in text for v in long_values) or any(f in values for f in fields):
                return True
        return False

    async def screenshot(self, quality: int) -> tuple[bytes, dict[str, Any]]:
        page = self.page()
        if await self._shows_credential(page):
            # Snapshots stay available (with the value masked); pixels cannot be masked.
            raise OpError(ErrorCode.CREDENTIAL_VISIBLE, "screenshot withheld: the page shows a filled credential")
        source = "page"
        data: bytes
        try:
            if page in self._dialogs:
                raise OpError(ErrorCode.BUSY, "dialog open")
            data = await page.screenshot(type="jpeg", quality=quality, timeout=15000)
        except Exception:
            data = await self._capture_jpeg(quality)
            source = "display"
        with Image.open(io.BytesIO(data)) as img:
            w, h = img.size
        out = await self._state(page)
        out.update(mime="image/jpeg", width=w, height=h, source=source)
        return data, out

    async def viewport(self) -> tuple[int, int, int, int] | None:
        """Where the active tab's page sits on the display, (x, y, width, height) in display pixels: the live view
        captures that area only and maps the viewer's input into it. None while no page answers (no browser, a
        dialog open, a busy page, a page not laid out yet); the live view then keeps the area it had."""
        page = self._active
        if self.ctx is None or page is None or page in self._dialogs or page.is_closed():
            return None
        try:
            got = await asyncio.wait_for(page.evaluate(VIEWPORT_JS), 2.0)
        except Exception:
            return None
        if not (isinstance(got, list) and len(got) == 4 and all(isinstance(v, int | float) for v in got)):
            return None
        sw, sh = self._s.screen_w, self._s.screen_h
        x, y = max(0, min(int(got[0]), sw - 1)), max(0, min(int(got[1]), sh - 1))
        w, h = min(int(got[2]), sw - x), min(int(got[3]), sh - y)
        if w < sw // 2 or h < sh // 2:
            return None  # not a page area the window can hold: keep the one known
        return x, y, w, h

    async def wait(
        self, text: str | None, ref: str | None, url_contains: str | None, state: str, timeout_s: float
    ) -> dict[str, Any]:
        """Waits on what the assistant may see: the masked URL and the masked snapshot text, never the live DOM or
        the raw URL (either would let it guess a masked value one character at a time)."""
        page = self.page()
        deadline = time.monotonic() + timeout_s
        if not (text or ref or url_contains):
            await asyncio.sleep(timeout_s)
            return await self._state(page)
        want = state != "hidden"
        if url_contains:
            while (url_contains in self.clip(page.url, URL_MAX, page)) != want:
                if time.monotonic() >= deadline:
                    raise OpError(ErrorCode.TIMEOUT, "the URL did not change as expected in time")
                await asyncio.sleep(0.1)
        if ref:
            loc = self.ref(ref)
            remaining = max(0.05, deadline - time.monotonic())
            await loc.wait_for(state="visible" if want else "hidden", timeout=remaining * 1000)
        if text:
            needle = " ".join(text.split()).casefold()
            while True:
                self._check_no_dialog(page)
                tree = await self.masked_tree(page, max(1.0, min(10.0, deadline - time.monotonic())))
                if (needle in " ".join(tree.split()).casefold()) == want:
                    break
                if time.monotonic() >= deadline:
                    raise OpError(ErrorCode.TIMEOUT, "the text did not show up as expected in time")
                await asyncio.sleep(0.3)
        out = await self._state(page)
        out["matched"] = True
        return out

    # ------------------------------------------------------------ acting

    async def _human_move(self, page: Page, loc: Locator) -> tuple[float, float] | None:
        """With pacing, glides the mouse to a point inside the element and returns that point (page coordinates)."""
        if not self.pacing.enabled or self.engine.name == "camoufox":  # Camoufox humanizes the mouse itself
            return None
        with contextlib.suppress(Exception):
            await loc.scroll_into_view_if_needed(timeout=5000)
            box = await loc.bounding_box(timeout=5000)
            if box and box["width"] > 0 and box["height"] > 0:
                x, y = self.pacing.point_in(box["x"], box["y"], box["width"], box["height"])
                await page.mouse.move(x, y, steps=self.pacing.mouse_steps())
                return x - box["x"], y - box["y"]
        return None

    async def _tap(self, page: Page, loc: Locator, pos: tuple[float, float] | None) -> None:
        """Tells a person watching the live view where the agent clicks (event tap: fractions of the page's area,
        which is the live frame), for the viewer's ripple. Only while the live stream runs (taps)."""
        if not self.taps():
            return
        try:
            await loc.scroll_into_view_if_needed(timeout=3000)
            box = await loc.bounding_box(timeout=3000)
            size = await asyncio.wait_for(page.evaluate("() => [innerWidth, innerHeight]"), 2)
        except Exception:
            return
        if not box or not isinstance(size, list) or len(size) != 2 or not all(_num(v) and v > 0 for v in size):
            return
        x = box["x"] + (pos[0] if pos is not None else box["width"] / 2)
        y = box["y"] + (pos[1] if pos is not None else box["height"] / 2)
        self._emit("tap", x=round(_unit(x / size[0]), 4), y=round(_unit(y / size[1]), 4))

    async def click(self, ref: Any, button: str, count: int) -> dict[str, Any]:
        page = self.page()
        loc = await self._resolve(ref)

        async def run() -> None:
            await self.pacing.pause()
            pos = await self._human_move(page, loc)
            await self._tap(page, loc, pos)
            kwargs: dict[str, Any] = {"button": button, "click_count": count, "timeout": 15000}
            if pos is not None:
                kwargs["position"] = {"x": pos[0], "y": pos[1]}
            hold = self.pacing.click_hold_ms()
            if hold:
                kwargs["delay"] = hold
            await loc.click(**kwargs)

        return await self.act(page, run)

    async def hover(self, ref: Any) -> dict[str, Any]:
        page = self.page()
        loc = await self._resolve(ref)

        async def run() -> None:
            await self.pacing.pause()
            pos = await self._human_move(page, loc)
            if pos is None:
                await loc.hover(timeout=15000)

        return await self.act(page, run)

    async def drag(self, from_ref: Any, to_ref: Any) -> dict[str, Any]:
        page = self.page()
        src = await self._resolve(from_ref)
        dst = await self._resolve(to_ref)

        async def run() -> None:
            await self.pacing.pause()
            await src.drag_to(dst, timeout=15000)

        return await self.act(page, run)

    async def _put_text(self, page: Page, loc: Locator, kind: str, value: str) -> bool:
        """Puts value into a text field at once, in place of what it holds: the field focused and its content
        selected, then one trusted insert, which Camoufox makes a person's paste (the site sees the keys, the paste
        and its input events). A paste the page refuses turns into typing at a person's rate (PASTE_WAIT_S): taking
        the focus away stops it. What the field holds then is the read-back's to judge, and its fallback's to mend
        (_check_texts); so is a field that cannot be focused and selected. False when Camoufox's typing still runs
        after the focus was taken: then nothing more may touch the field (no fallback, no Enter)."""
        if kind == "set":  # date, time, colour, range: set as they are; the read-back allows the browser's forms
            await loc.evaluate(_SET_TEXT_JS, value, timeout=5000)
            return True
        try:
            await loc.select_text(timeout=5000)
        except self.engine.error_types:
            return True
        if not value:
            await page.keyboard.press("Delete")
            return True
        return await self._insert_text(page, loc, value) != INSERT_RUNNING

    async def _insert_text(self, page: Page, field: Locator | ElementHandle, value: str) -> str:
        """One trusted insert of value at the focused field's caret (replacing its selection): Camoufox's person's
        paste, bounded by PASTE_WAIT_S. A paste the page refused has turned into typing at a person's rate by then:
        taking the focus from field stops it. Answers INSERT_DONE, INSERT_STOPPED (that typing was stopped: only a
        first part went in), INSERT_FAILED (Camoufox gave up: the page refused the paste and the keys) or
        INSERT_RUNNING (the typing still runs after the stop: nothing more may touch the field). The caller reads the
        field back."""
        insert = asyncio.ensure_future(page.keyboard.insert_text(value))
        done, _ = await asyncio.wait({insert}, timeout=PASTE_WAIT_S)
        stopped = insert not in done
        if stopped:
            # Camoufox checks before every key that the field still has the focus, and stops when it has not.
            with contextlib.suppress(*self.engine.error_types, TimeoutError):
                await asyncio.wait_for(field.evaluate(_BLUR_JS), 5)
            await asyncio.wait({insert}, timeout=5)
        if not insert.done():
            insert.cancel()  # only our wait: the typing may go on in the browser
            return INSERT_RUNNING
        try:
            insert.result()
        except self.engine.error_types:
            return INSERT_STOPPED if stopped else INSERT_FAILED
        return INSERT_STOPPED if stopped else INSERT_DONE

    async def paste(self, text: str) -> dict[str, Any]:
        """The person's paste in the live view: text inserted at once at the caret of the active tab's focused field
        (_insert_text, then at the caret through the isolated world for what did not go in). Answers focused (an
        editable field had the focus), inserted (characters the field gained) and sent (characters of text, line
        breaks as a field keeps them)."""
        text = text.replace("\r\n", "\n").replace("\r", "\n")
        out: dict[str, Any] = {"focused": False, "inserted": 0, "sent": len(text)}
        page = self._active
        if page is None or page.is_closed() or page in self._dialogs:
            return out
        field = await self._focused_field(page)
        if field is None:
            return out
        out["focused"] = True
        try:
            base = await self._field_length(field, keep=True)
            how = await self._insert_text(page, field, text)
            await asyncio.sleep(INPUT_SETTLE_S)
            got = await self._field_length(field) - base
            # Only an interrupted insert gets the rest: a field that reformats what it got (a mask that drops
            # spaces, an editor that makes emoji pictures, a trailing line break) answers what it holds, as it is.
            if how in (INSERT_STOPPED, INSERT_FAILED) and 0 <= got < len(text):
                # A refused paste typed a first part before it was stopped (or none): the rest goes in at the caret,
                # then a trusted Shift tap for editors that take the text on key events.
                done = False
                with contextlib.suppress(*self.engine.error_types, TimeoutError):
                    done = await asyncio.wait_for(field.evaluate(_INSERT_AT_CARET_JS, text[got:]), 5) is True
                if done:
                    await page.keyboard.press("Shift")
                await asyncio.sleep(INPUT_SETTLE_S)
                got = await self._field_length(field) - base
            out["inserted"] = max(0, min(got, len(text)))
        except (*self.engine.error_types, TimeoutError):
            pass  # the field went away: nothing more is known to have gone in
        finally:
            with contextlib.suppress(Exception):
                await field.dispose()
        return out

    async def _focused_field(self, page: Page) -> ElementHandle | None:
        """The editable field that has the focus in some frame of page, from the isolated world, or None."""
        for frame in list(page.frames):
            handle = None
            with contextlib.suppress(Exception):
                handle = await asyncio.wait_for(frame.evaluate_handle(_FOCUSED_EDITABLE_JS), 2)
            if handle is None:
                continue
            el = handle.as_element()
            if el is not None:
                return el
            with contextlib.suppress(Exception):
                await handle.dispose()
        return None

    async def _field_length(self, field: ElementHandle, keep: bool = False) -> int:
        """Characters the field holds; with keep, only those its selection does not cover (what an insert keeps)."""
        got = await asyncio.wait_for(field.evaluate(_FIELD_LENGTH_JS), 5)
        if not isinstance(got, dict) or not all(isinstance(got.get(k), int) for k in ("length", "selected")):
            raise TimeoutError("the field could not be read")
        return int(got["length"]) - (int(got["selected"]) if keep else 0)

    async def _read_back(self, loc: Locator, value: str) -> dict[str, Any]:
        try:
            got = await loc.evaluate(_READ_BACK_JS, value, timeout=5000)
        except self.engine.error_types as exc:
            msg = "the field went away after the text went in; take a new snapshot"
            raise OpError(ErrorCode.STALE_REF, msg) from exc
        if not isinstance(got, dict) or not all(isinstance(got.get(k), int) for k in ("length", "expected")):
            raise OpError(ErrorCode.INTERNAL, "the field could not be read back")
        out = {"length": got["length"], "expected": got["expected"], "complete": got.get("complete") is True}
        if got.get("reformatted") is True:
            out["reformatted"] = True
        return out

    async def _check_texts(
        self, page: Page, texts: list[tuple[Locator, str, bool]], fallback: bool, dialogs: int
    ) -> list[dict[str, Any]]:
        """Reads the fields (locator, value, settled) back once the page had a moment with them. With fallback, a
        field that holds less than its value gets it once more through the isolated world (_SET_TEXT_JS), then a
        trusted Shift tap (a key up for editors that sync on key events), and is read again. Never for a field whose
        insert still runs (settled false: it stays incomplete), nor once a dialog opened since the op began (dialogs,
        the count then): the op was answered without a check."""
        await asyncio.sleep(INPUT_SETTLE_S)
        got = [await self._read_back(loc, v) for loc, v, _ in texts]
        for g, (_, _, settled) in zip(got, texts, strict=True):
            if not settled:
                g["complete"] = False
        redo = [
            i
            for i, g in enumerate(got)
            if fallback and texts[i][2] and not g["complete"] and g["length"] < g["expected"]
        ]
        for i in redo:
            if self._dialog_count != dialogs:
                return got
            loc, v, _ = texts[i]
            done = False
            with contextlib.suppress(*self.engine.error_types):
                done = await loc.evaluate(_SET_TEXT_JS, v, timeout=5000) is True
            if done:
                await page.keyboard.press("Shift")
        if redo:
            await asyncio.sleep(INPUT_SETTLE_S)
            for i in redo:
                got[i] = await self._read_back(texts[i][0], texts[i][1])
        return got

    async def _text_kind(self, loc: Locator, ref: Any) -> str:
        kind = str(await loc.evaluate(_INPUT_KIND_JS, timeout=5000))
        if kind not in ("text", "rich", "set"):
            raise OpError(ErrorCode.BAD_REQUEST, f"{ref} is not a text field: human: true types keys into it")
        return kind

    async def type(self, ref: Any, text: str, submit: bool, human: bool = False) -> dict[str, Any]:
        """Puts text into the field ref at once (human: key by key, within HUMAN_TYPE_BUDGET_S), reads it back, and
        presses Enter with submit only when the field holds all of it. The answer carries length, expected and
        complete (with human also typed, and stopped "time" when the budget ran out); none of them when a dialog
        cut the action short."""
        page = self.page()
        loc = await self._resolve(ref)
        checked: dict[str, Any] = {}

        async def run() -> None:
            started = time.monotonic()
            dialogs = self._dialog_count
            await self.pacing.pause()
            await self._human_move(page, loc)
            if human:
                await loc.fill("", timeout=10000)
                deadline = started + HUMAN_TYPE_BUDGET_S
                typed = await self.pacing.type_into(loc, page.keyboard, text, deadline)
                check = (await self._check_texts(page, [(loc, text, True)], False, dialogs))[0]
                check["typed"] = typed
                if typed < len(text):
                    check["complete"], check["stopped"] = False, "time"
            else:
                settled = await self._put_text(page, loc, await self._text_kind(loc, ref), text)
                check = (await self._check_texts(page, [(loc, text, settled)], True, dialogs))[0]
            checked.update(check)
            # A dialog answered the op already, without a check: nothing more goes to the page.
            if submit and check["complete"] and self._dialog_count == dialogs:
                await self.pacing.pause(0.1, 0.4)
                checked["submitted"] = True
                await loc.press("Enter", timeout=10000)

        out = await self.act(page, run)
        return {**out, **checked}

    async def fill(self, fields: list[dict[str, Any]]) -> dict[str, Any]:
        """Fills each field: a checkbox checked, a select's option chosen, a text field's value put in at once
        (_put_text). Then the text fields are read back: fields answers {ref, length, expected, complete} for each
        (absent when a dialog cut the action short)."""
        page = self.page()
        locs = [(f.get("ref"), await self._resolve(f.get("ref")), str(f.get("value"))) for f in fields]
        checked: list[dict[str, Any]] = []
        done = False

        async def run() -> None:
            nonlocal done
            dialogs = self._dialog_count
            texts: list[tuple[Any, Locator, str, bool]] = []
            for ref, loc, value in locs:
                await self.pacing.pause(0.1, 0.4)
                kind = str(await loc.evaluate(_INPUT_KIND_JS, timeout=5000))
                if kind == "check":
                    on = value.strip().lower() in {"true", "1", "on", "yes", "checked"}
                    await loc.set_checked(on, timeout=10000)
                elif kind == "select":
                    await loc.select_option(value, timeout=10000)
                elif kind == "other":
                    raise OpError(ErrorCode.BAD_REQUEST, f"{ref} is not a field")
                else:
                    settled = await self._put_text(page, loc, kind, value)
                    texts.append((ref, loc, value, settled))
            got = await self._check_texts(page, [(loc, v, ok) for _, loc, v, ok in texts], True, dialogs)
            checked.extend({"ref": ref, **g} for (ref, _, _, _), g in zip(texts, got, strict=True))
            done = True

        out = await self.act(page, run)
        out["filled"] = len(locs)
        if done:
            out["fields"] = checked
        return out

    async def select(self, ref: Any, values: list[str]) -> dict[str, Any]:
        page = self.page()
        loc = await self._resolve(ref)
        selected: list[str] = []

        async def run() -> None:
            await self.pacing.pause()
            selected.extend(await loc.select_option(values, timeout=10000))

        out = await self.act(page, run)
        out["selected"] = selected
        return out

    async def press(self, keys: list[str]) -> dict[str, Any]:
        page = self.page()

        async def run() -> None:
            for combo in keys:
                await self.pacing.pause(0.05, 0.25)
                await page.keyboard.press(combo, delay=self.pacing.click_hold_ms())

        return await self.act(page, run)

    async def scroll(self, dx: float, dy: float, ref: Any | None) -> dict[str, Any]:
        page = self.page()
        loc = await self._resolve(ref) if ref is not None else None

        async def run() -> None:
            await self.pacing.pause(0.05, 0.3)
            if loc is not None:
                await loc.scroll_into_view_if_needed(timeout=10000)
                if dx or dy:
                    await loc.hover(timeout=10000)
            if dx or dy:
                await page.mouse.wheel(dx, dy)

        return await self.act(page, run)

    async def answer_dialog(self, accept: bool, text: str | None) -> dict[str, Any]:
        page = self.page()
        pending = self._dialogs.pop(page, None)
        if pending is None:
            for p in list(self._dialogs):
                pending = self._dialogs.pop(p)
                page = p
                break
        if pending is None:
            raise OpError(ErrorCode.NO_DIALOG, "no dialog is open")
        try:
            if accept:
                await pending.dialog.accept(text) if text is not None else await pending.dialog.accept()
            else:
                await pending.dialog.dismiss()
        except Exception as exc:
            raise OpError(ErrorCode.NO_DIALOG, "the dialog was already closed") from exc
        await self._settle(page)
        out = await self._state(page)
        out.update(type=pending.type, accepted=accept)
        return out

    # ------------------------------------------------------------ tabs

    async def tabs(self) -> dict[str, Any]:
        self.page()
        out = []
        for i, p in enumerate(self._pages):
            title = ""
            with contextlib.suppress(Exception):
                title = await asyncio.wait_for(p.title(), 2)
            await self._password_values(p)  # card and code values seen in a tab are masked in its title too
            out.append(
                {
                    "index": i,
                    "url": self.clip(p.url, URL_MAX, p),
                    "title": self.clip(title, TITLE_MAX, p),
                    "active": p is self._active,
                }
            )
        return {"tabs": out}

    def _tab(self, index: Any) -> Page:
        if not isinstance(index, int) or isinstance(index, bool) or not 0 <= index < len(self._pages):
            raise OpError(ErrorCode.NOT_FOUND, "no tab with that index")
        return self._pages[index]

    async def tab_open(self, url: Any | None, timeout_s: float) -> dict[str, Any]:
        if self.ctx is None:
            self.page()
        target = check_url(url) if url else None
        assert self.ctx is not None
        if len(self._pages) >= MAX_TABS:
            raise OpError(ErrorCode.TOO_LARGE, f"at most {MAX_TABS} tabs are open at once; close one first")
        page = await self.ctx.new_page()
        self._on_page(page, emit=False)
        self._active = page
        with contextlib.suppress(Exception):
            await page.bring_to_front()
        if target:
            await self._goto(page, target, timeout_s)
            self._typed[page] = (target, page.url)
        self._changed_soon(page)
        return await self._state(page)

    async def tab_select(self, index: Any) -> dict[str, Any]:
        self.page()
        page = self._tab(index)
        self._active = page
        with contextlib.suppress(Exception):
            await page.bring_to_front()
        self._changed_soon(page)
        return await self._state(page)

    async def tab_close(self, index: Any) -> dict[str, Any]:
        self.page()
        await self.close_page(self._tab(index))
        return await self.tabs()

    @property
    def pages(self) -> list[Page]:
        """The open tabs, in order."""
        return [p for p in self._pages if not p.is_closed()]

    @property
    def active(self) -> Page | None:
        return self._active

    async def open_page(self, url: str | None) -> Page:
        """A new tab, active, its navigation to url (checked) started and not awaited: for the fill engine, which
        watches the page itself (engine_ops)."""
        if self.ctx is None:
            self.page()
        target = check_url(url) if url else None
        assert self.ctx is not None
        if len(self._pages) >= MAX_TABS:
            raise OpError(ErrorCode.TOO_LARGE, f"at most {MAX_TABS} tabs are open at once; close one first")
        page = await self.ctx.new_page()
        self._on_page(page, emit=False)
        self._active = page
        with contextlib.suppress(Exception):
            await page.bring_to_front()
        if target and target != "about:blank":
            nav = asyncio.ensure_future(page.goto(target, wait_until="commit", timeout=NAV_TIMEOUT_MS))
            self._background.add(nav)
            nav.add_done_callback(self._background.discard)
            nav.add_done_callback(lambda t: t.cancelled() or t.exception())  # the engine finds out from the page
        self._changed_soon(page)
        return page

    async def close_page(self, page: Page) -> None:
        """Closes a tab; the last one is replaced by a blank tab first (the window's)."""
        if len(self._pages) == 1 and page in self._pages:
            assert self.ctx is not None
            blank = await self.ctx.new_page()
            self._on_page(blank, emit=False)
        await page.close()
        if page in self._pages:
            self._on_page_closed(page)
        if self._active is not None:
            with contextlib.suppress(Exception):
                await self._active.bring_to_front()

    # ------------------------------------------------------------ files

    def downloads(self) -> dict[str, Any]:
        return {"downloads": [d.public() for d in self._downloads.values()]}

    def download(self, did: Any) -> DownloadInfo:
        info = self._downloads.get(did) if isinstance(did, str) else None
        if info is None:
            raise OpError(ErrorCode.NOT_FOUND, "no download with that id")
        if info.state != "done" or info.path is None:
            raise OpError(ErrorCode.NOT_FOUND, f"the download is {info.state}")
        return info

    async def upload(self, ref: Any, path: Path) -> dict[str, Any]:
        page = self.page()
        loc = await self._resolve(ref)
        is_input = await loc.evaluate("e => e instanceof HTMLInputElement && e.type === 'file'")

        async def run() -> None:
            await self.pacing.pause()
            if is_input:
                await loc.set_input_files(str(path), timeout=15000)
                return
            async with page.expect_file_chooser(timeout=15000) as fc:
                await loc.click(timeout=15000)
            chooser = await fc.value
            await chooser.set_files(str(path), timeout=15000)

        out = await self.act(page, run)
        out.update(name=path.name, size=path.stat().st_size)
        return out

    # ------------------------------------------------------------ vault

    @property
    def filling(self) -> bool:
        """A Vault fill's window is open (fill_begin)."""
        return time.monotonic() < self._fill_until

    def fill_left(self) -> float:
        """The seconds a fill's window has left, 0 when none is open: the lifecycle waits them out (Gate.exclusive)."""
        return max(0.0, self._fill_until - time.monotonic())

    def fill_begin(self) -> int:
        """Opens a Vault fill's window (main holds the session alone meanwhile): until fill_end, and FILL_WINDOW_S at
        most, every page dialog is answered as it opens by Paseo's policy, as is every dialog open now, so that no
        page function of the fill waits behind one. Returns how many open dialogs it answered."""
        self._fill_until = time.monotonic() + FILL_WINDOW_S
        open_now = list(self._dialogs.values())
        self._dialogs.clear()
        for pending in open_now:
            self._spawn(_answer_dialog(pending.dialog, FILL_DIALOGS))
        return len(open_now)

    def fill_end(self, page: Page | None) -> None:
        """Closes the fill's window; page, when it is still open, becomes the active tab (the agent's tab, or the one
        the fill handed over), and a page change goes out for it with the fill's values masked, as do the events that
        waited for the window (HELD_IN_FILL), after main had the fill's answer."""
        self._fill_until = 0.0
        asyncio.get_running_loop().call_later(0.25, self._send_held)
        if page is not None and page in self._pages and not page.is_closed():
            self._active = page
            self._spawn(_bring_to_front(page))
        if self._active is not None:
            self._changed_soon(self._active)

    async def _reguard(self, page: Page) -> None:
        """A new document in a tab that holds a filled password gets the guard again (same origin frames)."""
        for secret in self.redactor.passwords(page):
            for frame in page.frames:
                if origin_of(frame.url) == secret.origin:
                    with contextlib.suppress(Exception):
                        await asyncio.wait_for(frame.evaluate(GUARD_ON_DOCUMENT, secret.value), 5)


async def _answer_dialog(dialog: Dialog, policy: dict[str, bool]) -> None:
    with contextlib.suppress(Exception):
        await (dialog.accept() if policy.get(dialog.type, False) else dialog.dismiss())


async def _bring_to_front(page: Page) -> None:
    with contextlib.suppress(Exception):
        await page.bring_to_front()


def _log_failure(task: asyncio.Task[Any]) -> None:
    if not task.cancelled() and (exc := task.exception()) is not None:
        log.warning("background task failed: %s", type(exc).__name__)


async def _cancel_download(d: Any) -> None:
    with contextlib.suppress(Exception):
        await asyncio.wait_for(d.cancel(), 5)
    with contextlib.suppress(Exception):
        await d.delete()


def _amount(n: int) -> str:
    return f"{n >> 20} MiB" if n >= 1 << 20 else f"{n} bytes"


def _num(v: Any) -> bool:
    return isinstance(v, int | float) and not isinstance(v, bool) and math.isfinite(v)


def _unit(v: float) -> float:
    return round(min(1.0, max(0.0, v)), 4)


def _partial_size(base: Path) -> int:
    """Bytes a running download has on disk: the engine writes its file, or a .part or .crdownload beside it."""
    size = 0
    with contextlib.suppress(OSError):
        for p in base.parent.iterdir():
            if p.name.startswith(base.name):
                with contextlib.suppress(OSError):
                    size = max(size, p.stat().st_size)
    return size


def _hash_file(path: Path) -> tuple[int, str]:
    sha = hashlib.sha256()
    size = 0
    with path.open("rb") as fh:
        while chunk := fh.read(1024 * 1024):
            sha.update(chunk)
            size += len(chunk)
    return size, sha.hexdigest()

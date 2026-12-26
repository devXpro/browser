"""The fill engine's browser operations: the seven calls vault's fill engine (github.com/devXpro/vault/fill) makes to
a browser, as Paseo's agent MCP tools answer them (browser_list_tabs, browser_new_tab, browser_close_tab,
browser_evaluate, browser_reload, browser_snapshot, browser_upload), here on the session's own tabs, with Paseo 0.22's
answers and errors; `begin` and `end`, the fill's window (dialogs answered as Paseo answers them while it runs a
command); and `protect`, which hands the worker's guards a login's values once a fill is over.

What differs from Paseo, on purpose:
- the snapshot runs in the engine's isolated world (Camoufox runs page.evaluate there), its ref table too: a page's
  scripts can neither read nor replace it. A page function runs in the page's own world, as in Paseo (vaultd's page
  functions take the page's builtins and check them, and Firefox's isolated world hands them only wrapped ones that
  refuse typed arrays): the element of a ref is resolved in the isolated world, which marks it with a random one-shot
  attribute, and the page function's wrapper takes it from there and removes the mark;
- an upload takes the files' bytes, never a path: nothing is written to the worker's disk (the Paseo stand-in reads
  the files from the agent's workspace, as Paseo does, and passes their bytes);
- the answers are not masked by the session's Redactor (SR-B L4): they reach main's Vault fill alone, which never logs
  or forwards them, and the engine must see the page as it is (a password in a URL, its form_method check, also for
  a value filled before in this browser; a short earlier login inside a label or an origin). The snapshot masks the
  tab's own seen values only; error messages are masked as every other one. The Redactor learns a fill's values from
  `protect`, which main calls once the engine is done. Main holds the session alone from `begin` to `end` and uses
  none of the worker's page events meanwhile.

Only the module's main process reaches these operations (worker ops `engine.*`, ops.py); no assistant tool maps to
them. Nothing here logs an argument, a page value or a page's text.
"""

from __future__ import annotations

import asyncio
import base64
import contextlib
import json
import secrets
import time
import weakref
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any

from .guard import GUARD_ON_DOCUMENT
from .protocol import ErrorCode, OpError
from .sites import normalise_origin, origin_of

if TYPE_CHECKING:
    from playwright.async_api import Frame, Page

    from .browser import BrowserSession

# Paseo's bounds (its snapshot engine and browser service).
TOOL_TIMEOUT_S = 15.0  # the broker's wait for one command; past it Paseo answers browser_timeout
MAX_RENDERED_TEXT_LENGTH = 80_000
TRUNCATION_MARKER = '- text: "Snapshot truncated."'
MAX_RESULT_JSON_LENGTH = 80_000
MAX_RESULT_PREVIEW_LENGTH = 79_000
MAX_ERROR_MESSAGE_LENGTH = 2_000
SNAPSHOT_MARKER = "__PASEO_ARIA_SNAPSHOT__"
# Without Paseo's cuts a snapshot is still bounded by what main reads in one answer.
MAX_SNAPSHOT_BYTES = 900 * 1024
MAX_UPLOAD_FILES = 8
MAX_UPLOAD_BYTES = 512 * 1024  # all files of one upload: the engine's drop file is a few hundred bytes
MAX_FUNCTION = 256 * 1024
TITLE_MAX = 300
# A document being replaced (a navigation) answers no evaluation: the snapshot tries again for up to a second.
_CONTEXT_GONE = ("context was destroyed", "cannot find context", "navigated", "execution context")

SNAPSHOT_JS = (Path(__file__).parent / "engine_snapshot.js").read_text()
# The prefix that runs an evaluation in the page's own world (Camoufox's main_world_eval, engines/camoufox.py).
MAIN_WORLD = "mw:"

# Paseo's error codes (BrowserAutomation errors), which the engine maps to its outcomes.
TAB_NOT_FOUND = "browser_tab_not_found"
TAB_CLOSED = "browser_tab_closed"
STALE_REF = "browser_stale_ref"
TIMEOUT = "browser_timeout"
UNKNOWN = "browser_unknown_error"
UNSUPPORTED = "browser_unsupported"
INVALID = "browser_invalid_argument"


class EngineError(Exception):
    """A failed operation, with Paseo's error code. The message never carries a value."""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message[:MAX_ERROR_MESSAGE_LENGTH]

    def op_error(self) -> OpError:
        """The worker's answer: Paseo's code as the op's error code."""
        return OpError(self.code, self.message)


def _stale(ref: str) -> EngineError:
    return EngineError(STALE_REF, f"Browser element reference {ref[:40]} is stale. Take a new snapshot and try again.")


@dataclass
class _Tab:
    id: str
    refs: dict[str, dict[str, Any]] = field(default_factory=dict)  # the last snapshot's refs -> fingerprints


def new_browser_id() -> str:
    """Paseo's form of a browser id: <milliseconds>-<hex>."""
    return f"{int(time.time() * 1000)}-{secrets.token_hex(6)}"


def _render(node: Any, depth: int, out: list[str]) -> None:
    """Paseo's aria-yaml lines of one snapshot node (renderNode)."""
    if not isinstance(node, dict):
        return
    if node.get("kind") == "group":
        for child in node.get("children") or []:
            _render(child, depth, out)
        return
    indent = "  " * depth
    if node.get("kind") == "text":
        out.append(f"{indent}- text: {json.dumps(str(node.get('text') or ''), ensure_ascii=False)}")
        return
    attrs = [str(a) for a in node.get("attributes") or []]
    if node.get("ref"):
        attrs.append(f"ref={node['ref']}")
    suffix = f" [{' '.join(attrs)}]" if attrs else ""
    name = node.get("name") or ""
    own = f"{indent}- {node.get('role') or 'generic'}{' ' + json.dumps(name, ensure_ascii=False) if name else ''}"
    out.append(own + suffix)
    for child in node.get("children") or []:
        _render(child, depth + 1, out)


def render_snapshot(raw: Any, quirks: bool) -> tuple[str, bool, dict[str, dict[str, Any]], dict[str, Any], str]:
    """The snapshot script's JSON as Paseo answers it (renderSnapshot): the text (with quirks cut to 80,000
    characters, with a closing marker when cut), whether it was cut, the refs, the stats and the title."""
    try:
        data = json.loads(raw) if isinstance(raw, str) else raw
    except ValueError:
        data = None
    if not isinstance(data, dict) or data.get("marker") != SNAPSHOT_MARKER:
        return "- document", False, {}, {"nodeCount": 0, "refCount": 0, "textLength": 0}, ""
    lines: list[str] = []
    _render(data.get("root"), 0, lines)
    text = "\n".join(lines) if lines else "- document"
    cut = data.get("truncated") is True
    if (not quirks or len(text) <= MAX_RENDERED_TEXT_LENGTH) and not cut:
        truncated = False
    elif not quirks or len(text) + 1 + len(TRUNCATION_MARKER) <= MAX_RENDERED_TEXT_LENGTH:
        text, truncated = f"{text}\n{TRUNCATION_MARKER}", True
    else:
        available = MAX_RENDERED_TEXT_LENGTH - len(TRUNCATION_MARKER) - 1
        capped = text[: max(0, available)]
        nl = capped.rfind("\n")
        capped = capped[:nl] if nl >= 0 else capped
        text, truncated = f"{capped}\n{TRUNCATION_MARKER}", True
    refs: dict[str, dict[str, Any]] = {}
    for r in data.get("refs") or []:
        if isinstance(r, dict) and isinstance(r.get("ref"), str) and isinstance(r.get("fingerprint"), dict):
            refs[r["ref"]] = r["fingerprint"]
    stats = dict(data.get("stats") or {})
    stats.update(refCount=len(refs), textLength=len(text))
    root = data.get("root")
    title = str(root.get("name")) if isinstance(root, dict) and isinstance(root.get("name"), str) else ""
    return text, truncated, refs, stats, title


def element_expression(ref: str, fingerprint: dict[str, Any]) -> str:
    """The expression, in the isolated world, that resolves a ref of the tab's last snapshot to its element, or null
    (gone, another document, or its fingerprint changed)."""
    return (
        "(() => { const r = window.__PASEO_BROWSER_AUTOMATION__; "
        f"const got = r ? r.resolve({json.dumps(ref)}, {json.dumps(fingerprint)}) : {{ ok: false }}; "
        "return got.ok ? got.element : null; })()"
    )


def mark_expression(element_expr: str, attr: str) -> str:
    """In the isolated world: marks the ref's element with the one-shot attribute; false when the ref is stale."""
    return (
        f"(() => {{ const el = {element_expr}; if (!el) return false; "
        f"el.setAttribute({json.dumps(attr)}, ''); return true; }})()"
    )


def marked_expression(attr: str) -> str:
    """In the page's world: the element the isolated world marked, its mark removed; null when it is gone."""
    sel = json.dumps(f"[{attr}]")
    return (
        f"(() => {{ const el = document.querySelector({sel}); "
        f"if (el) el.removeAttribute({json.dumps(attr)}); return el; }})()"
    )


def evaluate_script(source: str, element_expr: str | None) -> str:
    """Paseo's evaluate wrapper: runs the function (with the ref's element as its argument) and answers bounded
    JSON, a stale ref, or the error's message."""
    arg = (
        f"const element = {element_expr}; if (!element) return {{ staleRef: true }}; args.push(element);"
        if element_expr
        else ""
    )
    return (
        "(async (readFunction) => {"
        " try {"
        "  const userFunction = readFunction();"
        "  if (typeof userFunction !== 'function') {"
        "   throw new Error('browser_evaluate input must evaluate to a function.'); }"
        f"  const args = []; {arg}"
        "  const value = await userFunction(...args);"
        "  const resultJson = JSON.stringify(value) ?? 'null';"
        f"  if (resultJson.length <= {MAX_RESULT_JSON_LENGTH}) return {{ ok: true, resultJson, truncated: false }};"
        "  return { ok: true, truncated: true,"
        f"   resultJson: JSON.stringify(resultJson.slice(0, {MAX_RESULT_PREVIEW_LENGTH})) }};"
        " } catch (error) {"
        "  return { error: error instanceof Error ? error.message : String(error) };"
        " }"
        f"}})(() => ({source}\n))"
    )


class EngineOps:
    """The engine's operations on one browser session's tabs. Tabs are named by browser ids of Paseo's form, given
    on first sight and kept while the tab lives; refs are those of the tab's last snapshot (@e1, @e2...)."""

    def __init__(self, session: BrowserSession, quirks: bool = True) -> None:
        self._b = session
        self.quirks = quirks
        self._scripts = {
            q: SNAPSHOT_JS.replace("__ENGINE_QUIRKS__", "true" if q else "false", 1) for q in (True, False)
        }
        self._tabs: weakref.WeakKeyDictionary[Page, _Tab] = weakref.WeakKeyDictionary()

    # ------------------------------------------------------------ tabs

    def _tab_of(self, page: Page) -> _Tab:
        tab = self._tabs.get(page)
        if tab is None:
            tab = self._tabs[page] = _Tab(id=new_browser_id())
        return tab

    def _page(self, browser_id: Any) -> Page:
        if not isinstance(browser_id, str) or not browser_id:
            raise EngineError(INVALID, "browserId is required")
        for page in self._b.pages:
            tab = self._tabs.get(page)
            if tab is not None and tab.id == browser_id:
                return page
        raise EngineError(TAB_NOT_FOUND, f"No browser tab found for ID: {browser_id[:96]}")

    def browser_id(self, page: Page) -> str:
        return self._tab_of(page).id

    def page_of(self, browser_id: str) -> Page:
        return self._page(browser_id)

    async def list_tabs(self) -> dict[str, Any]:
        """browser_list_tabs: every open tab with its id, URL as the page has it, title and whether it is active."""
        if self._b.ctx is None:
            return {"command": "list_tabs", "tabs": []}
        out = []
        for page in self._b.pages:
            title = ""
            with contextlib.suppress(Exception):
                title = (await asyncio.wait_for(page.title(), 2))[:TITLE_MAX]
            out.append(
                {
                    "browserId": self._tab_of(page).id,
                    "url": page.url,
                    "title": title,
                    "isActive": page is self._b.active,
                }
            )
        return {"command": "list_tabs", "tabs": out}

    async def new_tab(self, url: str | None) -> dict[str, Any]:
        """browser_new_tab: a tab in the session's own context (its cookies), answered once it exists; the page
        loads on its own."""
        if url is not None and not isinstance(url, str):
            raise EngineError(INVALID, "url must be a string")
        target = (url or "about:blank").strip()
        if target != "about:blank" and not target.lower().startswith(("http://", "https://")):
            raise EngineError(INVALID, "URL must use http/https only")
        try:
            page = await self._b.open_page(target)
        except OpError as exc:
            raise EngineError(UNKNOWN, exc.message) from exc
        return {"command": "new_tab", "browserId": self._tab_of(page).id, "url": target}

    async def close_tab(self, browser_id: Any) -> dict[str, Any]:
        page = self._page(browser_id)
        await self._b.close_page(page)
        return {"command": "close_tab", "browserId": browser_id}

    async def reload(self, browser_id: Any) -> dict[str, Any]:
        page = self._page(browser_id)
        self._tab_of(page).refs = {}
        timeouts: tuple[type[BaseException], ...] = (TimeoutError, *self._b.engine.timeout_types)
        try:
            await asyncio.wait_for(page.reload(wait_until="commit", timeout=TOOL_TIMEOUT_S * 1000), TOOL_TIMEOUT_S)
        except timeouts as exc:
            raise EngineError(TIMEOUT, "The browser host did not respond in time.") from exc
        except self._b.engine.error_types as exc:
            raise self._engine_error(page, exc) from exc
        return {"command": "reload", "browserId": browser_id}

    # ------------------------------------------------------------ page

    def _engine_error(self, page: Page, exc: BaseException) -> EngineError:
        if page.is_closed():
            return EngineError(TAB_CLOSED, "The browser tab has been closed")
        msg = str(getattr(exc, "message", "") or exc).split("\n", 1)[0].strip()
        if "Target page, context or browser has been closed" in msg or "Target closed" in msg:
            return EngineError(TAB_CLOSED, "The browser tab has been closed")
        return EngineError(UNKNOWN, str(self._b.redactor.redact(msg, page)) or type(exc).__name__)

    async def _eval(self, page: Page, expression: str, retry: bool) -> Any:
        """Runs an expression in the top document, in the isolated world (with the MAIN_WORLD prefix: the page's own),
        and returns its value. retry: a document being replaced is tried again for up to a second."""
        frame: Frame = page.main_frame
        deadline = time.monotonic() + 1.0
        while True:
            try:
                return await frame.evaluate(expression)
            except self._b.engine.error_types as exc:
                gone = any(s in str(exc).lower() for s in _CONTEXT_GONE)
                if retry and gone and not page.is_closed() and time.monotonic() < deadline:
                    await asyncio.sleep(0.1)
                    continue
                raise self._engine_error(page, exc) from exc

    async def _timed(self, coro: Any) -> Any:
        try:
            return await asyncio.wait_for(coro, TOOL_TIMEOUT_S)
        except TimeoutError as exc:
            raise EngineError(TIMEOUT, "The browser host did not respond in time.") from exc

    async def snapshot(self, browser_id: Any, quirks: bool | None = None) -> dict[str, Any]:
        """browser_snapshot: Paseo's aria-yaml snapshot of the top document; its refs replace the tab's. quirks:
        Paseo's cuts and opacity rule (None: the default this EngineOps was made with)."""
        page = self._page(browser_id)
        tab = self._tab_of(page)
        q = self.quirks if quirks is None else quirks
        raw = await self._timed(self._eval(page, self._scripts[q], retry=True))
        text, truncated, refs, stats, title = render_snapshot(raw, q)
        tab.refs = refs
        if len(text.encode()) > MAX_SNAPSHOT_BYTES:
            cut = text.encode()[:MAX_SNAPSHOT_BYTES].decode(errors="ignore")
            text, truncated = cut[: max(0, cut.rfind("\n"))] + "\n" + TRUNCATION_MARKER, True
        out = {
            "command": "snapshot",
            "browserId": tab.id,
            "url": page.url,
            "title": title[:TITLE_MAX],
            "format": "aria-yaml",
            "snapshot": text,
            "truncated": truncated,
            "stats": stats,
        }
        # The tab's own seen values (password, card and code fields) are masked; Vault's are not (SR-B L4: an earlier
        # value would blind the engine, and this answer reaches main's fill alone).
        redacted: dict[str, Any] = self._b.redactor.redact(out, page, vault=False)
        return redacted

    def _ref_expression(self, page: Page, ref: Any) -> str:
        if not isinstance(ref, str) or not ref:
            raise EngineError(INVALID, "ref must be a string")
        fp = self._tab_of(page).refs.get(ref)
        if fp is None:
            raise _stale(ref)
        return element_expression(ref, fp)

    async def evaluate(self, browser_id: Any, function: Any, ref: Any = None) -> dict[str, Any]:
        """browser_evaluate: runs a function's text in the top document (with the ref's element as its argument)
        and answers its result as JSON (bounded as Paseo bounds it)."""
        page = self._page(browser_id)
        if not isinstance(function, str) or not function.strip():
            raise EngineError(INVALID, "function is required")
        if len(function) > MAX_FUNCTION:
            raise EngineError(INVALID, "function is too long")
        expr, attr = None, ""
        if ref is not None:
            attr = f"data-engine-ref-{secrets.token_hex(8)}"
            if not await self._timed(self._eval(page, mark_expression(self._ref_expression(page, ref), attr), False)):
                raise _stale(str(ref))
            expr = marked_expression(attr)
        try:
            got = await self._timed(self._eval(page, MAIN_WORLD + evaluate_script(function, expr), retry=False))
        except EngineError:
            if attr:  # the function never ran (a syntax error, a navigation): its element keeps no mark
                with contextlib.suppress(Exception):
                    await asyncio.wait_for(page.main_frame.evaluate(marked_expression(attr)), 2)
            raise
        if not isinstance(got, dict):
            raise EngineError(UNKNOWN, "Browser evaluate returned an invalid result.")
        if got.get("staleRef") is True:
            raise _stale(str(ref))
        if isinstance(got.get("error"), str):
            raise EngineError(UNKNOWN, str(self._b.redactor.redact(got["error"], page)))
        result = got.get("resultJson")
        if got.get("ok") is not True or not isinstance(result, str):
            raise EngineError(UNKNOWN, "Browser evaluate returned an invalid result.")
        truncated = got.get("truncated") is True
        if len(result) > MAX_RESULT_JSON_LENGTH:
            result, truncated = json.dumps(result[:MAX_RESULT_PREVIEW_LENGTH]), True
        return {
            "command": "evaluate",
            "browserId": browser_id,
            "resultJson": result,
            "truncated": truncated,
        }

    async def upload(self, browser_id: Any, ref: Any, files: list[tuple[str, bytes, str]]) -> dict[str, Any]:
        """browser_upload: puts files (name, bytes, MIME type) into the file input a ref of the tab's last snapshot
        names, as a person's file choice: the page gets its input and change events."""
        page = self._page(browser_id)
        expr = self._ref_expression(page, ref)
        if not files or len(files) > MAX_UPLOAD_FILES or sum(len(b) for _, b, _ in files) > MAX_UPLOAD_BYTES:
            raise EngineError(INVALID, "filePaths")

        async def run() -> None:
            try:
                handle = await page.main_frame.evaluate_handle(expr)
            except self._b.engine.error_types as exc:
                raise self._engine_error(page, exc) from exc
            try:
                el = handle.as_element()
                if el is None:
                    raise _stale(str(ref))
                if not await el.evaluate("(e) => e instanceof HTMLInputElement && e.type === 'file'"):
                    raise EngineError(UNKNOWN, "The element is not a file input.")  # as Chromium's own refusal
                payloads: Any = [{"name": n, "mimeType": m, "buffer": b} for n, b, m in files]
                try:
                    await el.set_input_files(payloads, timeout=TOOL_TIMEOUT_S * 1000)
                except self._b.engine.error_types as exc:
                    raise self._engine_error(page, exc) from exc
            finally:
                with contextlib.suppress(Exception):
                    await handle.dispose()

        await self._timed(run())
        return {"command": "upload", "browserId": browser_id, "ref": ref}

    # ------------------------------------------------------------ a fill's window

    def begin(self) -> dict[str, Any]:
        """Opens a fill's window: dialogs are answered as they open (BrowserSession.fill_begin), the open ones too."""
        return {"command": "begin", "answered": self._b.fill_begin()}

    def end(self, browser_id: Any) -> dict[str, Any]:
        """Closes the fill's window; the tab browser_id (the agent's, or the one the fill handed over) becomes the
        active one when it is still open."""
        page = None
        if isinstance(browser_id, str) and browser_id:
            with contextlib.suppress(EngineError):
                page = self._page(browser_id)
        self._b.fill_end(page)
        return {"command": "end", "active": page is not None}

    # ------------------------------------------------------------ after a fill

    async def protect(self, browser_id: Any, origin: Any, login: Any, password: Any) -> dict[str, Any]:
        """Hands the worker's guards the values of a fill, once it is over and before anything else acts in the
        session: each value is masked in every later answer and event (the Redactor), and the password is kept
        rendered as a password field by the page guard on the tab's documents of the origin (and again on each new
        one). browser_id is the tab the values went into; when it is gone (the fill closed it), or "", they are masked
        all the same and no guard is put. login may be "" (a sign-up's login is the assistant's own). The values live
        only in the Redactor."""
        if not isinstance(origin, str) or not isinstance(password, str) or not password:
            raise EngineError(INVALID, "origin and password are required")
        if login is not None and not isinstance(login, str):
            raise EngineError(INVALID, "login must be a string")
        try:
            site = normalise_origin(origin)
        except OpError as exc:
            raise EngineError(INVALID, "origin") from exc
        page = None
        if isinstance(browser_id, str) and browser_id:
            with contextlib.suppress(EngineError):
                page = self._page(browser_id)
        n = 0
        for value, is_password in ((login or "", False), (password, True)):
            if value:
                self._b.redactor.add(page, value, site, is_password)
                n += 1
        if page is not None:
            for frame in page.frames:
                if origin_of(frame.url) == site:
                    with contextlib.suppress(Exception):
                        await asyncio.wait_for(frame.evaluate(GUARD_ON_DOCUMENT, password), 5)
        return {"command": "protect", "protected": n, "guarded": page is not None}


def decode_files(files: Any) -> list[tuple[str, bytes, str]]:
    """The files of an engine.upload op: [{name, data (base64), mime?}]."""
    if not isinstance(files, list) or not files or len(files) > MAX_UPLOAD_FILES:
        raise OpError(ErrorCode.BAD_REQUEST, f"files must hold 1..{MAX_UPLOAD_FILES} items")
    out: list[tuple[str, bytes, str]] = []
    total = 0
    for f in files:
        if not isinstance(f, dict) or not isinstance(f.get("name"), str) or not isinstance(f.get("data"), str):
            raise OpError(ErrorCode.BAD_REQUEST, "each file needs a name and base64 data")
        name = f["name"]
        if not name or len(name) > 200 or "/" in name or "\\" in name or "\x00" in name or name in (".", ".."):
            raise OpError(ErrorCode.BAD_REQUEST, "a file name must be a plain name")
        try:
            data = base64.b64decode(f["data"], validate=True)
        except ValueError as exc:
            raise OpError(ErrorCode.BAD_REQUEST, "file data must be base64") from exc
        total += len(data)
        if total > MAX_UPLOAD_BYTES:
            raise OpError(ErrorCode.TOO_LARGE, f"the files are over {MAX_UPLOAD_BYTES // 1024} KiB")
        mime = f.get("mime") if isinstance(f.get("mime"), str) else ""
        out.append((name, data, mime or "application/octet-stream"))
    return out

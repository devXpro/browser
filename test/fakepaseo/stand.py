"""The stand-in's core: agents (a browser session of the worker each, with its own profile, and a workspace
directory), the seven Paseo browser tools vaultd calls, answered by the worker's engine operations
(browser_worker.engine_ops) the way Paseo 0.22 answers them, and the bench's control operations. Nothing here logs a
tool argument or a page value; the call log keeps the arguments in memory for the bench's own checks."""

from __future__ import annotations

import asyncio
import contextlib
import datetime
import os
import re
import secrets
import shutil
import uuid
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from browser_worker import config
from browser_worker.browser import BrowserSession
from browser_worker.engine_ops import TOOL_TIMEOUT_S, EngineError, EngineOps
from browser_worker.engines import Engine, load_engine

# Paseo's browser id (BrowserAutomationBrowserIdSchema): a UUID v4 or <13+ digits>-<hex>.
BROWSER_ID_RE = re.compile(
    r"^(?:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}|\d{13,}-[0-9a-f]+)$", re.I
)
REF_RE = re.compile(r"^@e\d+$")
AGENT_ID_RE = re.compile(r"^[A-Za-z0-9._:-]{1,96}$")  # what vaultd's target syntax takes
TOOLS = (
    "browser_list_tabs",
    "browser_new_tab",
    "browser_close_tab",
    "browser_evaluate",
    "browser_reload",
    "browser_snapshot",
    "browser_upload",
)
WORKSPACE_MESSAGE = (
    "This browser tool needs a workspace. Start the agent from a Paseo workspace before calling browser_new_tab or "
    "browser_list_tabs."
)
# Paseo's dialog policy while it runs a command (dialog-handling.js); the stand-in applies it at all times.
DIALOGS = {"alert": True, "confirm": False, "prompt": False}
MAX_UPLOAD_FILE = 512 * 1024
MAX_CALLS = 5000


class ValidationError(Exception):
    """An argument Paseo's input schema refuses (a text-only tool error), or a bad bench request (HTTP 400)."""


class NotFound(Exception):
    """An unknown agent or tab of the bench API (HTTP 404)."""


@dataclass
class Agent:
    agent_id: str
    workspace_id: str
    cwd: Path
    work: Path
    session: BrowserSession
    ops: EngineOps
    options: dict[str, Any]
    generation: int = 0
    hars: list[str] = field(default_factory=list)
    active: str | None = None
    blank: Any = None  # the window's own first tab, closed when the bench opens the agent's tab


def normalize_http_url(value: Any) -> str | None:
    """Paseo's URL rule for browser_new_tab: http(s) as is, a host without a scheme gets http://."""
    v = str(value).strip()
    if not v:
        return None
    if re.match(r"^https?://", v, re.I):
        return v if _valid(v) else None
    if re.search(r"\s", v) or re.match(r"^[a-z][a-z0-9+.-]*://", v, re.I):
        return None
    return f"http://{v}" if _valid(f"http://{v}") else None


def _valid(u: str) -> bool:
    from urllib.parse import urlsplit

    try:
        p = urlsplit(u)
    except ValueError:
        return False
    return p.scheme.lower() in ("http", "https") and bool(p.hostname)


def workspace_files(paths: list[str], root: Path) -> list[Path] | None:
    """Paseo's upload rule (resolveWorkspaceFilePaths): every path, relative ones from the workspace, is an existing
    file inside the workspace once links are resolved; None when one is not."""
    try:
        base = root.resolve(strict=True)
    except OSError:
        return None
    out = []
    for p in paths:
        candidate = Path(p) if os.path.isabs(p) else base / p
        try:
            real = candidate.resolve(strict=True)
        except OSError:
            return None
        if not real.is_relative_to(base) or not real.is_file():
            return None
        out.append(real)
    return out


class FakePaseo:
    def __init__(
        self,
        work: Path,
        workspaces: Path,
        display: str,
        quirks: bool = True,
        pacing: bool = True,
        secure_hosts: tuple[str, ...] = (),
    ) -> None:
        self.work = work
        # Plain-http hosts the browser treats as secure contexts (local fake sites: vaultd's page functions need
        # WebCrypto, which a page has only in a secure context).
        self.secure_hosts = secure_hosts
        self.workspaces = workspaces
        self.display = display
        self.quirks = quirks
        self.pacing = pacing
        self.agents: dict[str, Agent] = {}
        self.calls: list[dict[str, Any]] = []
        self.seq = 0
        self._engine: Engine | None = None
        self._n = 0
        self.host = {"browserHostId": secrets.token_hex(32), "label": "fakepaseo-camoufox", "canOpenTabs": True}

    def settings(self, work: Path) -> config.Settings:
        return config.load(
            {
                **os.environ,
                "HUB_MODULE_URL": "http://fakepaseo.invalid",
                "HUB_WORKER_ID": "fakepaseo",
                "HUB_WORKER_TOKEN": "unused",
                "WORKER_WORK_DIR": str(work),
                "WORKER_DISPLAY": self.display,
                "BROWSER_PACING": "on" if self.pacing else "off",
            }
        )

    async def engine(self) -> Engine:
        if self._engine is None:
            self._engine = load_engine(self.settings(self.work))
            await self._engine.prepare()
        return self._engine

    # ------------------------------------------------------------ agents

    async def create_agent(self, opts: dict[str, Any]) -> dict[str, Any]:
        agent_id = opts.get("agentId") or str(uuid.uuid4())
        if not isinstance(agent_id, str) or not AGENT_ID_RE.match(agent_id):
            raise ValidationError("agentId")
        if agent_id in self.agents:
            raise ValidationError("agentId exists")
        har = opts.get("har")
        if har is not None and not isinstance(har, str):
            raise ValidationError("har")
        self._n += 1
        cwd = Path(self.workspaces) / f"ws-{self._n}-{secrets.token_hex(4)}"
        cwd.mkdir(mode=0o700)
        work = self.work / "agents" / f"a{self._n}"
        work.mkdir(parents=True)
        # locale, timezone and viewport are the module's own identity's (pl-PL, Europe/Warsaw, its screen): taken and
        # reported, not applied.
        options = {
            "har": str(Path(har).resolve()) if har else None,
            "locale": opts.get("locale", "pl-PL"),
            "timezone": opts.get("timezone", "Europe/Warsaw"),
            "viewport": opts.get("viewport"),
        }
        engine = await self.engine()
        session = BrowserSession(self.settings(work), engine, _no_event, _no_capture)
        session.auto_dialogs = dict(DIALOGS)
        if self.secure_hosts:
            # A page of such a host counts as secure, so its form's plain-http action would get Firefox's warning page
            # for a secure page sending to an insecure one: off for them.
            session.extra_prefs = {
                "dom.securecontext.allowlist": ",".join(self.secure_hosts),
                "security.warn_submit_secure_to_insecure": False,
            }
        agent = Agent(agent_id, str(uuid.uuid4()), cwd, work, session, EngineOps(session, self.quirks), options)
        try:
            await self._launch(agent)
        except BaseException:
            shutil.rmtree(cwd, ignore_errors=True)
            shutil.rmtree(work, ignore_errors=True)
            raise
        self.agents[agent_id] = agent
        return self.describe(agent)

    async def _launch(self, agent: Agent) -> None:
        har = agent.options.get("har")
        if har:
            path = har if agent.generation == 0 else re.sub(r"\.har$", "", har, flags=re.I) + f".{agent.generation}.har"
            Path(path).parent.mkdir(parents=True, exist_ok=True)
            agent.session.har_path = Path(path)
            agent.hars.append(path)
        else:
            agent.session.har_path = None
        await agent.session.launch(incognito=True)
        pages = agent.session.pages
        agent.blank = pages[0] if pages else None

    def describe(self, agent: Agent) -> dict[str, Any]:
        tabs = []
        for page in agent.session.pages:
            if page is agent.blank:
                continue
            bid = agent.ops.browser_id(page)
            tabs.append({"browserId": bid, "url": page.url, "active": agent.active == bid})
        return {
            "agentId": agent.agent_id,
            "workspaceId": agent.workspace_id,
            "cwd": str(agent.cwd),
            "har": agent.hars,
            "options": agent.options,
            "tabs": tabs,
        }

    def agent(self, agent_id: str) -> Agent:
        a = self.agents.get(agent_id)
        if a is None:
            raise NotFound("agent")
        return a

    async def reset_agent(self, agent_id: str) -> dict[str, Any]:
        """Closes the agent's tabs and gives it a fresh profile (cookies, storage and cache empty); its HAR so far is
        written out."""
        agent = self.agent(agent_id)
        await agent.session.close()
        agent.generation += 1
        agent.active = None
        agent.ops = EngineOps(agent.session, self.quirks)
        await self._launch(agent)
        return self.describe(agent)

    async def close_agent(self, agent_id: str) -> dict[str, Any]:
        """Closes its browser (the HAR is written out) and removes its workspace and profile."""
        agent = self.agent(agent_id)
        del self.agents[agent_id]
        with contextlib.suppress(Exception):
            await agent.session.close()
        with contextlib.suppress(Exception):
            await agent.session.proxy.stop()
        shutil.rmtree(agent.cwd, ignore_errors=True)
        shutil.rmtree(agent.work, ignore_errors=True)
        return {"agentId": agent_id, "har": agent.hars}

    async def close(self) -> None:
        for agent_id in list(self.agents):
            with contextlib.suppress(Exception):
                await self.close_agent(agent_id)
        if self._engine is not None:
            with contextlib.suppress(Exception):
                await asyncio.wait_for(self._engine.stop(), 10)

    # ------------------------------------------------------------ the MCP tools

    async def call_tool(self, agent_id: str | None, name: str, args: dict[str, Any]) -> dict[str, Any]:
        """One tool for the agent the caller named: the MCP result as Paseo builds it ({content, structuredContent},
        no isError on a browser failure), or {content, isError} for an argument its schema refuses or an agent it
        does not know. agent_id None: an owner caller without an agent (no workspace)."""
        self.seq += 1
        entry: dict[str, Any] = {
            "seq": self.seq,
            "at": datetime.datetime.now(datetime.UTC).isoformat(),
            "agentId": agent_id,
            "tool": name,
            "args": args,
            "ok": False,
            "code": "",
        }
        self.calls.append(entry)
        del self.calls[:-MAX_CALLS]
        agent = None if agent_id is None else self.agents.get(agent_id)
        if agent_id is not None and agent is None:
            entry["code"] = "unknown_agent"
            return _text_error(f"Parent agent {agent_id} not found")
        if name not in TOOLS:
            entry["code"] = "unknown_tool"
            return _text_error(f"Tool {name} not found")
        try:
            _validate(name, args)
        except ValidationError as exc:
            entry["code"] = "invalid_arguments"
            return _text_error(f"MCP error -32602: Input validation error: Invalid arguments for tool {name}: {exc}")
        context: dict[str, Any] = {}
        if agent is not None:
            context = {"agentId": agent.agent_id, "cwd": str(agent.cwd), "workspaceId": agent.workspace_id}
        if isinstance(args.get("browserId"), str):
            context["browserId"] = args["browserId"]
        if agent is None:
            payload: dict[str, Any] = {
                "ok": False,
                "error": {"code": "browser_denied", "message": WORKSPACE_MESSAGE, "retryable": False},
            }
        else:
            payload = await self._run(agent, name, args)
        entry["ok"] = payload["ok"]
        entry["code"] = "" if payload["ok"] else payload["error"]["code"]
        if payload["ok"]:
            return {
                "content": [{"type": "text", "text": f"Browser {payload['result']['command']} complete."}],
                "structuredContent": {"ok": True, "result": payload["result"], "context": context},
            }
        return {
            "content": [{"type": "text", "text": payload["error"]["message"]}],
            "structuredContent": {"ok": False, "error": payload["error"], "context": context},
        }

    async def _run(self, agent: Agent, name: str, args: dict[str, Any]) -> dict[str, Any]:
        try:
            result = await asyncio.wait_for(self._tool(agent, name, args), TOOL_TIMEOUT_S + 2)
            return {"ok": True, "result": result}
        except EngineError as exc:
            return {"ok": False, "error": {"code": exc.code, "message": exc.message, "retryable": False}}
        except TimeoutError:
            return {
                "ok": False,
                "error": {"code": "browser_timeout", "message": "The browser host did not respond.", "retryable": True},
            }
        except Exception as exc:
            msg = str(exc).split("\n", 1)[0][:2000] or type(exc).__name__
            return {"ok": False, "error": {"code": "browser_unknown_error", "message": msg, "retryable": False}}

    async def _tool(self, agent: Agent, name: str, args: dict[str, Any]) -> dict[str, Any]:
        ops = agent.ops
        if name == "browser_list_tabs":
            out = await ops.list_tabs()
            out["tabs"] = [
                {**t, "workspaceId": agent.workspace_id, "isActive": t["browserId"] == agent.active,
                 "browserHost": self.host}
                for t in out["tabs"]
                if ops.page_of(t["browserId"]) is not agent.blank
            ]  # fmt: skip
            return out
        if name == "browser_new_tab":
            url = "about:blank" if args.get("url") is None else normalize_http_url(args["url"])
            out = await ops.new_tab(url)
            return {**out, "workspaceId": agent.workspace_id, "browserHost": self.host}
        if name == "browser_close_tab":
            out = await ops.close_tab(args["browserId"])
            if agent.active == args["browserId"]:
                agent.active = None
            return out
        if name == "browser_reload":
            return await ops.reload(args["browserId"])
        if name == "browser_snapshot":
            out = await ops.snapshot(args["browserId"])
            out["workspaceId"] = agent.workspace_id
            return out
        if name == "browser_evaluate":
            return await ops.evaluate(args["browserId"], args["function"], args.get("ref"))
        # browser_upload: the files come from the agent's workspace, as Paseo takes them.
        ops.page_of(args["browserId"])  # an unknown tab answers before the files are looked at
        files = workspace_files(args["filePaths"], agent.cwd)
        if files is None:
            raise EngineError("browser_unsupported", "browser_upload only accepts files inside the agent workspace.")
        payload = []
        for f in files:
            if f.stat().st_size > MAX_UPLOAD_FILE:
                raise EngineError("browser_unsupported", "the file is too large for the stand-in")
            payload.append(
                (f.name, f.read_bytes(), "application/json" if f.suffix == ".json" else "application/octet-stream")
            )
        out = await ops.upload(args["browserId"], args["ref"], payload)
        out["filePaths"] = [str(f) for f in files]
        return out

    # ------------------------------------------------------------ the bench's operations

    async def open_tab(self, agent_id: str, url: Any) -> dict[str, Any]:
        """Opens the agent's own tab at url (the tab an agent works in), waits for its load and makes it the agent's
        active tab."""
        agent = self.agent(agent_id)
        u = normalize_http_url(url or "")
        if not u:
            raise ValidationError("url")
        page = await agent.session.open_page(None)
        bid = agent.ops.browser_id(page)
        agent.active = bid
        if agent.blank is not None and not agent.blank.is_closed():
            with contextlib.suppress(Exception):
                await agent.session.close_page(agent.blank)
        agent.blank = None
        error = ""
        try:
            await page.goto(u, wait_until="load", timeout=30000)
        except Exception as exc:
            error = str(exc).split("\n", 1)[0]
        out = {"browserId": bid, "url": page.url, "title": await _title(page)}
        if error:
            out["error"] = error
        return out

    def bench_tab(self, agent_id: str, browser_id: str | None) -> Any:
        agent = self.agent(agent_id)
        bid = browser_id or agent.active
        if not bid:
            raise NotFound("tab")
        try:
            return agent.ops.page_of(bid), bid
        except EngineError:
            raise NotFound("tab") from None

    async def page_info(self, agent_id: str, browser_id: str | None) -> dict[str, Any]:
        page, bid = self.bench_tab(agent_id, browser_id)
        return {"browserId": bid, "url": page.url, "title": await _title(page)}

    async def screenshot(self, agent_id: str, browser_id: str | None, full_page: bool) -> bytes:
        page, _ = self.bench_tab(agent_id, browser_id)
        data: bytes = await page.screenshot(type="png", full_page=full_page, timeout=15000)
        return data

    async def dom(self, agent_id: str, browser_id: str | None) -> dict[str, Any]:
        """The top document's HTML with every input's, textarea's and select's value attribute and data-* attributes
        removed (input-mask helpers keep copies of a value there) and every textarea emptied."""
        page, bid = self.bench_tab(agent_id, browser_id)
        html = await page.main_frame.evaluate(_DOM_JS)
        return {"browserId": bid, "url": page.url, "html": html}

    async def act(self, agent_id: str, browser_id: str | None, steps: Any) -> dict[str, Any]:
        """Plays the agent's part on the page: steps in order, each on an element found by css, role + name, label
        or text (the nth visible match, 0 by default). It stops at the first step that fails."""
        page, _ = self.bench_tab(agent_id, browser_id)
        if not isinstance(steps, list):
            raise ValidationError("steps")
        for i, s in enumerate(steps):
            try:
                await _step(page, s if isinstance(s, dict) else {})
            except ValidationError as exc:
                raise ValidationError(f"step {i}: {exc}") from None
            except Exception as exc:
                return {"ok": False, "step": i, "error": str(exc).split("\n", 1)[0]}
        return {"ok": True, "steps": len(steps)}

    def call_log(self, agent_id: str, since: int) -> list[dict[str, Any]]:
        return [c for c in self.calls if c["seq"] > since and (not agent_id or c["agentId"] == agent_id)]


_DOM_JS = """() => {
  const root = document.documentElement.cloneNode(true);
  for (const f of root.querySelectorAll('input, textarea, select')) {
    for (const a of Array.from(f.attributes)) {
      if (a.name === 'value' || a.name.startsWith('data-')) f.removeAttribute(a.name);
    }
    if (f.tagName === 'TEXTAREA') f.textContent = '';
  }
  return '<!doctype html>\\n' + root.outerHTML;
}"""


def _locate(page: Any, s: dict[str, Any]) -> Any:
    exact = bool(s.get("exact"))
    if isinstance(s.get("css"), str):
        loc = page.locator(s["css"])
    elif isinstance(s.get("role"), str):
        loc = page.get_by_role(s["role"], name=s["name"], exact=exact) if "name" in s else page.get_by_role(s["role"])
    elif isinstance(s.get("label"), str):
        loc = page.get_by_label(s["label"], exact=exact)
    elif isinstance(s.get("text"), str):
        loc = page.get_by_text(s["text"], exact=exact)
    else:
        raise ValidationError("a step needs css, role, label or text")
    if not s.get("hidden"):
        loc = loc.filter(visible=True)
    nth = s.get("nth")
    return loc.nth(nth if isinstance(nth, int) and not isinstance(nth, bool) else 0)


def _has_target(s: dict[str, Any]) -> bool:
    return any(isinstance(s.get(k), str) for k in ("css", "role", "label", "text"))


async def _step(page: Any, s: dict[str, Any]) -> None:
    timeout = s["timeout"] if isinstance(s.get("timeout"), int | float) else 10000
    op = s.get("op")
    if op == "fill":
        await _locate(page, s).fill(str(s.get("value", "")), timeout=timeout)
    elif op == "type":
        # A person's typing: a click into the field, then one key at a time, 60-180 ms apart.
        loc = _locate(page, s)
        await loc.click(timeout=timeout)
        for ch in str(s.get("value", "")):
            await page.keyboard.type(ch)
            await asyncio.sleep((60 + secrets.randbelow(121)) / 1000)
    elif op == "click":
        await _locate(page, s).click(timeout=timeout)
    elif op == "check":
        await _locate(page, s).check(timeout=timeout)
    elif op == "select":
        await _locate(page, s).select_option(str(s.get("value", "")), timeout=timeout)
    elif op == "press":
        if not s.get("key"):
            raise ValidationError("press needs key")
        if _has_target(s):
            await _locate(page, s).press(str(s["key"]), timeout=timeout)
        else:
            await page.keyboard.press(str(s["key"]))
    elif op == "wait":
        if isinstance(s.get("ms"), int | float):
            await asyncio.sleep(s["ms"] / 1000)
        elif isinstance(s.get("selector"), str):
            await page.wait_for_selector(s["selector"], state="visible", timeout=timeout)
        elif isinstance(s.get("url"), str):
            part = s["url"]
            await page.wait_for_url(lambda u: part in u, timeout=timeout)
        else:
            raise ValidationError("wait needs ms, selector or url")
    else:
        raise ValidationError(f"unknown op {op!r}")


def _validate(name: str, a: dict[str, Any]) -> None:
    def browser_id() -> None:
        if not isinstance(a.get("browserId"), str) or not BROWSER_ID_RE.match(a["browserId"]):
            raise ValidationError("browserId must be a real id returned by browser_new_tab or browser_list_tabs")

    def ref(optional: bool) -> None:
        if optional and a.get("ref") is None:
            return
        if not isinstance(a.get("ref"), str) or not REF_RE.match(a["ref"]):
            raise ValidationError("ref")

    if name == "browser_list_tabs":
        return
    if name == "browser_new_tab":
        if a.get("url") is not None and (not isinstance(a["url"], str) or not normalize_http_url(a["url"])):
            raise ValidationError("URL must use http/https only")
        return
    browser_id()
    if name == "browser_evaluate":
        ref(True)
        if not isinstance(a.get("function"), str) or not a["function"]:
            raise ValidationError("function")
    elif name == "browser_upload":
        ref(False)
        paths = a.get("filePaths")
        if not isinstance(paths, list) or not paths or any(not isinstance(p, str) or not p for p in paths):
            raise ValidationError("filePaths")


def _text_error(text: str) -> dict[str, Any]:
    return {"content": [{"type": "text", "text": text}], "isError": True}


async def _title(page: Any) -> str:
    try:
        return str(await asyncio.wait_for(page.title(), 2))
    except Exception:
        return ""


def _no_event(ev_name: str, /, **fields: Any) -> None:
    return None


async def _no_capture(quality: int) -> bytes:
    raise RuntimeError("the stand-in has no live view")

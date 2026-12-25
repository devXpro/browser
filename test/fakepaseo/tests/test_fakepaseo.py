"""The Camoufox Paseo stand-in: its socket, the MCP endpoint as Paseo answers it, the seven tools on real pages, and
the bench's control API. Runs in the module's worker-test image (run-tests.sh), the fixture pages in a container of
their own."""

from __future__ import annotations

import asyncio
import base64
import json
import os
import re
import secrets
import signal
import stat
import sys
import tempfile
import time
from collections.abc import AsyncIterator
from pathlib import Path
from typing import Any
from urllib.parse import quote, urlsplit

import pytest
import pytest_asyncio

HERE = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(HERE))

from browser_worker.display import Xvfb  # noqa: E402
from httpd import Server  # noqa: E402
from stand import FakePaseo  # noqa: E402

PAGES = os.environ.get("WORKER_TEST_PAGES", "")
LINE_RE = re.compile(r'^\s*- ([a-z]+)(?: ("(?:[^"\\]|\\.)*"))? \[(?:[^\]]* )?ref=(@?[A-Za-z0-9_-]{1,32})\]$')


def page_url(path: str, host: str = "a.test") -> str:
    return f"http://{host}:{urlsplit(PAGES).port or 80}{path}"


class Client:
    """HTTP/1.1 over the stand-in's Unix socket, one request per connection."""

    def __init__(self, socket: str) -> None:
        self.socket = socket

    async def raw(
        self, method: str, path: str, body: Any = None, headers: dict[str, str] | None = None
    ) -> tuple[int, bytes]:
        reader, writer = await asyncio.open_unix_connection(self.socket)
        data = b"" if body is None else (body if isinstance(body, bytes) else json.dumps(body).encode())
        head = f"{method} {path} HTTP/1.1\r\nHost: x\r\nContent-Length: {len(data)}\r\nConnection: close\r\n"
        for k, v in (headers or {}).items():
            head += f"{k}: {v}\r\n"
        writer.write(head.encode() + b"\r\n" + data)
        await writer.drain()
        status_line = await reader.readline()
        n = 0
        while (line := await reader.readline()) not in (b"\r\n", b""):
            k, _, v = line.decode().partition(":")
            if k.lower() == "content-length":
                n = int(v)
        out = await reader.readexactly(n)
        writer.close()
        return int(status_line.split()[1]), out

    async def bench(self, method: str, path: str, body: Any = None) -> Any:
        status, data = await self.raw(method, path, body)
        assert status == 200, (status, data[:300])
        return data if data[:4] == b"\x89PNG" else json.loads(data)

    async def mcp(self, agent: str | None, name: str, args: dict[str, Any]) -> dict[str, Any]:
        q = "" if agent is None else "?callerAgentId=" + quote(agent)
        msg = {"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": {"name": name, "arguments": args}}
        status, data = await self.raw("POST", "/_internal/mcp/agents" + q, msg)
        assert status == 200, data
        answer = json.loads(data)
        assert answer["id"] == 7
        result: dict[str, Any] = answer["result"]
        return result

    async def ok(self, agent: str, name: str, args: dict[str, Any]) -> tuple[dict[str, Any], dict[str, Any]]:
        r = await self.mcp(agent, name, args)
        sc = r.get("structuredContent")
        assert sc and sc["ok"] is True, r
        return sc["result"], sc["context"]

    async def err(self, agent: str, name: str, args: dict[str, Any]) -> str:
        r = await self.mcp(agent, name, args)
        sc = r["structuredContent"]
        assert sc["ok"] is False and "isError" not in r, r
        return str(sc["error"]["code"])


@pytest_asyncio.fixture(scope="session")
async def stand() -> AsyncIterator[tuple[FakePaseo, Client, Path]]:
    if not PAGES:
        pytest.skip("the fixture pages must run in their own container (run-tests.sh)")
    root = Path(tempfile.mkdtemp(prefix="fp-"))
    display = Xvfb(":98", 1280, 800)
    await display.start()
    os.environ["BROWSER_SCREEN"] = "1280x800"
    fake = FakePaseo(root / "work", root / "ws", ":98", pacing=False)
    (root / "work").mkdir()
    (root / "ws").mkdir(mode=0o700)
    sock = root / "sock" / "owner.sock"
    server = Server(fake, sock, {"engine": "camoufox", "socket": str(sock)})
    await server.start()
    yield fake, Client(str(sock)), sock
    await server.stop()
    await fake.close()
    await display.stop()


async def agent_with_tab(c: Client, path: str) -> tuple[str, str, str]:
    a = await c.bench("POST", "/_bench/agents", {})
    tab = await c.bench("POST", f"/_bench/agents/{a['agentId']}/tabs", {"url": page_url(path)})
    assert "error" not in tab, tab
    return a["agentId"], tab["browserId"], a["cwd"]


def elements(snap: str) -> list[tuple[str, str, str]]:
    out = []
    for line in snap.split("\n"):
        m = LINE_RE.match(line)
        if m:
            out.append((m[1], json.loads(m[2]) if m[2] else "", m[3]))
    return out


async def test_the_socket_is_made_as_paseo_makes_it(stand: Any) -> None:
    _, c, sock = stand
    assert stat.S_ISSOCK(os.lstat(sock).st_mode) and stat.S_IMODE(os.lstat(sock).st_mode) == 0o600
    assert stat.S_IMODE(os.lstat(sock.parent).st_mode) == 0o700
    info = await c.bench("GET", "/_bench/")
    assert info["engine"] == "camoufox" and info["quirks"] is True


async def test_mcp_answers_as_paseo(stand: Any) -> None:
    _, c, _ = stand
    msg = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": "browser_list_tabs", "arguments": {}}}
    status, _ = await c.raw("POST", "/_internal/mcp/agents", msg, {"Authorization": "Bearer x"})
    assert status == 401
    assert (await c.raw("GET", "/_internal/mcp/agents"))[0] == 405
    assert (await c.raw("POST", "/_internal/mcp/agents", b"{nope"))[0] == 400
    status, data = await c.raw("POST", "/_internal/mcp/agents", {"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
    assert status == 200 and json.loads(data)["error"]["code"] == -32601
    # An agent Paseo does not know: a tool error of text only. No agent: browser_denied, no workspace.
    r = await c.mcp("no-such-agent", "browser_list_tabs", {})
    assert r["isError"] is True and "structuredContent" not in r and "not found" in r["content"][0]["text"]
    r = await c.mcp(None, "browser_list_tabs", {})
    assert r["structuredContent"]["ok"] is False and r["structuredContent"]["error"]["code"] == "browser_denied"
    assert r["structuredContent"]["context"] == {}


async def test_tools_on_a_real_page(stand: Any) -> None:
    _, c, _ = stand
    agent, own, cwd = await agent_with_tab(c, "/p/upload.html")
    assert stat.S_IMODE(os.stat(cwd).st_mode) == 0o700
    listed, ctx = await c.ok(agent, "browser_list_tabs", {})
    assert ctx["agentId"] == agent and ctx["cwd"] == cwd and ctx["workspaceId"]
    assert [t["browserId"] for t in listed["tabs"]] == [own]  # the window's own blank tab is not the agent's
    assert listed["tabs"][0]["workspaceId"] == ctx["workspaceId"] and listed["tabs"][0]["url"] == page_url(
        "/p/upload.html"
    )
    nt, _ = await c.ok(agent, "browser_new_tab", {"url": page_url("/p/upload.html")})
    bid = nt["browserId"]
    assert re.match(r"^\d{13,}-[0-9a-f]+$", bid) and nt["workspaceId"] == ctx["workspaceId"]
    deadline = time.monotonic() + 10
    while True:
        snap, _ = await c.ok(agent, "browser_snapshot", {"browserId": bid})
        if "Wybierz dokument" in snap["snapshot"]:
            break
        assert time.monotonic() < deadline
        await asyncio.sleep(0.2)
    assert snap["format"] == "aria-yaml" and snap["title"] == "Wysyłanie" and snap["workspaceId"] == ctx["workspaceId"]
    files = [LINE_RE.match(ln)[3] for ln in snap["snapshot"].split("\n") if "type=file" in ln and LINE_RE.match(ln)]
    assert len(files) == 2, snap["snapshot"]  # the labelled one, and the hidden one listed last
    ev, _ = await c.ok(agent, "browser_evaluate", {"browserId": bid, "function": "(el) => el.id", "ref": files[0]})
    assert json.loads(ev["resultJson"]) == "file"
    # An upload takes files inside the agent's workspace only, as Paseo does.
    Path(cwd, "doc.txt").write_text("drop contents here")
    up, _ = await c.ok(agent, "browser_upload", {"browserId": bid, "ref": files[0], "filePaths": ["doc.txt"]})
    assert up["filePaths"] == [str(Path(cwd, "doc.txt").resolve())]
    deadline = time.monotonic() + 5
    while True:
        ev, _ = await c.ok(agent, "browser_evaluate", {"browserId": bid, "function": "() => out.textContent"})
        if json.loads(ev["resultJson"]) == "file: doc.txt 18 drop content":
            break
        assert time.monotonic() < deadline, ev
        await asyncio.sleep(0.2)
    outside = Path(tempfile.mkdtemp()) / "x.txt"
    outside.write_text("x")
    args = {"browserId": bid, "ref": files[0], "filePaths": [str(outside)]}
    assert await c.err(agent, "browser_upload", args) == "browser_unsupported"
    # Errors as Paseo's: a stale ref, a tab of no one, a bad argument (text only).
    bad = {"browserId": bid, "function": "(e) => 1", "ref": "@e999"}
    assert await c.err(agent, "browser_evaluate", bad) == "browser_stale_ref"
    gone = {"browserId": "1765480000000-abc", "function": "() => 1"}
    assert await c.err(agent, "browser_evaluate", gone) == "browser_tab_not_found"
    r = await c.mcp(agent, "browser_evaluate", {"browserId": bid, "function": "() => 1", "ref": "e1"})
    assert r["isError"] is True and "Input validation error" in r["content"][0]["text"]
    await c.ok(agent, "browser_reload", {"browserId": bid})
    assert await c.err(agent, "browser_evaluate", {"browserId": bid, "function": "(e) => 1", "ref": files[0]}) == (
        "browser_stale_ref"
    )
    await c.ok(agent, "browser_close_tab", {"browserId": bid})
    assert await c.err(agent, "browser_close_tab", {"browserId": bid}) == "browser_tab_not_found"
    calls = (await c.bench("GET", f"/_bench/calls?agentId={agent}"))["calls"]
    assert calls[0]["tool"] == "browser_list_tabs" and all(k in calls[0] for k in ("seq", "at", "args", "ok", "code"))
    assert any(x["code"] == "browser_stale_ref" for x in calls)
    await c.bench("DELETE", f"/_bench/agents/{agent}")
    assert not Path(cwd).exists()


async def test_bench_control(stand: Any) -> None:
    _, c, _ = stand
    agent, bid, _ = await agent_with_tab(c, "/p/form.html")
    steps = [
        {"op": "type", "label": "Imię", "value": "Bella"},
        {"op": "fill", "label": "E-mail", "value": "bella@example.com"},
        {"op": "select", "label": "Miasto", "value": "wro"},
        {"op": "check", "label": "Akceptuję regulamin"},
        {"op": "click", "role": "button", "name": "Wyślij"},
        {"op": "wait", "ms": 200},
    ]
    assert await c.bench("POST", f"/_bench/agents/{agent}/act", {"steps": steps}) == {"ok": True, "steps": 6}
    failed = await c.bench(
        "POST", f"/_bench/agents/{agent}/act", {"steps": [{"op": "click", "css": "#nope", "timeout": 300}]}
    )
    assert failed["ok"] is False and failed["step"] == 0
    status, _ = await c.raw("POST", f"/_bench/agents/{agent}/act", {"steps": [{"op": "dance"}]})
    assert status == 400
    dom = await c.bench("GET", f"/_bench/agents/{agent}/dom")
    assert "wysłano: Bella|bella@example.com|wro|tak|" in dom["html"]
    assert re.search(r'<input name="email"[^>]*>', dom["html"]) and 'bella@example.com"' not in dom["html"]
    info = await c.bench("GET", f"/_bench/agents/{agent}/page?browserId={bid}")
    assert info["title"] == "Formularz" and info["browserId"] == bid
    png = await c.bench("GET", f"/_bench/agents/{agent}/screenshot")
    assert png[:8] == b"\x89PNG\r\n\x1a\n"
    # Dialogs are answered as Paseo answers them: an alert accepted, a confirm dismissed.
    await c.bench("POST", f"/_bench/agents/{agent}/tabs", {"url": page_url("/p/dialogs.html")})
    steps = [{"op": "click", "role": "button", "name": "Potwierdź"}, {"op": "wait", "ms": 300}]
    assert (await c.bench("POST", f"/_bench/agents/{agent}/act", {"steps": steps}))["ok"] is True
    assert "confirm: false" in (await c.bench("GET", f"/_bench/agents/{agent}/dom"))["html"]
    # A reset empties the profile.
    await c.bench("POST", f"/_bench/agents/{agent}/tabs", {"url": page_url("/storage/set?tag=bench")})
    await c.bench("POST", f"/_bench/agents/{agent}/tabs", {"url": page_url("/storage/check")})
    assert "cookie=bench" in (await c.bench("GET", f"/_bench/agents/{agent}/dom"))["html"]
    after = await c.bench("POST", f"/_bench/agents/{agent}/reset")
    assert after["tabs"] == []
    await c.bench("POST", f"/_bench/agents/{agent}/tabs", {"url": page_url("/storage/check")})
    await asyncio.sleep(0.5)
    assert "cookie=none" in (await c.bench("GET", f"/_bench/agents/{agent}/dom"))["html"]
    await c.bench("DELETE", "/_bench/calls")
    assert (await c.bench("GET", "/_bench/calls"))["calls"] == []
    await c.bench("DELETE", f"/_bench/agents/{agent}")
    assert (await c.raw("GET", f"/_bench/agents/{agent}"))[0] == 404


async def test_the_quirks_switch(stand: Any) -> None:
    fake, c, _ = stand
    for quirks, shown in ((True, False), (False, True)):
        fake.quirks = quirks
        try:
            agent, bid, _ = await agent_with_tab(c, "/p/engine-quirks.html")
        finally:
            fake.quirks = True
        await asyncio.sleep(0.5)
        snap, _ = await c.ok(agent, "browser_snapshot", {"browserId": bid})
        names = [n for _, n, _ in elements(snap["snapshot"])]
        assert ("Invisible field" in names) is shown and snap["truncated"] is not shown
        await c.bench("DELETE", f"/_bench/agents/{agent}")


async def test_the_command_line(tmp_path: Path) -> None:
    """main.py prints its ready line, serves, and exits cleanly on SIGTERM, its socket gone."""
    if not PAGES:
        pytest.skip("runs in run-tests.sh")
    sock = tmp_path / "s" / "owner.sock"
    proc = await asyncio.create_subprocess_exec(
        sys.executable, "-I", str(HERE / "main.py"), "--socket", str(sock), "--workspaces", str(tmp_path / "ws"),
        "--work", str(tmp_path / "w"), "--display", ":97", "--no-pacing",
        stdout=asyncio.subprocess.PIPE,
    )  # fmt: skip
    assert proc.stdout is not None
    line = await asyncio.wait_for(proc.stdout.readline(), 120)
    ready = json.loads(line)
    assert ready == {"ready": True, "socket": str(sock), "engine": "camoufox", "quirks": True}
    agent = await Client(str(sock)).bench("POST", "/_bench/agents", {"agentId": "a-" + secrets.token_hex(3)})
    assert agent["agentId"].startswith("a-")
    proc.send_signal(signal.SIGTERM)
    assert await asyncio.wait_for(proc.wait(), 60) == 0
    assert not sock.exists()


async def test_a_drop_file_reaches_the_page_as_paseo_hands_it(stand: Any) -> None:
    """vaultd's hand-over: a hidden file input first in the body (no box but a 2 px one off-screen), a file in the
    workspace's .vaultd-drop, browser_upload with an absolute path, the page reads it in its change handler."""
    _, c, _ = stand
    agent, bid, cwd = await agent_with_tab(c, "/p/engine-login.html")
    arm = """() => { const inp = document.createElement('input'); inp.type = 'file';
      inp.setAttribute('aria-label', 'vault-drop-abc123');
      inp.style.cssText = 'position:fixed;left:-10000px;top:0;width:2px;height:2px;';
      document.body.insertBefore(inp, document.body.firstChild);
      inp.addEventListener('change', async () => { window.__got = await inp.files[0].text(); inp.remove(); });
      return 'armed'; }"""
    assert json.loads(
        (await c.ok(agent, "browser_evaluate", {"browserId": bid, "function": arm}))[0]["resultJson"]
    ) == ("armed")
    snap, _ = await c.ok(agent, "browser_snapshot", {"browserId": bid})
    drop = [ref for _, n, ref in elements(snap["snapshot"]) if n == "vault-drop-abc123"]
    assert drop, snap["snapshot"]
    d = Path(cwd, ".vaultd-drop")
    d.mkdir(mode=0o700)
    payload = json.dumps({"iv": base64.b64encode(b"i" * 12).decode(), "ct": "Y2lwaGVy"})
    (d / "f00.json").write_text(payload)
    await c.ok(agent, "browser_upload", {"browserId": bid, "ref": drop[0], "filePaths": [str(d / "f00.json")]})
    deadline = time.monotonic() + 5
    while True:
        got, _ = await c.ok(agent, "browser_evaluate", {"browserId": bid, "function": "() => window.__got || ''"})
        if json.loads(got["resultJson"]) == payload:
            break
        assert time.monotonic() < deadline
        await asyncio.sleep(0.1)
    await c.bench("DELETE", f"/_bench/agents/{agent}")

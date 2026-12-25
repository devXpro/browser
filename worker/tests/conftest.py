"""Fixtures: local fixture pages, a fake main, and the real worker process connected to it."""

from __future__ import annotations

import asyncio
import json
import os
import re
import secrets
import shutil
import socket
import sys
import tempfile
import time
import urllib.request
from collections.abc import AsyncIterator, Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import Any
from urllib.parse import urlsplit

import pytest
import pytest_asyncio

sys.path.insert(0, str(Path(__file__).parent))

from fakemain import FakeMain
from pageserver import PageServer

HOSTS = ("a.test", "www.a.test", "b.test")
# The fixture pages run in a container of their own (scripts/run-tests.sh): the navigation guard refuses loopback
# and the worker's own addresses, so they cannot live in the test container.
PAGES_URL = os.environ.get("WORKER_TEST_PAGES", "")


def own_ip() -> str | None:
    """This container's own address on the test network."""
    try:
        ip = socket.gethostbyname(socket.gethostname())
    except OSError:
        return None
    return None if ip.startswith("127.") else ip


def sites_ip() -> str | None:
    """The one address the test sites resolve to: not loopback, and not this container's own."""
    try:
        ips = {socket.gethostbyname(h) for h in HOSTS}
    except OSError:
        return None
    ip = ips.pop() if len(ips) == 1 else None
    return None if ip is None or ip.startswith("127.") or ip == own_ip() else ip


def can_run_browser() -> str | None:
    if shutil.which("Xvfb") is None:
        return "no Xvfb here: browser tests run in the worker image"
    if not PAGES_URL or sites_ip() is None:
        return "the fixture pages must run in their own container (scripts/run-tests.sh)"
    return None


class RemotePages:
    """The page server of the pages container, as tests see a local PageServer: URLs, hits and posts."""

    def __init__(self, base: str) -> None:
        self._base = base.rstrip("/")
        self.port = urlsplit(base).port or 80

    def url(self, path: str, host: str = "a.test") -> str:
        return f"http://{host}:{self.port}{path}"

    def origin(self, host: str = "a.test") -> str:
        return f"http://{host}:{self.port}"

    def _state(self) -> dict[str, Any]:
        with urllib.request.urlopen(self._base + "/_state", timeout=10) as r:
            state: dict[str, Any] = json.loads(r.read())
        return state

    @property
    def hits(self) -> list[tuple[str, str]]:
        return [(h, p) for h, p in self._state()["hits"]]

    @property
    def posts(self) -> list[tuple[str, str, dict[str, str]]]:
        return [(h, p, f) for h, p, f in self._state()["posts"]]


@dataclass
class WorkerProc:
    proc: asyncio.subprocess.Process
    main: FakeMain
    work: Path
    ready: dict[str, Any]
    ready_ms: float


@pytest.fixture(scope="session")
def pages() -> Iterator[PageServer]:
    if not PAGES_URL:
        pytest.skip("the fixture pages must run in their own container (scripts/run-tests.sh)")
    remote: Any = RemotePages(PAGES_URL)
    yield remote


@pytest.fixture(scope="session")
def trap(pages: PageServer) -> Iterator[PageServer]:
    """A page server in the test container itself, on the pages' port: whatever reaches it went to an address
    the navigation guard must refuse (loopback, the worker's own address)."""
    server = PageServer(host="0.0.0.0", port=pages.port)
    server.start()
    yield server
    server.stop()


async def start_worker(
    display: str, env_extra: dict[str, str] | None = None, token: str | None = None, main_host: str | None = None
) -> tuple[WorkerProc, FakeMain]:
    main = FakeMain(token=secrets.token_urlsafe(32), worker_id="w-" + secrets.token_hex(8))
    if main_host:
        await main.start_on("0.0.0.0", 0)
    else:
        await main.start()
    # A short path, like /work in the hub's box: Chrome's singleton socket path must stay under 108 bytes.
    work = Path(tempfile.mkdtemp(prefix=f"w{display.strip(':')}-"))
    env = {
        **os.environ,
        "HUB_MODULE_URL": f"http://{main_host}:{main.port}" if main_host else main.url,
        "HUB_WORKER_ID": main.worker_id,
        "HUB_WORKER_TOKEN": token if token is not None else main.token,
        "HUB_MODULE_ID": "browser",
        "HUB_WORKER_NAME": "browser",
        "WORKER_WORK_DIR": str(work),
        "WORKER_DISPLAY": display,
        "WORKER_CONNECT_TIMEOUT_S": "20",
        "WORKER_RECONNECT_S": "10",
        "BROWSER_PACING": os.environ.get("WORKER_TEST_PACING", "off"),
        **(env_extra or {}),
    }
    started = time.monotonic()
    proc = await asyncio.create_subprocess_exec(sys.executable, "-m", "browser_worker", env=env)
    ready: dict[str, Any] = {}
    if token is None:
        ready = await main.wait_event("ready", timeout=60)
    return WorkerProc(proc, main, work, ready, (time.monotonic() - started) * 1000), main


async def stop_worker(w: WorkerProc) -> int:
    await w.main.close_worker()
    try:
        code = await asyncio.wait_for(w.proc.wait(), 30)
    except TimeoutError:
        w.proc.kill()
        code = await w.proc.wait()
    await w.main.stop()
    return code


@pytest_asyncio.fixture(scope="session")
async def worker() -> AsyncIterator[WorkerProc]:
    reason = can_run_browser()
    if reason:
        pytest.skip(reason)
    w, _ = await start_worker(":99")
    print(f"\n[timing] worker process start -> ready: {w.ready_ms:.0f} ms")
    yield w
    await stop_worker(w)


@pytest_asyncio.fixture
async def main(worker: WorkerProc) -> FakeMain:
    """The fake main, with the browser running."""
    m = worker.main
    if not m.connected.is_set():
        await asyncio.wait_for(m.connected.wait(), 30)
    tabs = await m.call_full("tabs.list")
    if not tabs["ok"]:
        await m.call("browser.launch", {"incognito": False})
    return m


def ref_of(tree: str, role: str, name: str = "") -> str:
    """The ref of the first node with this role whose line contains name."""
    for line in tree.split("\n"):
        s = line.strip()
        if s.startswith(f"- {role}") and name in s:
            m = re.search(r"\[ref=([^\]]+)\]", s)
            if m:
                return m.group(1)
    raise AssertionError(f"no {role} {name!r} in snapshot:\n{tree}")


async def snapshot(m: FakeMain, **args: Any) -> str:
    out = await m.call("page.snapshot", args or None)
    tree: str = out["tree"]
    return tree


async def vault_values(m: FakeMain, pages: PageServer, login: str, password: str) -> None:
    """What a Vault fill leaves in the active tab, for the tests of what keeps it hidden: the password in the page's
    password field (the engine empties the fields it filled, and a page that keeps its own state puts the password
    back; a page function in the page's own world puts it there here) and engine.protect, with which main hands the
    values to the worker's guards once the engine is done."""
    tabs = (await m.call("engine.tabs"))["tabs"]
    bid = next(t["browserId"] for t in tabs if t["isActive"])
    fn = (
        "() => { const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;"
        " const p = document.querySelector('input[type=password]');"
        f" set.call(p, {json.dumps(password)}); p.dispatchEvent(new Event('input', {{ bubbles: true }})); }}"
    )
    await m.call("engine.evaluate", {"browserId": bid, "function": fn})
    out = await m.call(
        "engine.protect", {"browserId": bid, "origin": pages.origin(), "login": login, "password": password}
    )
    assert out == {"command": "protect", "protected": 2, "guarded": True}, out


async def wait_tree(m: FakeMain, needle: str, timeout: float = 10.0) -> str:
    deadline = time.monotonic() + timeout
    tree = ""
    while time.monotonic() < deadline:
        tree = await snapshot(m)
        if needle in tree:
            return tree
        await asyncio.sleep(0.2)
    raise AssertionError(f"{needle!r} never showed up:\n{tree}")

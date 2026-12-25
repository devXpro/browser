"""The stand-in's HTTP side on its owner socket: Paseo's agent MCP endpoint (/_internal/mcp/agents, stateless
JSON-RPC tools/call, the owner taken without an Authorization header, ?callerAgentId= naming the agent) and the
bench's control API under /_bench/ (JSON). A small HTTP/1.1 server (keep-alive, Content-Length bodies) over a Unix
socket made as Paseo makes its owner socket: mode 0600 in a 0700 directory of the user."""

from __future__ import annotations

import asyncio
import contextlib
import json
import os
import re
from collections.abc import Awaitable, Callable
from http import HTTPStatus
from pathlib import Path
from typing import Any
from urllib.parse import parse_qs, unquote, urlsplit

from stand import FakePaseo, NotFound, ValidationError

ENDPOINT_PATH = "/_internal/mcp/agents"
MAX_BODY = 16 << 20
MAX_HEAD = 64 << 10


class Reply:
    def __init__(self, status: int, body: bytes, ctype: str = "application/json") -> None:
        self.status, self.body, self.ctype = status, body, ctype


def js(status: int, value: Any) -> Reply:
    return Reply(status, json.dumps(value, ensure_ascii=False).encode())


Route = tuple[str, re.Pattern[str], Callable[..., Awaitable[Any]]]


def routes(fake: FakePaseo, info: dict[str, Any]) -> list[Route]:
    async def index(m: Any, body: Any, q: Any) -> Any:
        return {**info, "quirks": fake.quirks, "agents": len(fake.agents)}

    async def calls(m: Any, body: Any, q: Any) -> Any:
        since = int(q.get("since", ["0"])[0] or 0)
        return {"calls": fake.call_log(q.get("agentId", [""])[0], since), "last": fake.seq}

    async def drop_calls(m: Any, body: Any, q: Any) -> Any:
        fake.calls.clear()
        return {"ok": True, "last": fake.seq}

    def tab(q: Any) -> str | None:
        return q.get("browserId", [None])[0]

    async def screenshot(m: Any, body: Any, q: Any) -> Any:
        full = q.get("fullPage", [""])[0] in ("1", "true")
        return await fake.screenshot(m[1], tab(q), full)

    return [
        ("GET", re.compile(r"^/_bench/?$"), index),
        ("POST", re.compile(r"^/_bench/agents$"), lambda m, b, q: fake.create_agent(b)),
        ("GET", re.compile(r"^/_bench/agents/([^/]+)$"), lambda m, b, q: _async(fake.describe(fake.agent(m[1])))),
        ("DELETE", re.compile(r"^/_bench/agents/([^/]+)$"), lambda m, b, q: fake.close_agent(m[1])),
        ("POST", re.compile(r"^/_bench/agents/([^/]+)/reset$"), lambda m, b, q: fake.reset_agent(m[1])),
        ("POST", re.compile(r"^/_bench/agents/([^/]+)/tabs$"), lambda m, b, q: fake.open_tab(m[1], b.get("url"))),
        (
            "POST",
            re.compile(r"^/_bench/agents/([^/]+)/act$"),
            lambda m, b, q: fake.act(m[1], b.get("browserId"), b.get("steps")),
        ),
        ("GET", re.compile(r"^/_bench/agents/([^/]+)/page$"), lambda m, b, q: fake.page_info(m[1], tab(q))),
        ("GET", re.compile(r"^/_bench/agents/([^/]+)/dom$"), lambda m, b, q: fake.dom(m[1], tab(q))),
        ("GET", re.compile(r"^/_bench/agents/([^/]+)/screenshot$"), screenshot),
        ("GET", re.compile(r"^/_bench/calls$"), calls),
        ("DELETE", re.compile(r"^/_bench/calls$"), drop_calls),
    ]


async def _async(v: Any) -> Any:
    return v


class Server:
    def __init__(self, fake: FakePaseo, socket: Path, info: dict[str, Any]) -> None:
        self.fake = fake
        self.socket = socket
        self.routes = routes(fake, info)
        self._server: asyncio.base_events.Server | None = None
        self._conns: set[asyncio.Task[Any]] = set()

    async def start(self) -> None:
        d = self.socket.parent
        if not d.exists():
            d.mkdir(mode=0o700, parents=True)
        if self.socket.is_socket():
            self.socket.unlink()  # one a stopped stand-in left
        elif self.socket.exists():
            raise OSError("the socket path holds another file")
        old = os.umask(0o177)
        try:
            self._server = await asyncio.start_unix_server(self._client, path=str(self.socket))
        finally:
            os.umask(old)
        os.chmod(self.socket, 0o600)

    async def stop(self) -> None:
        if self._server is not None:
            self._server.close()
            for t in list(self._conns):
                t.cancel()
            with contextlib.suppress(Exception):
                await asyncio.wait_for(self._server.wait_closed(), 5)
        with contextlib.suppress(OSError):
            self.socket.unlink()

    async def _client(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        task = asyncio.current_task()
        if task is not None:
            self._conns.add(task)
        try:
            while True:
                req = await _read_request(reader)
                if req is None:
                    break
                method, target, headers, body = req
                try:
                    reply = await self._handle(method, target, headers, body)
                except Exception as exc:
                    reply = js(500, {"error": str(exc).split("\n", 1)[0]})
                close = headers.get("connection", "").lower() == "close"
                head = (
                    f"HTTP/1.1 {reply.status} {HTTPStatus(reply.status).phrase}\r\n"
                    f"Content-Type: {reply.ctype}\r\nContent-Length: {len(reply.body)}\r\n"
                    f"Connection: {'close' if close else 'keep-alive'}\r\n\r\n"
                )
                writer.write(head.encode() + reply.body)
                await writer.drain()
                if close:
                    break
        except asyncio.IncompleteReadError, ConnectionError, ValueError:
            pass
        finally:
            if task is not None:
                self._conns.discard(task)
            writer.close()
            with contextlib.suppress(Exception):
                await writer.wait_closed()

    async def _handle(self, method: str, target: str, headers: dict[str, str], body: bytes) -> Reply:
        u = urlsplit(target)
        q = parse_qs(u.query, keep_blank_values=True)
        if u.path == ENDPOINT_PATH:
            return await self._mcp(method, headers, body, q)
        if u.path == "/_bench" or u.path.startswith("/_bench/"):
            return await self._bench(method, u.path, body, q)
        return js(404, {"error": "Not found"})

    async def _mcp(self, method: str, headers: dict[str, str], body: bytes, q: dict[str, list[str]]) -> Reply:
        # On the owner socket Paseo takes a caller without credentials as the owner; one that carries a bearer it does
        # not know is unauthorized (the stand-in has no agent tokens).
        if "authorization" in headers:
            return js(401, {"error": "Unauthorized"})
        if method != "POST":
            return js(405, {"error": "Method not allowed"})
        try:
            msg = json.loads(body)
        except ValueError:
            return js(400, {"jsonrpc": "2.0", "id": None, "error": {"code": -32700, "message": "Parse error"}})
        if not isinstance(msg, dict) or msg.get("jsonrpc") != "2.0" or msg.get("method") != "tools/call":
            mid = msg.get("id") if isinstance(msg, dict) else None
            return js(200, {"jsonrpc": "2.0", "id": mid, "error": {"code": -32601, "message": "Method not found"}})
        callers = q.get("callerAgentId", [])
        agent_id = ",".join(dict.fromkeys(callers)) if callers else None
        params = msg.get("params") if isinstance(msg.get("params"), dict) else {}
        name = params.get("name") if isinstance(params.get("name"), str) else ""
        args = params.get("arguments") if isinstance(params.get("arguments"), dict) else {}
        result = await self.fake.call_tool(agent_id, name, args)
        return js(200, {"jsonrpc": "2.0", "id": msg.get("id"), "result": result})

    async def _bench(self, method: str, path: str, body: bytes, q: dict[str, list[str]]) -> Reply:
        for verb, rx, fn in self.routes:
            m = rx.match(path)
            if m is None or verb != method:
                continue
            data: Any = {}
            if method == "POST" and body:
                try:
                    data = json.loads(body)
                except ValueError:
                    return js(400, {"error": "bad JSON"})
                if not isinstance(data, dict):
                    return js(400, {"error": "bad JSON"})
            groups = [m[0], *(unquote(g) for g in m.groups())]
            try:
                out = await fn(groups, data, q)
            except NotFound as exc:
                return js(404, {"error": f"no such {exc}"})
            except ValidationError as exc:
                return js(400, {"error": str(exc)})
            if isinstance(out, bytes):
                return Reply(200, out, "image/png")
            return js(200, out)
        return js(404, {"error": "Not found"})


async def _read_request(reader: asyncio.StreamReader) -> tuple[str, str, dict[str, str], bytes] | None:
    try:
        head = await reader.readuntil(b"\r\n\r\n")
    except asyncio.IncompleteReadError as exc:
        if not exc.partial:
            return None
        raise
    except asyncio.LimitOverrunError as exc:
        raise ValueError("request head too large") from exc
    if len(head) > MAX_HEAD:
        raise ValueError("request head too large")
    lines = head.decode("latin-1").split("\r\n")
    method, target, _ = lines[0].split(" ", 2)
    headers: dict[str, str] = {}
    for line in lines[1:]:
        if ":" in line:
            k, v = line.split(":", 1)
            headers[k.strip().lower()] = v.strip()
    if "chunked" in headers.get("transfer-encoding", "").lower():
        raise ValueError("chunked bodies are not taken")
    n = int(headers.get("content-length", "0") or 0)
    if n < 0 or n > MAX_BODY:
        raise ValueError("body too large")
    body = await reader.readexactly(n) if n else b""
    return method, target, headers, body

"""A fake main process speaking the worker protocol (design file section 2), for the tests."""

from __future__ import annotations

import asyncio
import hashlib
import json
import struct
from dataclasses import dataclass, field
from typing import Any

from websockets.asyncio.server import Server, ServerConnection, serve
from websockets.datastructures import Headers
from websockets.http11 import Request, Response

HEADER = struct.Struct(">BI")


class MainError(Exception):
    def __init__(self, code: str, message: str) -> None:
        super().__init__(f"{code}: {message}")
        self.code = code
        self.message = message


@dataclass
class FakeMain:
    token: str
    worker_id: str
    server: Server | None = None
    port: int = 0
    conn: ServerConnection | None = None
    connected: asyncio.Event = field(default_factory=asyncio.Event)
    events: list[dict[str, Any]] = field(default_factory=list)
    texts: list[str] = field(default_factory=list)
    rejected: int = 0
    _event_cond: asyncio.Condition = field(default_factory=asyncio.Condition)
    _pending: dict[int, asyncio.Future[dict[str, Any]]] = field(default_factory=dict)
    _chunks: dict[int, list[tuple[int, bytes]]] = field(default_factory=dict)
    frames: asyncio.Queue[bytes] = field(default_factory=asyncio.Queue)
    _next_id: int = 0

    async def start(self) -> None:
        await self.start_on("127.0.0.1", 0)

    async def start_on(self, host: str, port: int) -> None:
        self.server = await serve(
            self._handler,
            host,
            port,
            process_request=self._check,
            max_size=16 * 1024 * 1024,
            compression=None,
        )
        sock = next(iter(self.server.sockets))
        self.port = sock.getsockname()[1]

    @property
    def url(self) -> str:
        return f"http://127.0.0.1:{self.port}"

    def _check(self, conn: ServerConnection, request: Request) -> Response | None:
        ok = (
            request.path == "/worker/connect"
            and request.headers.get("Authorization") == "Bearer " + self.token
            and request.headers.get("X-Worker-Id") == self.worker_id
        )
        if ok:
            return None
        self.rejected += 1
        return Response(403, "Forbidden", Headers(), b"no such worker\n")

    async def _handler(self, conn: ServerConnection) -> None:
        self.conn = conn
        self.connected.set()
        try:
            async for message in conn:
                if isinstance(message, str):
                    await self._on_text(message)
                else:
                    self._on_binary(message)
        finally:
            self.connected.clear()
            for fut in self._pending.values():
                if not fut.done():
                    fut.set_exception(ConnectionError("worker disconnected"))

    async def _on_text(self, text: str) -> None:
        self.texts.append(text)
        obj = json.loads(text)
        if "ev" in obj:
            async with self._event_cond:
                self.events.append(obj)
                self._event_cond.notify_all()
            return
        fut = self._pending.get(obj["id"])
        if fut is not None and not fut.done():
            fut.set_result(obj)

    def _on_binary(self, data: bytes) -> None:
        kind, rid = HEADER.unpack_from(data)
        payload = data[HEADER.size :]
        if kind == 0x01:
            self.frames.put_nowait(payload)
            return
        self._chunks.setdefault(rid, []).append((kind, payload))

    def new_id(self) -> int:
        self._next_id += 1
        return self._next_id

    async def raw(self, text: str) -> None:
        assert self.conn is not None
        await self.conn.send(text)

    async def call_full(self, op: str, args: dict[str, Any] | None = None, timeout: float = 90) -> dict[str, Any]:
        rid = self.new_id()
        fut: asyncio.Future[dict[str, Any]] = asyncio.get_running_loop().create_future()
        self._pending[rid] = fut
        msg: dict[str, Any] = {"id": rid, "op": op}
        if args is not None:
            msg["args"] = args
        assert self.conn is not None, "the worker is not connected"
        await self.conn.send(json.dumps(msg))
        try:
            return await asyncio.wait_for(fut, timeout)
        finally:
            self._pending.pop(rid, None)

    async def call(self, op: str, args: dict[str, Any] | None = None, timeout: float = 90) -> dict[str, Any]:
        answer = await self.call_full(op, args, timeout)
        if not answer["ok"]:
            raise MainError(answer["error"]["code"], answer["error"]["message"])
        result: dict[str, Any] = answer["result"]
        return result

    async def call_stream(
        self, op: str, args: dict[str, Any] | None = None, timeout: float = 120
    ) -> tuple[dict[str, Any], bytes, set[int]]:
        """Calls an op that streams bytes back; checks size and SHA-256 from the answer."""
        rid = self._next_id + 1
        result = await self.call(op, args, timeout)
        parts = self._chunks.pop(rid, [])
        data = b"".join(p for _, p in parts)
        assert result["size"] == len(data), (result["size"], len(data))
        assert result["sha256"] == hashlib.sha256(data).hexdigest()
        return result, data, {k for k, _ in parts}

    async def send_stream(
        self,
        op: str,
        args: dict[str, Any],
        data: bytes,
        kind: int,
        chunk: int = 64 * 1024,
        order: str = "request_first",
        with_size: bool = True,
        timeout: float = 120,
    ) -> dict[str, Any]:
        """Streams data to the worker with an op: request then chunks (or chunks then request)."""
        rid = self.new_id()
        fut: asyncio.Future[dict[str, Any]] = asyncio.get_running_loop().create_future()
        self._pending[rid] = fut
        a = dict(args)
        if with_size:
            a.update(size=len(data), sha256=hashlib.sha256(data).hexdigest())
        req = json.dumps({"id": rid, "op": op, "args": a})
        frames = [HEADER.pack(kind, rid) + data[o : o + chunk] for o in range(0, len(data), chunk)]
        assert self.conn is not None
        if order == "request_first":
            await self.conn.send(req)
            for f in frames:
                await self.conn.send(f)
            if not with_size:
                await self.conn.send(HEADER.pack(kind, rid))
        else:
            for f in frames:
                await self.conn.send(f)
            await self.conn.send(req)
        try:
            answer = await asyncio.wait_for(fut, timeout)
        finally:
            self._pending.pop(rid, None)
        if not answer["ok"]:
            raise MainError(answer["error"]["code"], answer["error"]["message"])
        result: dict[str, Any] = answer["result"]
        return result

    async def wait_event(self, ev_name: str, /, timeout: float = 30, **match: Any) -> dict[str, Any]:
        """The first event `ev_name` (seen before or after the call) whose fields equal `match`."""

        def found() -> dict[str, Any] | None:
            for ev in self.events:
                if ev.get("ev") == ev_name and all(ev.get(k) == v for k, v in match.items()):
                    return ev
            return None

        async def waiter() -> dict[str, Any]:
            async with self._event_cond:
                while (ev := found()) is None:
                    await self._event_cond.wait()
                return ev

        return await asyncio.wait_for(waiter(), timeout)

    def clear_events(self, name: str | None = None) -> None:
        self.events[:] = [e for e in self.events if name is not None and e.get("ev") != name]

    async def close_worker(self) -> None:
        if self.conn is not None:
            await self.conn.close(1000, "done")

    async def stop(self) -> None:
        if self.server is not None:
            self.server.close()
            await self.server.wait_closed()

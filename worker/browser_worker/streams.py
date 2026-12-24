"""Byte streams: inbound chunks from main into temp files, outbound files and buffers to main in chunks."""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import os
import time
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, BinaryIO

from .protocol import ErrorCode, OpError, pack_binary

CHUNK = 256 * 1024
# A stream main started but never finished is dropped after this long without a chunk.
STALE_S = 120.0


@dataclass
class Inbound:
    path: Path
    fh: BinaryIO
    sha: Any = field(default_factory=hashlib.sha256)
    size: int = 0
    ended: bool = False  # an empty chunk arrived
    expected: int | None = None
    waiter: asyncio.Event = field(default_factory=asyncio.Event)
    touched: float = field(default_factory=time.monotonic)


@dataclass(frozen=True, slots=True)
class Received:
    path: Path
    size: int
    sha256: str


class InboundStreams:
    """Collects main's chunks per request id. Chunks may come before or after their request."""

    def __init__(self, tmp_dir: Path, limit: int) -> None:
        self._tmp = tmp_dir
        self._limit = limit
        self._streams: dict[int, Inbound] = {}

    def _open(self, rid: int) -> Inbound:
        st = self._streams.get(rid)
        if st is None:
            self._tmp.mkdir(parents=True, exist_ok=True)
            path = self._tmp / f"in-{rid}-{os.getpid()}"
            st = Inbound(path=path, fh=path.open("wb"))
            self._streams[rid] = st
        return st

    def feed(self, rid: int, payload: memoryview) -> None:
        st = self._open(rid)
        st.touched = time.monotonic()
        if len(payload) == 0:
            st.ended = True
        elif st.size + len(payload) > self._limit:
            st.ended = True
            st.size = self._limit + 1
        else:
            st.fh.write(payload)
            st.sha.update(payload)
            st.size += len(payload)
        if st.ended or (st.expected is not None and st.size >= st.expected):
            st.waiter.set()

    def announce(self, rid: int) -> bool:
        """Called when the request of a stream arrives, in frame order. True if its chunks came first."""
        had_chunks = rid in self._streams
        self._open(rid)
        return had_chunks

    async def receive(
        self, rid: int, size: int | None, sha256: str | None, timeout: float, had_chunks: bool
    ) -> Received:
        """Waits for the stream of request `rid` and returns its temp file. The caller deletes the file."""
        if size is not None and (size < 0 or size > self._limit):
            self.discard(rid)
            raise OpError(ErrorCode.TOO_LARGE, f"stream of {size} bytes is over the limit")
        st = self._open(rid)
        st.expected = size
        try:
            if size is None and had_chunks:
                pass  # chunks first, then the request: the request ends the stream
            elif size is not None and st.size >= size:
                pass
            elif not st.ended:
                try:
                    await asyncio.wait_for(st.waiter.wait(), timeout)
                except TimeoutError as exc:
                    raise OpError(ErrorCode.TIMEOUT, "the stream did not finish in time") from exc
            st.fh.close()
            if st.size > self._limit:
                raise OpError(ErrorCode.TOO_LARGE, "stream is over the limit")
            if size is not None and st.size != size:
                raise OpError(ErrorCode.INTEGRITY, f"stream has {st.size} bytes, expected {size}")
            digest = st.sha.hexdigest()
            if sha256 is not None and digest != sha256.lower():
                raise OpError(ErrorCode.INTEGRITY, "stream SHA-256 does not match")
            return Received(path=st.path, size=st.size, sha256=digest)
        except BaseException:
            st.fh.close()
            with contextlib.suppress(OSError):
                st.path.unlink()
            raise
        finally:
            self._streams.pop(rid, None)

    def discard(self, rid: int) -> None:
        st = self._streams.pop(rid, None)
        if st is not None:
            st.fh.close()
            with contextlib.suppress(OSError):
                st.path.unlink()

    def drop_stale(self) -> None:
        now = time.monotonic()
        for rid, st in list(self._streams.items()):
            if st.expected is None and now - st.touched > STALE_S:
                st.fh.close()
                with contextlib.suppress(OSError):
                    st.path.unlink()
                del self._streams[rid]


Sender = Callable[[bytes], Awaitable[None]]


async def send_file(send: Sender, kind: int, rid: int, path: Path) -> tuple[int, str]:
    """Streams a file as chunks of `kind` and returns its size and SHA-256."""
    sha = hashlib.sha256()
    size = 0
    loop = asyncio.get_running_loop()
    with path.open("rb") as fh:
        while True:
            chunk = await loop.run_in_executor(None, fh.read, CHUNK)
            if not chunk:
                break
            sha.update(chunk)
            size += len(chunk)
            await send(pack_binary(kind, rid, chunk))
    return size, sha.hexdigest()


async def send_bytes(send: Sender, kind: int, rid: int, data: bytes) -> tuple[int, str]:
    for off in range(0, len(data), CHUNK):
        await send(pack_binary(kind, rid, data[off : off + CHUNK]))
    return len(data), hashlib.sha256(data).hexdigest()

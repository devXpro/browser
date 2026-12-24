"""The Xvfb display the browser draws on; the live view captures it and injects input into it."""

from __future__ import annotations

import asyncio
import contextlib
import logging
import os

log = logging.getLogger("worker.display")


class DisplayError(Exception):
    pass


class Xvfb:
    def __init__(self, display: str, width: int, height: int) -> None:
        self.display = display
        self.width = width
        self.height = height
        self._proc: asyncio.subprocess.Process | None = None

    @property
    def running(self) -> bool:
        return self._proc is not None and self._proc.returncode is None

    async def start(self, timeout: float = 10.0) -> None:
        read_fd, write_fd = os.pipe()
        try:
            self._proc = await asyncio.create_subprocess_exec(
                "Xvfb",
                self.display,
                "-screen",
                "0",
                f"{self.width}x{self.height}x24",
                "-dpi",
                "96",
                "-nolisten",
                "tcp",
                "-noreset",
                "+extension",
                "XTEST",
                "+extension",
                "RANDR",
                "-displayfd",
                str(write_fd),
                pass_fds=(write_fd,),
                stdin=asyncio.subprocess.DEVNULL,
                stdout=asyncio.subprocess.DEVNULL,
                stderr=asyncio.subprocess.PIPE,
            )
        finally:
            os.close(write_fd)
        loop = asyncio.get_running_loop()
        reader = asyncio.StreamReader()
        transport, _ = await loop.connect_read_pipe(
            lambda: asyncio.StreamReaderProtocol(reader), os.fdopen(read_fd, "rb", 0)
        )
        try:
            line = await asyncio.wait_for(reader.readline(), timeout)
        except TimeoutError as exc:
            await self.stop()
            raise DisplayError("Xvfb did not start in time") from exc
        finally:
            transport.close()
        if not line.strip():
            err = b""
            if self._proc and self._proc.stderr:
                with contextlib.suppress(Exception):
                    err = await asyncio.wait_for(self._proc.stderr.read(2000), 1)
            await self.stop()
            raise DisplayError("Xvfb exited: " + err.decode(errors="replace").strip()[-300:])
        if self._proc and self._proc.stderr:
            asyncio.get_running_loop().create_task(self._drain_stderr(self._proc.stderr))
        log.info("Xvfb ready on %s (%dx%d)", self.display, self.width, self.height)

    async def _drain_stderr(self, stream: asyncio.StreamReader) -> None:
        while await stream.readline():
            pass

    async def wait(self) -> int:
        if self._proc is None:
            return 0
        return await self._proc.wait()

    async def stop(self) -> None:
        proc = self._proc
        if proc is None or proc.returncode is not None:
            return
        proc.terminate()
        try:
            await asyncio.wait_for(proc.wait(), 3)
        except TimeoutError:
            proc.kill()
            await proc.wait()

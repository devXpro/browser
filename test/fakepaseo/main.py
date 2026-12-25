"""fakepaseo (Camoufox): a stand-in for the Paseo daemon's agent MCP endpoint, for the fill bench (README.md). It
answers the seven browser tools vaultd's Paseo backend calls with the browser module's own engine operations on
Camoufox, on an owner socket made as Paseo makes it, plus the bench's control API under /_bench/.

    python -I main.py --socket <path> --workspaces <dir> [--work <dir>] [--display :99] [--no-quirks] [--no-pacing]
                      [--secure-hosts host,...]

It prints one JSON line {"ready": true, "socket": ...} once it listens, and exits cleanly on SIGTERM or SIGINT.
Exit codes: 2 bad arguments or socket, 3 the display or the browser could not start.
"""

from __future__ import annotations

import argparse
import asyncio
import contextlib
import json
import logging
import os
import signal
import sys
import tempfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from browser_worker.app import own_dirs
from browser_worker.display import DisplayError, Xvfb
from httpd import Server
from stand import FakePaseo

MAX_SOCKET_PATH = 103  # Paseo's longest owner socket path (sockaddr_un.sun_path on macOS)


def parse(argv: list[str]) -> argparse.Namespace:
    p = argparse.ArgumentParser(prog="fakepaseo", description="A Paseo stand-in on Camoufox for the fill bench.")
    p.add_argument("--socket", required=True, help="the owner socket to serve on (its directory: 0700)")
    p.add_argument("--workspaces", required=True, help="where agents' workspace directories go (vaultd reads them)")
    p.add_argument("--work", default="", help="the browsers' profiles and caches (default: a new temporary dir)")
    p.add_argument("--display", default=":99", help="the Xvfb display it starts")
    p.add_argument("--screen", default="1280x800")
    p.add_argument("--no-quirks", action="store_true", help="no Paseo snapshot cuts and opacity rule")
    p.add_argument("--no-pacing", action="store_true", help="no human pacing in the browser (tests)")
    p.add_argument(
        "--secure-hosts",
        default="",
        help="comma-separated plain-http hosts treated as secure contexts (local fake sites; WebCrypto needs one)",
    )
    return p.parse_args(argv)


async def run(a: argparse.Namespace) -> int:
    sock = Path(a.socket).absolute()
    if len(str(sock).encode()) > MAX_SOCKET_PATH:
        print("fakepaseo: socket path too long", file=sys.stderr)
        return 2
    workspaces = Path(a.workspaces).absolute()
    workspaces.mkdir(mode=0o700, parents=True, exist_ok=True)
    work = Path(a.work).absolute() if a.work else Path(tempfile.mkdtemp(prefix="fakepaseo-"))
    work.mkdir(parents=True, exist_ok=True)
    os.environ["BROWSER_SCREEN"] = a.screen
    hosts = tuple(h.strip() for h in a.secure_hosts.split(",") if h.strip())
    fake = FakePaseo(work, workspaces, a.display, quirks=not a.no_quirks, pacing=not a.no_pacing, secure_hosts=hosts)
    own_dirs(fake.settings(work))
    w, h = (int(v) for v in a.screen.split("x", 1))
    display = Xvfb(a.display, w, h)
    try:
        await display.start()
    except DisplayError as exc:
        print(f"fakepaseo: {exc}", file=sys.stderr)
        return 3
    try:
        await fake.engine()
    except Exception as exc:
        print(f"fakepaseo: browser: {str(exc).splitlines()[0] if str(exc) else type(exc).__name__}", file=sys.stderr)
        await display.stop()
        return 3
    server = Server(fake, sock, {"engine": "camoufox", "socket": str(sock)})
    try:
        await server.start()
    except OSError as exc:
        print(f"fakepaseo: socket: {exc}", file=sys.stderr)
        await fake.close()
        await display.stop()
        return 2
    stop = asyncio.Event()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(sig, stop.set)
    ready = {"ready": True, "socket": str(sock), "engine": "camoufox", "quirks": fake.quirks}
    print(json.dumps(ready), flush=True)
    await stop.wait()
    await server.stop()
    await fake.close()
    await display.stop()
    return 0


def main() -> int:
    logging.basicConfig(level=logging.WARNING, stream=sys.stderr, format="%(levelname)s %(name)s: %(message)s")
    a = parse(sys.argv[1:])
    loop = asyncio.new_event_loop()
    asyncio.set_event_loop(loop)
    code = loop.run_until_complete(run(a))
    sys.stdout.flush()
    sys.stderr.flush()
    with contextlib.suppress(Exception):
        logging.shutdown()
    os._exit(code)  # a library task that ignores cancellation must not keep the process alive (as the worker)


if __name__ == "__main__":
    main()

"""A fake main in its own container, for timing a real worker container: prints JSON lines with wall-clock times.

Usage (inside the test image): python tests/tools/fake_main_cli.py --port 8080 --token T --worker-id W
"""

from __future__ import annotations

import argparse
import asyncio
import json
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from fakemain import FakeMain
from pageserver import PageServer


def say(**fields: object) -> None:
    print(json.dumps({"t": round(time.time(), 3), **fields}), flush=True)


async def serve_pages(port: int) -> int:
    pages = PageServer(host="0.0.0.0", port=port)
    pages.start()
    say(step="pages", port=pages.port)
    await asyncio.Event().wait()
    return 0


async def run(args: argparse.Namespace) -> int:
    if args.pages_only:
        return await serve_pages(args.port)
    main = FakeMain(token=args.token, worker_id=args.worker_id)
    await main.start_on("0.0.0.0", args.port)
    say(step="listening")
    ready = await main.wait_event("ready", timeout=args.timeout)
    say(step="ready", uptime_ms=ready.get("uptime_ms"), engine=ready.get("engine"))
    t0 = time.monotonic()
    launched = await main.call("browser.launch", {"incognito": False}, timeout=120)
    say(step="launched", ms=int((time.monotonic() - t0) * 1000), engine_launch_ms=launched.get("launch_ms"))
    t0 = time.monotonic()
    nav = await main.call("page.navigate", {"url": f"{args.pages_base}/p/form.html"})
    say(step="page", ms=int((time.monotonic() - t0) * 1000), title=nav.get("title"))
    t0 = time.monotonic()
    snap = await main.call("page.snapshot", {})
    say(step="snapshot", ms=int((time.monotonic() - t0) * 1000), chars=len(snap["tree"]))
    if args.hold:
        say(step="holding", seconds=args.hold)
        await asyncio.sleep(args.hold)
    t0 = time.monotonic()
    prof, data, _ = await main.call_stream("profile.get")
    say(step="profile", ms=int((time.monotonic() - t0) * 1000), bytes=len(data), files=prof["files"])
    await main.close_worker()
    await asyncio.sleep(0.5)
    await main.stop()
    return 0


if __name__ == "__main__":
    p = argparse.ArgumentParser()
    p.add_argument("--port", type=int, default=8080)
    p.add_argument("--token", default="")
    p.add_argument("--worker-id", default="")
    p.add_argument("--pages-base", default="http://brm-p4-pages:8081")
    p.add_argument("--pages-only", action="store_true", help="serve the fixture pages only (another container)")
    p.add_argument("--timeout", type=float, default=120)
    p.add_argument("--hold", type=float, default=0, help="seconds to keep the browser open before profile.get")
    raise SystemExit(asyncio.run(run(p.parse_args())))

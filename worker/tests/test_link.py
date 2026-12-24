"""The worker's link to main: refusal, reconnect after a drop, normal shutdown."""

from __future__ import annotations

import asyncio

import pytest
from conftest import can_run_browser, start_worker, stop_worker

pytestmark = pytest.mark.browser


@pytest.fixture(autouse=True)
def _needs_display() -> None:
    reason = can_run_browser()
    if reason:
        pytest.skip(reason)


async def test_wrong_token_is_refused_and_worker_exits() -> None:
    w, main = await start_worker(":97", token="not-the-token")
    code = await asyncio.wait_for(w.proc.wait(), 30)
    assert code == 3 and main.rejected >= 1 and not main.events
    await main.stop()


async def test_reconnects_after_a_drop_and_says_resumed() -> None:
    w, main = await start_worker(":98")
    assert w.ready["resumed"] is False
    assert main.conn is not None and main.conn.transport is not None
    main.events.clear()
    main.conn.transport.abort()  # no close frame: a network drop
    ready = await main.wait_event("ready", timeout=30)
    assert ready["resumed"] is True and ready["browser"] is False
    assert (await main.call_full("tabs.list"))["error"]["code"] == "no_browser"
    assert await stop_worker(w) == 0

"""Human-like pacing of act ops: small random pauses, typing rhythm, mouse travel. Off in tests."""

from __future__ import annotations

import asyncio
import random
import time
from typing import Any

KEY_GAP_MS = (45.0, 140.0)
# Long texts type faster: the gaps of a whole text add up to about this at most (the page's own key handlers come on
# top, which is why type_into also takes a deadline).
TYPE_BUDGET_MS = 6000.0


class Pacing:
    def __init__(self, enabled: bool, rng: random.Random | None = None) -> None:
        self.enabled = enabled
        self._rng = rng or random.SystemRandom()

    async def pause(self, lo: float = 0.12, hi: float = 0.55) -> None:
        if self.enabled:
            await asyncio.sleep(self._rng.uniform(lo, hi))

    def key_delay_ms(self, text_len: int) -> float:
        """Delay between keystrokes; long texts type faster so one op stays within a few seconds."""
        if not self.enabled or text_len == 0:
            return 0.0
        return min(self._rng.uniform(*KEY_GAP_MS), TYPE_BUDGET_MS / text_len)

    async def type_into(self, field: Any, keyboard: Any, text: str, deadline: float) -> int:
        """Types text into a field (a Locator) as a person: key by key, each gap drawn anew (one fixed delay for a
        whole text is no person's). The first key goes through the field, which focuses it; the rest through the
        keyboard, into whatever has the focus then, as a person's keys would. Stops at deadline (time.monotonic()):
        a page whose key handlers are slow may not take a long text in an op's time. Returns how many characters it
        typed."""
        if not text:
            return 0
        await field.press_sequentially(text[0], timeout=10000)
        typed = 1
        for ch in text[1:]:
            if time.monotonic() >= deadline:
                break
            if self.enabled:
                await asyncio.sleep(self.key_delay_ms(len(text)) / 1000)
            await keyboard.type(ch)
            typed += 1
        return typed

    def click_hold_ms(self) -> float:
        return self._rng.uniform(40.0, 110.0) if self.enabled else 0.0

    def mouse_steps(self) -> int:
        return self._rng.randint(8, 22) if self.enabled else 1

    def point_in(self, x: float, y: float, w: float, h: float) -> tuple[float, float]:
        """A point near the centre of a box, never on its edge."""
        if not self.enabled:
            return x + w / 2, y + h / 2
        dx = max(-0.3, min(0.3, self._rng.gauss(0, 0.12))) * w
        dy = max(-0.3, min(0.3, self._rng.gauss(0, 0.12))) * h
        return x + w / 2 + dx, y + h / 2 + dy

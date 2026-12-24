"""Human-like pacing of act ops: small random pauses, typing rhythm, mouse travel. Off in tests."""

from __future__ import annotations

import asyncio
import random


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
        return min(self._rng.uniform(45.0, 140.0), 6000.0 / text_len)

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

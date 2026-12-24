"""The live view's XTest input on a fake X display and a fake clock: the wheel's notches and the person's typing
cadence, as the page would see them."""

from __future__ import annotations

import itertools
import statistics
from types import SimpleNamespace
from typing import Any

import pytest
from Xlib import XK, X

from browser_worker import xinput

MODIFIER_NAMES = (
    "Shift_L", "Shift_R", "Control_L", "Control_R", "Alt_L", "Alt_R", "Meta_L", "Meta_R", "ISO_Level3_Shift",
    "Mode_switch", "Super_L", "Super_R", "Hyper_L", "Hyper_R", "Return", "Tab", "BackSpace",
)  # fmt: skip


class FakeClock:
    def __init__(self) -> None:
        self.t = 1000.0

    def monotonic(self) -> float:
        return self.t

    def sleep(self, s: float) -> None:
        assert s >= 0
        self.t += s


class FakeX:
    """Just enough of an Xlib display for XInput: a keymap, the pointer, and every faked event with its time."""

    def __init__(self, clock: FakeClock) -> None:
        self.clock = clock
        self.events: list[tuple[float, int, int, int, int]] = []
        self.at = (0, 0)
        self.keys: dict[int, int] = {cp: 10 + i for i, cp in enumerate(range(0x20, 0x7F))}
        for i, name in enumerate(MODIFIER_NAMES):
            self.keys[XK.string_to_keysym(name)] = 120 + i
        self.display = SimpleNamespace(info=SimpleNamespace(min_keycode=8, max_keycode=255))

    def has_extension(self, _name: str) -> bool:
        return True

    def get_keyboard_mapping(self, lo: int, count: int) -> list[list[int]]:
        used = set(self.keys.values())
        return [[1] if lo + i in used else [0] for i in range(count)]

    def keysym_to_keycodes(self, ks: int) -> list[tuple[int, int]]:
        return [(self.keys[ks], 0)] if ks in self.keys else []

    def keysym_to_keycode(self, ks: int) -> int:
        return self.keys.get(ks, 0)

    def change_keyboard_mapping(self, keycode: int, syms: list[tuple[int, int]]) -> None:
        self.keys[syms[0][0]] = keycode

    def sync(self) -> None:
        pass

    def pending_events(self) -> int:
        return 0

    def query_keymap(self) -> list[int]:
        return [0] * 32

    def screen(self) -> Any:
        pointer = SimpleNamespace(root_x=self.at[0], root_y=self.at[1])
        return SimpleNamespace(root=SimpleNamespace(query_pointer=lambda: pointer))

    def close(self) -> None:
        pass

    def fake_input(self, _d: Any, kind: int, detail: int = 0, x: int = 0, y: int = 0) -> None:
        self.events.append((self.clock.t, kind, detail, x, y))
        if kind == X.MotionNotify:
            self.at = (x, y)

    def times(self, kind: int, detail: int | None = None) -> list[float]:
        return [t for t, k, d, _, _ in self.events if k == kind and (detail is None or d == detail)]

    def presses(self) -> list[tuple[float, int]]:
        """The key presses of characters (not of Shift), with their times."""
        shift = self.keys[XK.string_to_keysym("Shift_L")]
        return [(t, d) for t, k, d, _, _ in self.events if k == X.KeyPress and d != shift]


@pytest.fixture
def fx(monkeypatch: pytest.MonkeyPatch) -> tuple[xinput.XInput, FakeX, FakeClock]:
    clock = FakeClock()
    fake = FakeX(clock)
    monkeypatch.setattr(xinput, "time", clock)
    monkeypatch.setattr(xinput.xdisplay, "Display", lambda _name: fake)
    monkeypatch.setattr(xinput.xtest, "fake_input", fake.fake_input)
    xi = xinput.XInput(":0", 1000, 800)
    fake.events.clear()
    return xi, fake, clock


def _gaps(times: list[float]) -> list[float]:
    return [b - a for a, b in itertools.pairwise(times)]


# ---------------------------------------------------------------- the wheel


def test_wheel_carries_the_remainder_per_axis(fx: tuple[xinput.XInput, FakeX, FakeClock]) -> None:
    """A slow drag's small deltas add up to notches instead of each being a whole notch (100 is one notch)."""
    xi, x, _ = fx
    for _ in range(3):
        assert xi.wheel(0.5, 0.5, 0, 30)
    assert x.times(X.ButtonPress) == [], "30 px of a drag scrolled a whole notch"
    xi.wheel(0.5, 0.5, 0, 30)  # 120 in all: one notch, 20 kept
    assert len(x.times(X.ButtonPress, 5)) == 1
    xi.wheel(0.5, 0.5, 0, 80)  # 100 with the 20 kept
    assert len(x.times(X.ButtonPress, 5)) == 2
    xi.wheel(0.5, 0.5, -250, 0)  # the other axis keeps its own: two notches left, -50 kept
    assert len(x.times(X.ButtonPress, 6)) == 2
    xi.wheel(0.5, 0.5, -50, 0)
    assert len(x.times(X.ButtonPress, 6)) == 3
    xi.wheel(0.5, 0.5, 0, -100)  # one notch up
    assert len(x.times(X.ButtonPress, 4)) == 1
    assert x.times(X.ButtonPress, 7) == []


def test_wheel_notches_come_apart_like_a_real_wheels(fx: tuple[xinput.XInput, FakeX, FakeClock]) -> None:
    """The notches of one message go 12-30 ms apart with jitter, never in a burst."""
    xi, x, _ = fx
    xi.wheel(0.5, 0.5, 0, 800)
    presses = x.times(X.ButtonPress, 5)
    assert len(presses) == 8 and len(x.times(X.ButtonRelease, 5)) == 8
    gaps = _gaps(presses)
    assert all(0.012 <= g <= 0.030 for g in gaps), gaps
    assert statistics.pstdev(gaps) > 0.001, "the notches came at a fixed interval"
    xi.wheel(0.5, 0.5, 0, 100_000)  # a fling is capped at 15 notches, its excess dropped
    assert len(x.times(X.ButtonPress, 5)) == 8 + xinput.MAX_WHEEL_CLICKS
    xi.wheel(0.5, 0.5, 0, 99)
    assert len(x.times(X.ButtonPress, 5)) == 8 + xinput.MAX_WHEEL_CLICKS


def test_wheel_moves_the_pointer_only_when_it_is_elsewhere(fx: tuple[xinput.XInput, FakeX, FakeClock]) -> None:
    xi, x, _ = fx
    xi.wheel(0.5, 0.5, 0, 100)
    xi.wheel(0.5, 0.5, 0, 100)
    assert len(x.times(X.MotionNotify)) == 1
    xi.pointer("move", 0.25, 0.25)
    xi.wheel(0.25, 0.25, 0, 100)
    assert len(x.times(X.MotionNotify)) == 2
    xi.wheel(0.75, 0.25, 0, 100)
    assert len(x.times(X.MotionNotify)) == 3 and x.at == (750, 200)


def test_wheel_with_a_modifier_down_keeps_no_remainder(
    fx: tuple[xinput.XInput, FakeX, FakeClock], monkeypatch: pytest.MonkeyPatch
) -> None:
    xi, x, _ = fx
    monkeypatch.setattr(xi, "_x_mods", lambda down=None: {"ctrl"})
    assert xi.wheel(0.5, 0.5, 0, 60) is False
    monkeypatch.setattr(xi, "_x_mods", lambda down=None: set())
    xi.wheel(0.5, 0.5, 0, 60)
    assert x.times(X.ButtonPress) == []


# ---------------------------------------------------------------- typing


def test_a_pasted_text_types_at_a_human_cadence(fx: tuple[xinput.XInput, FakeX, FakeClock]) -> None:
    """A multi-character text goes key by key 40-140 ms apart with jitter, each key held a moment."""
    xi, x, _ = fx
    xi.text("Hello, world")
    presses = x.presses()
    assert len(presses) == len("Hello, world")
    gaps = _gaps([t for t, _ in presses])
    assert all(0.040 <= g <= 0.140 for g in gaps), gaps
    assert statistics.pstdev(gaps) > 0.005, "the keys came at a fixed interval"
    releases = x.times(X.KeyRelease)
    for t, code in presses:
        up = next(r for r, k, d, _, _ in x.events if k == X.KeyRelease and d == code and r >= t)
        assert 0.010 <= up - t <= 0.080, "a key went up the moment it went down"
    assert len(releases) >= len(presses)


def test_a_long_paste_stays_within_its_budget(fx: tuple[xinput.XInput, FakeX, FakeClock]) -> None:
    """A long text types faster, so it ends before main stops waiting for it (5 s)."""
    xi, x, clock = fx
    began = clock.t
    xi.text("x" * 1000)
    assert len(x.presses()) == 1000
    assert clock.t - began <= xinput.TEXT_BUDGET_S + 0.1


def test_live_keys_keep_their_rhythm_but_never_bunch(fx: tuple[xinput.XInput, FakeX, FakeClock]) -> None:
    """A single character or key goes at once in the person's own rhythm; one right behind another (a network
    stall's bunch) waits until it is at least 25 ms after it."""
    xi, x, clock = fx
    clock.t += 5
    began = clock.t
    xi.text("a")
    ((a_at, _),) = x.presses()
    assert a_at == began, "a lone key of the person was delayed"
    xi.text("b")
    xi.key("down", "Backspace", "Backspace")
    xi.key("up", "Backspace", "Backspace")
    xi.text("c")
    times = [t for t, _ in x.presses()]
    assert len(times) == 4
    gaps = _gaps(times)
    assert all(g >= 0.025 for g in gaps), gaps
    clock.t += 1.0
    later = clock.t
    xi.text("d")
    assert x.presses()[-1][0] == later

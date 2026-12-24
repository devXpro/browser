"""XTest input into the Xvfb display, from the live viewer's normalised coordinates and DOM key names."""

from __future__ import annotations

import threading
import time
from collections.abc import Callable
from typing import Any, Final

from Xlib import XK, X
from Xlib import display as xdisplay
from Xlib.ext import xtest

from .protocol import ErrorCode, OpError

BUTTONS: Final = {"left": 1, "middle": 2, "right": 3}
MODIFIERS: Final = {"shift": "Shift_L", "ctrl": "Control_L", "alt": "Alt_L", "meta": "Super_L"}
NAMED_KEYS: Final = {
    "Enter": "Return",
    "Tab": "Tab",
    "Backspace": "BackSpace",
    "Escape": "Escape",
    "Esc": "Escape",
    "Delete": "Delete",
    "Insert": "Insert",
    "Home": "Home",
    "End": "End",
    "PageUp": "Prior",
    "PageDown": "Next",
    "ArrowLeft": "Left",
    "ArrowRight": "Right",
    "ArrowUp": "Up",
    "ArrowDown": "Down",
    "Shift": "Shift_L",
    "Control": "Control_L",
    "Alt": "Alt_L",
    "AltGraph": "ISO_Level3_Shift",
    "Meta": "Super_L",
    "OS": "Super_L",
    "CapsLock": "Caps_Lock",
    "ContextMenu": "Menu",
    "Spacebar": "space",
    **{f"F{i}": f"F{i}" for i in range(1, 25)},
}
MAX_WHEEL_CLICKS: Final = 15
REMAP_SETTLE_S: Final = 0.08
# Polish letters live on spare keycodes from the start, so ordinary typing never changes the keymap.
PREMAPPED: Final = "ąćęłńóśźżĄĆĘŁŃÓŚŹŻ€„”–—"

# The viewer's keys reach the page only, never the browser itself (its address bar, tabs, windows, menus, devtools,
# dialogs, zoom, find bar). Alt and Meta are never pressed: a character typed with them (ą on Option or AltGr, €)
# goes as that character, every other key with them is a browser shortcut. Ctrl goes only with the editing keys
# below, and no function key goes at all (F1–F24: help, address bar, caret browsing, menus, fullscreen, devtools).
HELD_MODIFIERS: Final = {"Shift": "shift", "Control": "ctrl"}
# The modifiers X may hold down, whoever pressed them.
X_MODIFIERS: Final = {
    "shift": ("Shift_L", "Shift_R"),
    "ctrl": ("Control_L", "Control_R"),
    "alt": ("Alt_L", "Alt_R", "Meta_L", "Meta_R", "ISO_Level3_Shift", "Mode_switch"),
    "meta": ("Super_L", "Super_R", "Hyper_L", "Hyper_R"),
}
NEVER_KEYS: Final = frozenset({"Alt", "AltGraph", "Meta", "OS", "Super", "Hyper", "ContextMenu"})
CTRL_KEYS: Final = frozenset(
    {"a", "c", "v", "x", "z", "Backspace", "Delete", "ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown", "Home", "End",
     "Enter"}
)  # fmt: skip
CTRL_SHIFT_KEYS: Final = frozenset({"z", "ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown", "Home", "End"})


def page_key(key: str, code: str, mods: set[str]) -> tuple[str, list[str]] | None:
    """What of a viewer's key goes to the page, (key, modifiers), or None for a key that would reach the browser
    itself. `mods` are the modifiers held, the event's own and those the viewer holds down with key events."""
    if key in NEVER_KEYS or (len(key) > 1 and key[0] == "F" and key[1:].isdigit()):
        return None
    if key in HELD_MODIFIERS or key == "CapsLock":
        return key, []
    char = len(key) == 1 and key.isprintable()
    if mods & {"alt", "meta"}:
        if char and not (key.isascii() and key.isalnum()):
            return key, []  # a composed character (ą, €, @): typed as it is
        return None
    if "ctrl" in mods:
        name = key
        if char:  # a shortcut goes by the key's place, whatever the layout writes on it
            name = code[3].lower() if code.startswith("Key") and len(code) == 4 else key.lower()
        if name not in (CTRL_SHIFT_KEYS if "shift" in mods else CTRL_KEYS):
            return None
        return name, sorted(mods)
    if key == "Escape" and "shift" in mods:
        return None  # Chrome's task manager
    return key, sorted(mods)


def char_keysym(ch: str) -> int:
    """The keysym of one character: Latin-1 keysyms equal their code points, the rest use Unicode keysyms."""
    if ch in {"\n", "\r"}:
        return int(XK.XK_Return)
    if ch == "\t":
        return int(XK.XK_Tab)
    cp = ord(ch)
    if 0x20 <= cp <= 0x7E or 0xA0 <= cp <= 0xFF:
        return cp
    return 0x01000000 | cp


def key_keysym(key: str, code: str = "") -> int:
    """The keysym of a DOM KeyboardEvent.key (or .code when key is unusable)."""
    if key in NAMED_KEYS:
        return int(XK.string_to_keysym(NAMED_KEYS[key]))
    if len(key) == 1:
        return char_keysym(key)
    if code.startswith("Key") and len(code) == 4:
        return char_keysym(code[3].lower())
    if code.startswith("Digit") and len(code) == 6:
        return char_keysym(code[5])
    raise OpError(ErrorCode.BAD_REQUEST, "unknown key")


class XInput:
    """One X connection used only for input. Methods are blocking and thread-safe; call them off the event loop
    for long texts."""

    def __init__(
        self,
        display_name: str,
        width: int,
        height: int,
        region: Callable[[], tuple[int, int, int, int]] | None = None,
        right_button: bool = True,
    ) -> None:
        self._d: Any = xdisplay.Display(display_name)
        if not self._d.has_extension("XTEST"):
            raise RuntimeError("the X server has no XTEST extension")
        # The page's area of the display (the live view's region): normalised coordinates map into it.
        self._region = region or (lambda: (0, 0, width, height))
        self._right_button = right_button
        self._lock = threading.Lock()
        self._scratch = self._free_keycodes()
        self._next_scratch = 0
        self._remapped: dict[int, int] = {}  # keysym -> scratch keycode currently holding it
        self._down: set[int] = set()  # keycodes held down by key events
        # Every keycode of a modifier, by its name: what is down of them in X is what the next key gets (SR3 L1).
        self._mod_codes: dict[str, set[int]] = {
            name: {kc for ks in syms for kc, _ in self._d.keysym_to_keycodes(XK.string_to_keysym(ks))}
            for name, syms in X_MODIFIERS.items()
        }
        self._held_names: dict[int, str] = {}  # keycode -> the modifier a key event holds down (shift, ctrl)
        self._pressed: dict[str, int] = {}  # the viewer's key (its code, else its key) -> the keycode it holds down
        with self._lock:
            self._map([char_keysym(ch) for ch in PREMAPPED][: len(self._scratch)])

    def close(self) -> None:
        with self._lock:
            self._d.close()

    def _free_keycodes(self) -> list[int]:
        lo = self._d.display.info.min_keycode
        hi = self._d.display.info.max_keycode
        mapping = self._d.get_keyboard_mapping(lo, hi - lo + 1)
        free = [lo + i for i, syms in enumerate(mapping) if not any(syms)]
        return free[-32:]

    def _xy(self, x: float, y: float) -> tuple[int, int]:
        if not (0.0 <= x <= 1.0 and 0.0 <= y <= 1.0):
            raise OpError(ErrorCode.BAD_REQUEST, "x and y must be within 0..1")
        rx, ry, rw, rh = self._region()
        return rx + min(rw - 1, int(x * rw)), ry + min(rh - 1, int(y * rh))

    def _in_keymap(self, keysym: int) -> tuple[int, bool] | None:
        if keysym in self._remapped:
            return self._remapped[keysym], False
        for keycode, index in self._d.keysym_to_keycodes(keysym):
            if index in (0, 1):
                return keycode, index == 1
        return None

    def _map(self, keysyms: list[int]) -> None:
        """Puts keysyms the keymap lacks on free keycodes, all at once, then gives the browser time to read the new
        keymap (MappingNotify) before any key comes: Chrome needs a moment, Firefox less."""
        todo = [k for k in dict.fromkeys(keysyms) if self._in_keymap(k) is None]
        if not todo:
            return
        if not self._scratch or len(todo) > len(self._scratch):
            raise OpError(ErrorCode.NOT_AVAILABLE, "too many characters outside the keyboard map at once")
        for keysym in todo:
            keycode = self._scratch[self._next_scratch % len(self._scratch)]
            self._next_scratch += 1
            for ks, kc in list(self._remapped.items()):
                if kc == keycode:
                    del self._remapped[ks]
            self._d.change_keyboard_mapping(keycode, [(keysym, keysym)])
            self._remapped[keysym] = keycode
        self._d.sync()
        self._drain()
        time.sleep(REMAP_SETTLE_S)

    def _keycode(self, keysym: int) -> tuple[int, bool]:
        """(keycode, needs shift); maps a free keycode to the keysym when the keymap lacks it."""
        found = self._in_keymap(keysym)
        if found is None:
            self._map([keysym])
            found = self._in_keymap(keysym)
            assert found is not None
        return found

    def _drain(self) -> None:
        """Reads queued events (MappingNotify after a remap) so they never pile up; keeps the keymap cache fresh."""
        while self._d.pending_events():
            evt = self._d.next_event()
            if evt.type == X.MappingNotify:
                self._d.refresh_keyboard_mapping(evt)

    def _fake(self, kind: int, detail: int = 0, x: int = 0, y: int = 0) -> None:
        if kind == X.MotionNotify:
            xtest.fake_input(self._d, kind, detail, x=x, y=y)
        else:
            xtest.fake_input(self._d, kind, detail)

    def pointer(self, phase: str, x: float, y: float, button: str = "left") -> bool:
        """Answers whether the pointer event went to the page: the right button does not where the browser's own
        menu would open."""
        if phase not in ("down", "move", "up"):
            raise OpError(ErrorCode.BAD_REQUEST, "phase must be down, move or up")
        if button not in BUTTONS:
            raise OpError(ErrorCode.BAD_REQUEST, "button must be left, middle or right")
        px, py = self._xy(x, y)
        with self._lock:
            self._fake(X.MotionNotify, x=px, y=py)
            sent = phase == "move" or button != "right" or self._right_button
            if sent and phase == "down":
                self._fake(X.ButtonPress, BUTTONS[button])
            elif sent and phase == "up":
                self._fake(X.ButtonRelease, BUTTONS[button])
            self._d.sync()
        return sent

    def _x_down(self) -> set[int]:
        """The keycodes X holds down now, whoever pressed them (XQueryKeymap)."""
        keys = self._d.query_keymap()
        return {i * 8 + b for i, byte in enumerate(keys) for b in range(8) if byte >> b & 1}

    def _x_mods(self, down: set[int] | None = None) -> set[str]:
        """The modifiers down in X: a key, the wheel and text all go with what X holds, not with what the viewer
        said (SR3 L1: a chord's Ctrl left down made the next plain key a shortcut)."""
        down = self._x_down() if down is None else down
        return {name for name, codes in self._mod_codes.items() if codes & down}

    def wheel(self, x: float, y: float, dx: float, dy: float) -> bool:
        """Answers whether the wheel went to the page: not with Ctrl, Alt or Meta down, which zoom the browser or go
        back and forth in its history."""
        px, py = self._xy(x, y)
        with self._lock:
            if self._x_mods() & {"ctrl", "alt", "meta"}:
                return False
            self._fake(X.MotionNotify, x=px, y=py)
            for delta, neg, pos in ((dy, 4, 5), (dx, 6, 7)):
                if not delta:
                    continue
                clicks = max(1, min(MAX_WHEEL_CLICKS, round(abs(delta) / 100)))
                btn = pos if delta > 0 else neg
                for _ in range(clicks):
                    self._fake(X.ButtonPress, btn)
                    self._fake(X.ButtonRelease, btn)
            self._d.sync()
        return True

    def key(self, phase: str, key: str, code: str = "", mods: list[str] | None = None) -> bool:
        """Presses or releases a key of the viewer (DOM key and code); answers whether it went to the page. A key
        for the browser itself (page_key) does not go; the release of a key that went down always does. The
        modifiers a key goes with are let go right after it: only a modifier's own key event holds one down."""
        if phase not in ("down", "up", "press"):
            raise OpError(ErrorCode.BAD_REQUEST, "phase must be down, up or press")
        mod_names = [m for m in (mods or []) if m in MODIFIERS]
        if len(mod_names) != len(mods or []):
            raise OpError(ErrorCode.BAD_REQUEST, "mods are shift, ctrl, alt and meta")
        ident = code or key
        with self._lock:
            if phase == "up":
                pressed = self._pressed.pop(ident, None)
                if pressed is not None:
                    self._release(pressed)
                    self._d.sync()
                return pressed is not None
            held = set(self._held_names.values()) | self._x_mods()
        sent = page_key(key, code, set(mod_names) | held)
        if sent is None:
            return False
        name, use_mods = sent
        keysym = key_keysym(name, code)
        with self._lock:
            keycode, shift = self._keycode(keysym)
            mod_codes = [self._d.keysym_to_keycode(XK.string_to_keysym(MODIFIERS[m])) for m in use_mods]
            if shift and "shift" not in use_mods:
                mod_codes.append(self._d.keysym_to_keycode(XK.XK_Shift_L))
            down = self._x_down()
            # A modifier X already holds (the viewer's own key event) is not pressed twice; the ones pressed for
            # this key go up right after it, so they never stay down for the next key.
            added = [mc for mc in dict.fromkeys(mod_codes) if mc not in down]
            for mc in added:
                self._fake(X.KeyPress, mc)
            self._fake(X.KeyPress, keycode)
            for mc in reversed(added):
                self._fake(X.KeyRelease, mc)
            self._down.add(keycode)
            if name in HELD_MODIFIERS:
                self._held_names[keycode] = HELD_MODIFIERS[name]
            if phase == "press":
                self._release(keycode)
            else:
                self._pressed[ident] = keycode
            self._d.sync()
        return True

    def _release(self, keycode: int) -> None:
        self._fake(X.KeyRelease, keycode)
        self._down.discard(keycode)
        self._held_names.pop(keycode, None)

    def _runs(self, text: str) -> list[str]:
        """Splits text so that each run needs at most as many extra keycodes as there are free ones."""
        runs: list[str] = []
        start = 0
        extra: set[int] = set()
        for i, ch in enumerate(text):
            ks = char_keysym(ch)
            if ks not in extra and self._in_keymap(ks) is None:
                if len(extra) >= max(1, len(self._scratch)):
                    runs.append(text[start:i])
                    start = i
                    extra = set()
                extra.add(ks)
        runs.append(text[start:])
        return [r for r in runs if r]

    def text(self, text: str, delay_s: float = 0.0, stop: threading.Event | None = None) -> None:
        with self._lock:
            # Text goes as characters only: every modifier down in X goes up first (the viewer's own Ctrl or Shift,
            # or anything else left down), or it would make shortcuts of the text.
            mods_down = set().union(*self._mod_codes.values()) & self._x_down()
            for ident, keycode in list(self._pressed.items()):
                if keycode in mods_down:
                    del self._pressed[ident]
            for keycode in mods_down:
                self._release(keycode)
            self._d.sync()
            runs = self._runs(text)
        for run in runs:
            if stop is not None and stop.is_set():
                return
            with self._lock:
                self._map([char_keysym(ch) for ch in run])
            self._type(run, delay_s, stop)

    def _type(self, text: str, delay_s: float, stop: threading.Event | None = None) -> None:
        shift_code = None
        for ch in text:
            if stop is not None and stop.is_set():
                return
            keysym = char_keysym(ch)
            with self._lock:
                keycode, shift = self._keycode(keysym)
                if shift:
                    shift_code = shift_code or self._d.keysym_to_keycode(XK.XK_Shift_L)
                    self._fake(X.KeyPress, shift_code)
                self._fake(X.KeyPress, keycode)
                self._fake(X.KeyRelease, keycode)
                if shift and shift_code:
                    self._fake(X.KeyRelease, shift_code)
                self._d.sync()
            if delay_s:
                time.sleep(delay_s)

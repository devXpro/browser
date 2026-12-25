"""The one small interface both browser engines implement. The image carries one engine; BROWSER_ENGINE names it.

Both engines are driven through the Playwright async API their package bundles (Camoufox: upstream Playwright
over Juggler; Patchright: its patched fork over CDP), so everything above this interface is engine-agnostic.
"""

from __future__ import annotations

import shutil
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any, Protocol

from ..profiles import Layout

if TYPE_CHECKING:
    from playwright.async_api import BrowserContext

    from ..config import Settings

# What the image build baked for a faster launch (scripts/bake_camoufox.py): host GPU and font caches.
BAKE_DIR = Path("/opt/worker-bake")
TIMEZONE = "Europe/Warsaw"
LOCALES = ("pl-PL", "pl", "en")
ACCEPT_LANGUAGE = "pl-PL,pl;q=0.9,en;q=0.8"


@dataclass(frozen=True, slots=True)
class LaunchSpec:
    proxy_port: int  # the navigation guard's SOCKS5 proxy on 127.0.0.1: every connection of the browser
    profile_dir: Path
    downloads_dir: Path
    home_dir: Path
    incognito: bool
    display: str
    screen: tuple[int, int]
    pacing: bool
    keep_identity: bool = False  # a restart: an incognito browser keeps the identity it had (in memory)
    # The Paseo stand-in's bench only, never the worker: record the session's traffic there, and extra Firefox prefs.
    har_path: Path | None = None
    prefs: dict[str, Any] | None = None


class Engine(Protocol):
    name: str
    layout: Layout
    # Whether the browser's own right-click menu is hidden (it holds Inspect, View Source, Save Page): without that,
    # the live view's right button never reaches the browser.
    context_menu_hidden: bool
    error_types: tuple[type[BaseException], ...]
    timeout_types: tuple[type[BaseException], ...]

    async def prepare(self) -> None:
        """Imports the engine and starts its driver; may run before the profile arrives."""

    async def launch(self, spec: LaunchSpec) -> BrowserContext:
        """Launches the browser headed on spec.display with a persistent profile and returns its context."""

    async def after_launch(self, context: BrowserContext, spec: LaunchSpec) -> None:
        """Engine-specific work once the context exists, before any page is used."""

    def version(self) -> str: ...

    def info(self) -> dict[str, Any]:
        """Engine facts added to browser.launch's answer."""

    async def stop(self) -> None: ...


def browser_env(spec: LaunchSpec, base: dict[str, str]) -> dict[str, str]:
    """The browser's environment: only what it needs, never the worker's token."""
    keep = ("PATH", "LANG", "LC_ALL", "TMPDIR", "FONTCONFIG_PATH", "FONTCONFIG_FILE", "PLAYWRIGHT_BROWSERS_PATH")
    env = {k: base[k] for k in keep if k in base}
    env.update(
        {
            "HOME": str(spec.home_dir),
            "XDG_CACHE_HOME": str(spec.home_dir / ".cache"),
            "XDG_CONFIG_HOME": str(spec.home_dir / ".config"),
            "XDG_DATA_HOME": str(spec.home_dir / ".local" / "share"),
            "XDG_RUNTIME_DIR": str(spec.home_dir / ".run"),
            "DISPLAY": spec.display,
            "TZ": TIMEZONE,
            "LANG": base.get("LANG", "pl_PL.UTF-8"),
            "LC_ALL": base.get("LC_ALL", "pl_PL.UTF-8"),
            "LANGUAGE": "pl_PL:pl",
            "DO_NOT_TRACK": "1",
            "MOZ_CRASHREPORTER_DISABLE": "1",
            "GDK_BACKEND": "x11",
            "NO_AT_BRIDGE": "1",
        }
    )
    return env


def seed_font_cache(home: Path, sources: tuple[Path, ...] = ()) -> None:
    """Copies the font caches built into the image into the browser's own cache dir (tmpfs), so a launch does not
    rescan every font: Camoufox's fontconfig reads only $XDG_CACHE_HOME/fontconfig. The caches a real Camoufox
    launch baked come first, the system's fill in."""
    dst = home / ".cache" / "fontconfig"
    if dst.exists():
        return
    dst.mkdir(parents=True)
    for src in sources or (BAKE_DIR / "home" / ".cache" / "fontconfig", Path("/var/cache/fontconfig")):
        if not src.is_dir():
            continue
        for f in src.iterdir():
            if f.is_file() and not (dst / f.name).exists():
                shutil.copy2(f, dst / f.name)


def load_engine(settings: Settings) -> Engine:
    if settings.engine == "camoufox":
        from .camoufox import CamoufoxEngine

        return CamoufoxEngine(settings)
    from .patchright import PatchrightEngine

    return PatchrightEngine(settings)

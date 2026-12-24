"""Chrome stable + Patchright, the fallback engine. On arm64 (no Google Chrome build) it runs Playwright's Chromium.

Real Chrome is its own identity: nothing is spoofed. Language comes from --lang and the profile's preferences, the
timezone from TZ, the window size from the display; no CDP emulation is used for any of them.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import logging
import os
from typing import TYPE_CHECKING, Any

from ..profiles import PENDING_CLEAR, WORKER_DIR, ChromiumLayout, Layout
from . import LaunchSpec, browser_env

if TYPE_CHECKING:
    from playwright.async_api import BrowserContext, Playwright

    from ..config import Settings

log = logging.getLogger("worker.patchright")

ACCEPT_LANGUAGES = "pl-PL,pl,en"
# Written over the profile's Preferences at every launch: no password saving, no address or card autofill, and
# HTTPS-First in its balanced mode (a warning before a public site loads over plain HTTP; private networks and
# non-unique host names load as they are). Chrome's own HTTPS upgrades try HTTPS first in any case.
PREFERENCES: dict[str, Any] = {
    "https_only_mode_enabled": False,  # the strict mode blocks every plain-HTTP site behind an interstitial
    "https_first_balanced_mode_enabled": True,
    "credentials_enable_service": False,
    "profile": {"password_manager_enabled": False, "password_manager_leak_detection": False},
    "autofill": {"profile_enabled": False, "credit_card_enabled": False},
    "intl": {"accept_languages": ACCEPT_LANGUAGES, "selected_languages": ACCEPT_LANGUAGES},
    "translate": {"enabled": False},
    "browser": {"has_seen_welcome_page": True},
}
# None of Chrome's own traffic: component updates, variations, metrics, pings, phishing models.
QUIET_FLAGS = (
    "--disable-background-networking",
    "--disable-component-update",
    "--disable-domain-reliability",
    "--disable-client-side-phishing-detection",
    "--metrics-recording-only",
    "--no-pings",
    "--disable-features=Translate,MediaRouter,DialMediaRouteProvider,OptimizationHints,"
    "AutofillServerCommunication,CertificateTransparencyComponentUpdater",
)


def _merge(dst: dict[str, Any], src: dict[str, Any]) -> None:
    for k, v in src.items():
        if isinstance(v, dict) and isinstance(dst.get(k), dict):
            _merge(dst[k], v)
        else:
            dst[k] = v


class PatchrightEngine:
    name = "patchright"
    context_menu_hidden = False  # Chrome's own menu cannot be hidden: the live view's right button stays out

    def __init__(self, settings: Settings) -> None:
        from patchright.async_api import Error, TimeoutError

        self._s = settings
        self.layout: Layout = ChromiumLayout()
        self.error_types: tuple[type[BaseException], ...] = (Error,)
        self.timeout_types: tuple[type[BaseException], ...] = (TimeoutError,)
        self._pw: Playwright | None = None
        self._version = ""
        self._prepare_lock = asyncio.Lock()

    async def prepare(self) -> None:
        async with self._prepare_lock:
            if self._pw is None:
                await self._prepare()

    async def _prepare(self) -> None:
        from patchright.async_api import async_playwright

        pw: Any = await async_playwright().start()
        self._pw = pw
        exe = pw.chromium.executable_path if not self._s.channel else "/opt/google/chrome/chrome"
        with contextlib.suppress(OSError, TimeoutError):
            proc = await asyncio.create_subprocess_exec(
                exe, "--version", stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.DEVNULL
            )
            out, _ = await asyncio.wait_for(proc.communicate(), 10)
            self._version = out.decode(errors="replace").strip()

    def version(self) -> str:
        return self._version

    def info(self) -> dict[str, Any]:
        return {}

    def _write_preferences(self, spec: LaunchSpec) -> None:
        prefs_path = spec.profile_dir / "Default" / "Preferences"
        prefs_path.parent.mkdir(parents=True, exist_ok=True)
        prefs: dict[str, Any] = {}
        with contextlib.suppress(OSError, ValueError):
            loaded = json.loads(prefs_path.read_text())
            if isinstance(loaded, dict):
                prefs = loaded
        _merge(prefs, json.loads(json.dumps(PREFERENCES)))
        _merge(prefs, {"download": {"prompt_for_download": False, "default_directory": str(spec.downloads_dir)}})
        prefs_path.write_text(json.dumps(prefs))

    async def launch(self, spec: LaunchSpec) -> BrowserContext:
        await self.prepare()
        assert self._pw is not None
        await asyncio.to_thread(self._write_preferences, spec)
        w, h = spec.screen
        args = [
            "--window-position=0,0",
            f"--window-size={w},{h}",
            # The page fills the window, with no tab strip, address bar or toolbar the live view could show or a
            # person could reach (Tab from the page's last field would land in the toolbar); a full-screen window,
            # as a person's own can be.
            "--kiosk",
            "--lang=pl-PL",
            f"--accept-lang={ACCEPT_LANGUAGES}",
            # Without a GPU, Chrome has no WebGL at all unless SwiftShader is allowed (bake-off notes).
            "--enable-unsafe-swiftshader",
            "--no-first-run",
            "--no-default-browser-check",
            "--password-store=basic",
            *QUIET_FLAGS,
        ]
        options: dict[str, Any] = {
            "headless": False,
            "no_viewport": True,
            "args": args,
            "env": browser_env(spec, dict(os.environ)),
            "accept_downloads": True,
            "downloads_path": str(spec.downloads_dir),
            # Every connection through the navigation guard, loopback included ("<-loopback>" lifts Chrome's
            # implicit bypass).
            "proxy": {"server": f"socks5://127.0.0.1:{spec.proxy_port}", "bypass": "<-loopback>"},
        }
        if self._s.channel:
            options["channel"] = self._s.channel
        context: BrowserContext = await self._pw.chromium.launch_persistent_context(str(spec.profile_dir), **options)
        return context

    async def after_launch(self, context: BrowserContext, spec: LaunchSpec) -> None:
        """Clears the origins site.clear could not edit on disk (Local Storage, service workers)."""
        path = spec.profile_dir / WORKER_DIR / PENDING_CLEAR
        try:
            origins = json.loads(path.read_text()).get("origins", [])
        except OSError, ValueError:
            return
        page = context.pages[0] if context.pages else await context.new_page()
        cdp = await context.new_cdp_session(page)
        try:
            for origin in origins:
                with contextlib.suppress(Exception):
                    await cdp.send("Storage.clearDataForOrigin", {"origin": origin, "storageTypes": "all"})
        finally:
            with contextlib.suppress(Exception):
                await cdp.detach()
        with contextlib.suppress(OSError):
            path.unlink()

    async def stop(self) -> None:
        if self._pw is not None:
            pw, self._pw = self._pw, None
            await pw.stop()

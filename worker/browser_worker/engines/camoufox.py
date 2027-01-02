"""Camoufox (Firefox-based, launched by camoucore under its camoucat/camoufox names), the primary engine.

One identity per profile: the fpgen fingerprint drawn at the profile's first launch is stored in the profile and
passed back on every later launch, so cookies never meet a different machine. Telemetry is always off.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
from pathlib import Path
from typing import TYPE_CHECKING, Any, cast

from ..profiles import WORKER_DIR, FirefoxLayout, Layout
from . import BAKE_DIR, LOCALES, TIMEZONE, LaunchSpec, browser_env, hostgpu, seed_font_cache

if TYPE_CHECKING:
    from playwright.async_api import BrowserContext, Playwright

    from ..config import Settings

log = logging.getLogger("worker.camoufox")

IDENTITY_FILE = "identity.json"
IDENTITY_MAX_BYTES = 2 * 1024 * 1024
# The top-level keys of the pinned fpgen model's fingerprints; a saved identity with any other key is drawn anew.
IDENTITY_KEYS = frozenset(
    {
        "allFonts", "audio", "baseFonts", "battery", "browser", "cast", "client", "defaultCS", "devices", "document",
        "drm", "encryptedMediaCapabilities", "gpu", "gpuInfo", "headers", "intl", "languages", "location",
        "matchMedia", "mediaDecoderSupport", "mediaDevices", "memory", "mimeTypes", "navigator", "network", "os",
        "permissions", "platformInfo", "plugins", "privacySandbox", "rtcCapabilities", "screen", "systemStyles",
        "voiceLocale", "voices", "webAssemblySimd", "webauthnCapabilities", "webgl", "webgl2", "window",
        "windowComponents", "windowFeatures",
    }
)  # fmt: skip


def valid_identity(fp: Any) -> bool:
    """A saved identity comes from the profile, which a compromised session could have written: only a fingerprint
    of the known shape is used again."""
    if not isinstance(fp, dict) or not set(fp) <= IDENTITY_KEYS or fp.get("browser") != "Firefox":
        return False
    if not all(isinstance(fp.get(k), dict) for k in ("navigator", "screen", "window")):
        return False
    ua = fp["navigator"].get("userAgent")
    return isinstance(ua, str) and "Firefox/" in ua and len(ua) < 512


def hardware_gpu(fp: dict[str, Any], identity_os: str) -> tuple[str, str] | None:
    """The (vendor, renderer) of an identity when it is a real graphics card the pinned model knows on that OS, or
    None: a software renderer (the model draws llvmpipe now and then) is what bot checks refuse, and the launcher
    raises on a GPU it has no record of (a saved identity may hold anything)."""
    from camoucat.fingerprints import is_software_renderer
    from camoucat.webgl import firefox_gpus

    gpu = fp.get("gpu")
    if not isinstance(gpu, dict):
        return None
    vendor, renderer = gpu.get("vendor"), gpu.get("renderer")
    if not isinstance(vendor, str) or not isinstance(renderer, str) or is_software_renderer(renderer):
        return None
    known = firefox_gpus({"linux": "lin", "windows": "win", "macos": "mac"}[identity_os])
    return (vendor, renderer) if (vendor, renderer) in known else None


PREFS: dict[str, Any] = {
    # A blank start, no session restore: main decides what opens.
    "browser.startup.page": 0,
    "browser.startup.homepage": "about:blank",
    "browser.sessionstore.resume_from_crash": False,
    "browser.shell.checkDefaultBrowser": False,
    "browser.aboutwelcome.enabled": False,
    # Passwords come from Vault and are never stored in the profile; no form history, no address or card autofill.
    "signon.rememberSignons": False,
    "signon.autofillForms": False,
    "signon.generation.enabled": False,
    "signon.firefoxRelay.feature": "disabled",
    "browser.formfill.enable": False,
    "extensions.formautofill.addresses.enabled": False,
    "extensions.formautofill.creditCards.enabled": False,
    # Nor the session store: no form field's content in it (the worker never hands it back anyway, profiles.py).
    "browser.sessionstore.privacy_level": 2,
    # No popups over the page in the live view.
    "browser.translations.automaticallyPopup": False,
    "browser.download.always_ask_before_handling_new_types": False,
    # HTTPS first: an http:// address is tried on HTTPS before plain HTTP (with the HSTS state kept in the profile,
    # defence in depth against a stripped first visit).
    "dom.security.https_first": True,
    # Names resolve through the system resolver, as the navigation guard's own lookups do (no DNS over HTTPS).
    "network.trr.mode": 5,
    # Loopback goes through the guard's proxy too: Firefox would otherwise connect to it directly.
    "network.proxy.allow_hijacking_localhost": True,
    "network.proxy.no_proxies_on": "",
    "network.proxy.socks_remote_dns": True,
    # The live view shows the page only: the browser's own window stays out of reach (userChrome.css below), and
    # nothing moves the page within the window (fullscreen, the menu bar on Alt, the find bar, bars above the
    # page) or opens a panel of the hidden toolbar.
    "toolkit.legacyUserProfileCustomizations.stylesheets": True,
    "full-screen-api.enabled": False,
    "ui.key.menuAccessKeyFocuses": False,
    "accessibility.typeaheadfind.manual": False,
    "accessibility.typeaheadfind": False,
    "privacy.popups.showBrowserMessage": False,
    "browser.download.alwaysOpenPanel": False,
    "devtools.policy.disabled": True,
    # A caret that does not blink: a still page is a still screen, and the live view sends no frames.
    "ui.caretBlinkTime": 0,
}

# The browser's own window, hidden: tabs, address bar, toolbar, menus, sidebars, the find bar, the bars above the
# page and the right-click menu. Hidden, not removed: the toolbar keeps its height, so the page keeps the size and
# place the identity claims (camoucat sizes the window from it), and the live view captures the page's area only.
# A hidden element takes no click and no focus, so Tab from the page's last field wraps within the page.
USER_CHROME = """\
#navigator-toolbox, #sidebar-box, #sidebar-main, #sidebar-splitter, findbar, .notificationbox-stack,
#contentAreaContextMenu, #toolbar-menubar { visibility: hidden !important; }
#contentAreaContextMenu, findbar, .notificationbox-stack { display: none !important; }
"""


def write_user_chrome(profile_dir: Path) -> None:
    """Written at every launch (the profile archive never carries it back)."""
    d = profile_dir / "chrome"
    d.mkdir(parents=True, exist_ok=True)
    (d / "userChrome.css").write_text(USER_CHROME)


class CamoufoxEngine:
    name = "camoufox"
    context_menu_hidden = True

    def __init__(self, settings: Settings) -> None:
        from playwright.async_api import Error, TimeoutError

        self._s = settings
        self.layout: Layout = FirefoxLayout()
        self._incognito_identity: dict[str, Any] | None = None
        self.error_types: tuple[type[BaseException], ...] = (Error,)
        self.timeout_types: tuple[type[BaseException], ...] = (TimeoutError,)
        self._pw: Playwright | None = None
        self._version = ""
        self._prepare_lock = asyncio.Lock()
        self.gpu_probe = hostgpu.LIVE

    async def prepare(self) -> None:
        async with self._prepare_lock:
            if self._pw is None:
                await self._prepare()

    async def _prepare(self) -> None:
        await asyncio.to_thread(self._import)
        from playwright.async_api import async_playwright

        self._pw = await async_playwright().start()

    def _import(self) -> None:
        import camoucat  # noqa: F401  (imports numpy and the fingerprint model: slow, so off the event loop)
        from camoucat_pin import __file__ as pin_init

        # Before the first launch: the host-GPU probe answers from the image instead of a second Firefox.
        self.gpu_probe = hostgpu.install(BAKE_DIR / "host-gpu.json")

        try:
            pin = json.loads((Path(pin_init).parent / "browser-pin.json").read_text())
            self._version = f"{pin.get('version', '')}-{pin.get('build', '')}"
        except OSError, ValueError:
            self._version = "unknown"

    def version(self) -> str:
        return self._version

    def info(self) -> dict[str, Any]:
        return {"gpu_probe": self.gpu_probe}

    def _identity(self, spec: LaunchSpec) -> dict[str, Any]:
        from camoucat.fingerprints import Screen, generate_fingerprint

        path = spec.profile_dir / WORKER_DIR / IDENTITY_FILE
        if spec.incognito and spec.keep_identity and self._incognito_identity is not None:
            return self._incognito_identity
        if not spec.incognito:
            try:
                if path.stat().st_size <= IDENTITY_MAX_BYTES:
                    saved = json.loads(path.read_text())
                    if valid_identity(saved) and hardware_gpu(saved, self._s.identity_os):
                        return cast(dict[str, Any], saved)
                log.warning("the saved identity is not a known fingerprint with a real GPU: a new one is drawn")
            except FileNotFoundError:
                pass
            except OSError, ValueError:
                log.warning("the saved identity does not read: a new one is drawn")
        w, h = spec.screen
        # The window fills the display; the screen is at least that big and renders at scale 1, as a 100 % desktop
        # monitor does, so the live view stays 1:1 with the page.
        fp: dict[str, Any] = {}
        for _ in range(40):
            fp = generate_fingerprint(window=(w, h), screen=Screen(min_width=w, min_height=h), os=self._s.identity_os)
            scr, win = fp.get("screen", {}), fp.get("window", {})
            if not hardware_gpu(fp, self._s.identity_os):
                continue
            if win.get("devicePixelRatio") == 1 and scr.get("width", 0) >= w and scr.get("height", 0) >= h:
                break
        # Camoufox puts the real window where the identity says; at the top left it covers the whole display.
        fp.setdefault("window", {}).update(screenX=0, screenY=0)
        if not spec.incognito:
            path.parent.mkdir(parents=True, exist_ok=True)
            tmp = path.with_suffix(".tmp")
            tmp.write_text(json.dumps(fp))
            os.replace(tmp, path)
        else:
            self._incognito_identity = fp
        return fp

    async def launch(self, spec: LaunchSpec) -> BrowserContext:
        from camoucat import AsyncNewBrowser

        await self.prepare()
        assert self._pw is not None
        await asyncio.to_thread(seed_font_cache, spec.home_dir)
        fp = await asyncio.to_thread(self._identity, spec)
        await asyncio.to_thread(write_user_chrome, spec.profile_dir)
        options: dict[str, Any] = {
            "persistent_context": True,
            "user_data_dir": str(spec.profile_dir),
            "headless": False,
            "telemetry": False,
            "fingerprint": fp,
            "i_know_what_im_doing": True,
            "locale": list(LOCALES),
            "config": {"timezone": TIMEZONE},
            "firefox_user_prefs": {**PREFS, **(spec.prefs or {})},
            "env": browser_env(spec, dict(os.environ)),
            "geoip": bool(self._s.geoip),
            "accept_downloads": True,
            "downloads_path": str(spec.downloads_dir),
            # "localhost" in the name: the launcher's own warning about a remote proxy without geoip does not apply.
            "proxy": {"server": f"socks5://localhost:{spec.proxy_port}"},
            # page.evaluate("mw:...") runs in the page's own world: the fill engine's page functions run there, as in
            # Paseo (engine_ops.py). Every other evaluation stays in the isolated world.
            "main_world_eval": True,
        }
        if gpu := hardware_gpu(fp, self._s.identity_os):
            # WebGL names the identity's own GPU. Left alone, the launcher replaces it with what this host renders
            # with, Mesa's llvmpipe in a GPU-less container, and Akamai refuses that (flypgs.com). canvas_noise stays
            # off: a canvas that reads back at random is a tell of its own.
            options.update(os=self._s.identity_os, webgl_config=gpu, canvas_noise=False)
        if not self._s.ublock:
            # The bundled uBlock Origin pushed the browser past 1.5 GB on ordinary pages (bake-off notes).
            from camoucat import DefaultAddons

            options["exclude_addons"] = [DefaultAddons.UBO]
        if spec.pacing:
            options["humanize"] = True
        if spec.har_path is not None:
            options["record_har_path"] = str(spec.har_path)
        context: BrowserContext = await AsyncNewBrowser(self._pw, **options)
        return context

    async def after_launch(self, context: BrowserContext, spec: LaunchSpec) -> None:
        return None

    async def stop(self) -> None:
        if self._pw is not None:
            pw, self._pw = self._pw, None
            await pw.stop()

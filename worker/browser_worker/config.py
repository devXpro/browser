"""Settings from the environment. The hub gives HUB_*; the image gives BROWSER_*; tests override WORKER_*."""

from __future__ import annotations

import os
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import urlsplit, urlunsplit

CHROME = "/opt/google/chrome/chrome"


class ConfigError(Exception):
    pass


@dataclass(frozen=True, slots=True)
class Settings:
    module_url: str
    worker_id: str
    token: str
    module_id: str
    worker_name: str

    engine: str
    channel: str
    identity_os: str
    geoip: bool
    ublock: bool

    work: Path
    display: str
    screen_w: int
    screen_h: int
    pacing: bool
    download_wait_s: float
    # A page cannot fill /work (shared with the profile): caps per download and per session, and room kept for
    # the profile archive. Main keeps at most 100 files of 100 MiB per session.
    download_max_bytes: int
    downloads_max: int
    downloads_total_bytes: int
    work_reserve_bytes: int
    # A live stream stops by itself when main has not kept it alive for this long (a lost live.stop).
    live_keepalive_s: float
    # The memory watchdog: past memory_restart_at of the container's limit, the browser restarts between ops (its
    # profile kept, the assistant's tabs reopened); again only once the usage fell under memory_rearm_at, and at most
    # memory_restarts times per session. A browser that crashes is relaunched at most crash_restarts times.
    memory_restart_at: float
    memory_rearm_at: float
    memory_check_s: float
    cgroup_dir: Path
    crash_restarts: int
    memory_restarts: int
    connect_timeout_s: float
    reconnect_s: float
    # Tests only: plain-http hosts the browser treats as secure contexts (local fake sites; vault's fill engine needs
    # WebCrypto, which a page has only in a secure context). Empty in the hub, which never sets WORKER_*.
    test_secure_hosts: tuple[str, ...] = ()

    @property
    def connect_url(self) -> str:
        """`{HUB_MODULE_URL}/worker/connect` as a ws:// (or wss://) URL."""
        parts = urlsplit(self.module_url)
        scheme = {"http": "ws", "https": "wss", "ws": "ws", "wss": "wss"}[parts.scheme]
        path = parts.path.rstrip("/") + "/worker/connect"
        return urlunsplit((scheme, parts.netloc, path, "", ""))

    @property
    def profile_dir(self) -> Path:
        return self.work / "profile"

    @property
    def downloads_dir(self) -> Path:
        return self.work / "downloads"

    @property
    def uploads_dir(self) -> Path:
        return self.work / "uploads"

    @property
    def tmp_dir(self) -> Path:
        return self.work / "tmp"

    @property
    def home_dir(self) -> Path:
        return self.work / "home"


def _flag(value: str | None, default: bool) -> bool:
    if value is None or value == "":
        return default
    return value.strip().lower() not in {"0", "off", "false", "no"}


def _screen(value: str) -> tuple[int, int]:
    try:
        w, h = (int(v) for v in value.lower().split("x", 1))
    except ValueError as exc:
        raise ConfigError("BROWSER_SCREEN must look like 1280x800") from exc
    if not (640 <= w <= 3840 and 480 <= h <= 2160):
        raise ConfigError("BROWSER_SCREEN is out of range")
    return w, h


def load(env: dict[str, str] | None = None) -> Settings:
    """Reads and validates the settings. Never includes the token in an error."""
    e = dict(os.environ if env is None else env)
    missing = [k for k in ("HUB_MODULE_URL", "HUB_WORKER_ID", "HUB_WORKER_TOKEN") if not e.get(k)]
    if missing:
        raise ConfigError("missing environment: " + ", ".join(missing))
    url = e["HUB_MODULE_URL"]
    if urlsplit(url).scheme not in {"http", "https", "ws", "wss"} or not urlsplit(url).netloc:
        raise ConfigError("HUB_MODULE_URL must be an http(s) or ws(s) URL")
    engine = e.get("BROWSER_ENGINE", "camoufox")
    if engine not in {"camoufox", "patchright"}:
        raise ConfigError("BROWSER_ENGINE must be camoufox or patchright")
    identity_os = e.get("BROWSER_OS", "linux")
    if identity_os not in {"linux", "windows", "macos"}:
        raise ConfigError("BROWSER_OS must be linux, windows or macos")
    w, h = _screen(e.get("BROWSER_SCREEN", "1280x800"))
    return Settings(
        module_url=url,
        worker_id=e["HUB_WORKER_ID"],
        token=e["HUB_WORKER_TOKEN"],
        module_id=e.get("HUB_MODULE_ID", ""),
        worker_name=e.get("HUB_WORKER_NAME", "browser"),
        engine=engine,
        channel=e.get("BROWSER_CHANNEL") or ("chrome" if engine == "patchright" and Path(CHROME).exists() else ""),
        identity_os=identity_os,
        geoip=_flag(e.get("BROWSER_GEOIP"), False),
        ublock=_flag(e.get("BROWSER_UBLOCK"), False),
        work=Path(e.get("WORKER_WORK_DIR", "/work")),
        display=e.get("WORKER_DISPLAY", ":99"),
        screen_w=w,
        screen_h=h,
        pacing=_flag(e.get("BROWSER_PACING"), True),
        download_wait_s=float(e.get("WORKER_DOWNLOAD_WAIT_S", "15")),
        download_max_bytes=int(e.get("WORKER_DOWNLOAD_MAX_BYTES", str(100 << 20))),
        downloads_max=int(e.get("WORKER_DOWNLOADS_MAX", "100")),
        downloads_total_bytes=int(e.get("WORKER_DOWNLOADS_TOTAL_BYTES", str(1 << 30))),
        work_reserve_bytes=int(e.get("WORKER_WORK_RESERVE_BYTES", str(512 << 20))),
        live_keepalive_s=float(e.get("WORKER_LIVE_KEEPALIVE_S", "30")),
        memory_restart_at=float(e.get("WORKER_MEMORY_RESTART_AT", "0.85")),
        memory_rearm_at=float(e.get("WORKER_MEMORY_REARM_AT", "0.75")),
        memory_check_s=float(e.get("WORKER_MEMORY_CHECK_S", "5")),
        cgroup_dir=Path(e.get("WORKER_CGROUP_DIR", "/sys/fs/cgroup")),
        crash_restarts=int(e.get("WORKER_CRASH_RESTARTS", "3")),
        memory_restarts=int(e.get("WORKER_MEMORY_RESTARTS", "3")),
        connect_timeout_s=float(e.get("WORKER_CONNECT_TIMEOUT_S", "60")),
        reconnect_s=float(e.get("WORKER_RECONNECT_S", "60")),
        test_secure_hosts=tuple(h.strip() for h in e.get("WORKER_TEST_SECURE_HOSTS", "").split(",") if h.strip()),
    )

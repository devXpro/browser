"""Image build step for the Camoufox engine: one real launch under Xvfb, as the runtime user, that leaves behind
- <out>/host-gpu.json: what camoucore's host-GPU probe read (the worker answers the probe with it at run time,
  see browser_worker/engines/hostgpu.py), with the package versions it was read with;
- <out>/home/.cache/fontconfig: Camoufox's font caches, which the worker copies into /work at start.

Usage (Dockerfile, USER 65532): python bake_camoufox.py /opt/worker-bake
"""

from __future__ import annotations

import json
import os
import platform
import shutil
import subprocess
import sys
import tempfile
import warnings
from importlib import metadata
from pathlib import Path


def start_xvfb(display: str) -> subprocess.Popen[bytes]:
    read_fd, write_fd = os.pipe()
    xvfb = subprocess.Popen(  # noqa: S603 (fixed arguments)
        ["/usr/bin/Xvfb", display, "-screen", "0", "1280x800x24", "-nolisten", "tcp", "-displayfd", str(write_fd)],
        pass_fds=(write_fd,),
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    os.close(write_fd)
    with os.fdopen(read_fd, "rb") as ready:
        if not ready.readline().strip():
            raise SystemExit("Xvfb did not start")
    return xvfb


def main(out: Path) -> None:
    warnings.filterwarnings("ignore")
    home = out / "home"
    home.mkdir(parents=True, exist_ok=True)
    os.environ.update(
        {
            "HOME": str(home),
            "XDG_CACHE_HOME": str(home / ".cache"),
            "XDG_CONFIG_HOME": str(home / ".config"),
            "DISPLAY": ":91",
            "TZ": "Europe/Warsaw",
            "DO_NOT_TRACK": "1",
            "MOZ_CRASHREPORTER_DISABLE": "1",
        }
    )
    xvfb = start_xvfb(":91")
    profile = Path(tempfile.mkdtemp(prefix="bake-profile-"))
    try:
        from camoucat import Camoufox, DefaultAddons

        cm = Camoufox(
            persistent_context=True,
            user_data_dir=str(profile),
            headless=False,
            telemetry=False,
            os=os.environ.get("BROWSER_OS", "linux"),
            locale=["pl-PL", "pl", "en"],
            config={"timezone": "Europe/Warsaw"},
            window=(1280, 800),
            exclude_addons=[DefaultAddons.UBO],
            i_know_what_im_doing=True,
        )
        ctx = cm.__enter__()
        try:
            page = ctx.pages[0] if ctx.pages else ctx.new_page()
            page.goto("about:blank")
        finally:
            cm.__exit__(None, None, None)
        record: dict[str, object] = {
            "probed": False,
            "versions": {d: metadata.version(d) for d in ("camoucore", "camoucat")},
            "machine": platform.machine(),
        }
        try:
            import camoucore.camoucat.host_rendering as hr

            probed = list(hr._PROBED.values())
        except ImportError, AttributeError:
            probed = []
        if len(probed) == 1:
            gpu = probed[0]
            record.update(probed=True, gpu=list(gpu) if gpu else None)
        (out / "host-gpu.json").write_text(json.dumps(record))
        print("baked host GPU:", record.get("gpu", "not probed"), flush=True)
    finally:
        xvfb.terminate()
        xvfb.wait()
        shutil.rmtree(profile, ignore_errors=True)
    # Keep only the font caches; the rest of the launch's home is regenerated at run time.
    for entry in (home / ".cache").iterdir():
        if entry.name != "fontconfig":
            shutil.rmtree(entry, ignore_errors=True) if entry.is_dir() else entry.unlink()
    for entry in home.iterdir():
        if entry.name != ".cache":
            shutil.rmtree(entry, ignore_errors=True) if entry.is_dir() else entry.unlink()
    fonts = home / ".cache" / "fontconfig"
    count = len(list(fonts.glob("*"))) if fonts.is_dir() else 0
    print(f"baked font caches: {count} files", flush=True)


if __name__ == "__main__":
    main(Path(sys.argv[1]))

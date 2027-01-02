"""The baked host-GPU probe of the Camoufox image (scripts/bake_camoufox.py, engines/hostgpu.py)."""

from __future__ import annotations

import json
import logging
import os
import subprocess
import tempfile
from pathlib import Path
from typing import Any

import pytest

BAKED = Path("/opt/worker-bake/host-gpu.json")

pytestmark = pytest.mark.skipif(
    os.environ.get("BROWSER_ENGINE") != "camoufox" or not BAKED.is_file(), reason="the Camoufox image only"
)


@pytest.fixture(scope="module", autouse=True)
def _own_home() -> None:
    # camoucore picks its cache dir when it is imported: give it a writable one first (the root is read-only).
    home = Path(tempfile.mkdtemp(prefix="bake-test-"))
    os.environ["HOME"] = str(home)
    os.environ["XDG_CACHE_HOME"] = str(home / ".cache")


def test_baked_value_matches_the_pinned_packages() -> None:
    from importlib import metadata

    data = json.loads(BAKED.read_text())
    assert data["probed"] is True
    assert data["versions"] == {"camoucore": metadata.version("camoucore"), "camoucat": metadata.version("camoucat")}
    assert data["gpu"] is None or (len(data["gpu"]) == 2 and "llvmpipe" in data["gpu"][1])
    fonts = Path("/opt/worker-bake/home/.cache/fontconfig")
    assert fonts.is_dir() and any(fonts.glob("*.cache-*"))


def test_launch_path_no_longer_starts_the_probe_firefox(monkeypatch: pytest.MonkeyPatch) -> None:
    from browser_worker.engines import hostgpu

    assert hostgpu.install(BAKED) == hostgpu.BAKED
    import camoucore.camoucat.host_rendering as hr
    from camoucat import launch_options

    spawned: list[Any] = []
    real_popen = subprocess.Popen

    def guarded(args: Any, *a: Any, **k: Any) -> Any:
        if "host_rendering" in " ".join(map(str, args if isinstance(args, list | tuple) else [args])):
            spawned.append(args)
            raise AssertionError("the host-GPU probe started a browser")
        return real_popen(args, *a, **k)

    monkeypatch.setattr(subprocess, "Popen", guarded)
    hr._PROBED.clear()
    options = launch_options(
        os="linux",
        headless=False,
        locale=["pl-PL", "pl", "en"],
        config={"timezone": "Europe/Warsaw"},
        window=(1280, 800),
        i_know_what_im_doing=True,
        env={"HOME": os.environ["HOME"]},
    )
    assert not spawned and options["executable_path"]
    baked = json.loads(BAKED.read_text())["gpu"]
    assert [list(v) if v else None for v in hr._PROBED.values()] == [baked]


def test_fail_safe_when_an_upgrade_drops_the_private_probe(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    import camoucore.camoucat.host_rendering as hr

    from browser_worker.engines import hostgpu

    monkeypatch.delattr(hr, "_probe_host_gpu")
    with caplog.at_level(logging.WARNING, logger="worker.camoufox"):
        assert hostgpu.install(BAKED) == hostgpu.LIVE
    assert "no _probe_host_gpu" in caplog.text
    other = Path(tempfile.mkdtemp()) / "host-gpu.json"
    other.write_text(json.dumps({**json.loads(BAKED.read_text()), "versions": {"camoucore": "0.0.1"}}))
    assert hostgpu.install(other) == hostgpu.LIVE
    assert hostgpu.install(Path("/nonexistent/host-gpu.json")) == hostgpu.LIVE


def test_fresh_identities_pass_the_saved_identity_check() -> None:
    """SR2 round 2 N-I4: what the pinned generator draws passes the check a saved identity must pass, so a profile
    keeps its device. A generator with a new key fails here instead of redrawing the identity at every launch."""
    from camoucat.fingerprints import Screen, generate_fingerprint

    from browser_worker.engines.camoufox import IDENTITY_KEYS, valid_identity

    for _ in range(20):
        fp = generate_fingerprint(window=(1280, 800), screen=Screen(min_width=1280, min_height=800), os="linux")
        assert valid_identity(fp), sorted(set(fp) - IDENTITY_KEYS)


def test_an_incognito_restart_keeps_its_identity(tmp_path: Path) -> None:
    """R3-I6: a crash or memory restart of an incognito browser keeps the identity it had (it is never saved to
    disk); a new incognito browser draws a new one."""
    from browser_worker.config import load
    from browser_worker.engines import LaunchSpec
    from browser_worker.engines.camoufox import CamoufoxEngine

    env = {"HUB_MODULE_URL": "http://main.test:8080", "HUB_WORKER_ID": "w", "HUB_WORKER_TOKEN": "t"}
    engine = CamoufoxEngine(load({**env, "WORKER_WORK_DIR": str(tmp_path)}))

    def spec(keep: bool) -> LaunchSpec:
        return LaunchSpec(
            proxy_port=1,
            profile_dir=tmp_path / "incognito",
            downloads_dir=tmp_path / "dl",
            home_dir=tmp_path / "home",
            incognito=True,
            display=":99",
            screen=(1280, 800),
            pacing=False,
            keep_identity=keep,
        )

    first = engine._identity(spec(False))
    assert engine._identity(spec(True)) is first
    assert engine._identity(spec(False)) is not first
    assert not (tmp_path / "incognito" / ".browser-worker" / "identity.json").exists()


def test_an_identity_never_names_a_software_gpu(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """Bot checks (Akamai) refuse a WebGL renderer of llvmpipe: a drawn one is drawn again, and so is a saved one or
    one the launcher would raise on; a saved identity with a real GPU stays."""
    import camoucat.fingerprints as cf

    from browser_worker.config import load
    from browser_worker.engines import LaunchSpec
    from browser_worker.engines.camoufox import IDENTITY_FILE, WORKER_DIR, CamoufoxEngine, hardware_gpu

    env = {"HUB_MODULE_URL": "http://main.test:8080", "HUB_WORKER_ID": "w", "HUB_WORKER_TOKEN": "t"}
    engine = CamoufoxEngine(load({**env, "WORKER_WORK_DIR": str(tmp_path)}))
    spec = LaunchSpec(
        proxy_port=1,
        profile_dir=tmp_path / "profile",
        downloads_dir=tmp_path / "dl",
        home_dir=tmp_path / "home",
        incognito=False,
        display=":99",
        screen=(1280, 800),
        pacing=False,
    )
    software = {"vendor": "Mesa", "renderer": "llvmpipe, or similar"}
    real_draw, draws = cf.generate_fingerprint, 0

    def draw(*args: Any, **kwargs: Any) -> Any:
        nonlocal draws
        draws += 1
        fp = real_draw(*args, **kwargs)
        return {**fp, "gpu": software} if draws == 1 else fp

    monkeypatch.setattr(cf, "generate_fingerprint", draw)
    first = engine._identity(spec)
    assert draws > 1 and hardware_gpu(first, "linux")
    assert engine._identity(spec) == first

    path = spec.profile_dir / WORKER_DIR / IDENTITY_FILE
    for bad in (software, {"vendor": "Evil", "renderer": "Evil"}, "llvmpipe", None):
        path.write_text(json.dumps({**first, "gpu": bad}))
        again = engine._identity(spec)
        assert hardware_gpu(again, "linux"), bad
        assert json.loads(path.read_text()) == again

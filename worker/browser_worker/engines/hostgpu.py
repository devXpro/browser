"""Camoufox's host-GPU probe, answered from a value baked into the image.

With the host's own OS as the identity, camoucore starts a second, complete Firefox on every launch only to read the
WebGL renderer the host draws with (`camoucore.camoucat.host_rendering._probe_host_gpu`), and caches the answer per
process only. In a GPU-less container the answer never changes (Mesa's llvmpipe), so the image build reads it once
(`worker/scripts/bake_camoufox.py`) and the worker hands that value back instead: about 5.5 s less per launch on the
server. It patches a private function of the pinned camoucat/camoucore: when an upgrade lacks it, or the bake was made
by other versions, the worker logs once and the normal probe runs. Re-bake if the worker ever runs on a real GPU.
"""

from __future__ import annotations

import json
import logging
import os
from importlib import metadata
from pathlib import Path
from typing import Any

log = logging.getLogger("worker.camoufox")

BAKED = "baked"
LIVE = "live"


def _versions() -> dict[str, str]:
    out = {}
    for dist in ("camoucore", "camoucat"):
        try:
            out[dist] = metadata.version(dist)
        except metadata.PackageNotFoundError:
            out[dist] = ""
    return out


def install(path: Path) -> str:
    """Replaces the probe with the baked value. Returns "baked", or "live" when the normal probe stays
    (WORKER_BAKED_GPU=off keeps it on purpose, for comparisons)."""
    if os.environ.get("WORKER_BAKED_GPU", "").strip().lower() in {"0", "off", "false", "no"}:
        return LIVE
    try:
        data: Any = json.loads(path.read_text())
    except OSError, ValueError:
        log.warning("no baked host GPU at %s: every launch probes it", path)
        return LIVE
    gpu_raw = data.get("gpu") if isinstance(data, dict) else None
    ok_shape = isinstance(data, dict) and data.get("probed") is True
    ok_shape = ok_shape and (
        gpu_raw is None
        or (isinstance(gpu_raw, list) and len(gpu_raw) == 2 and all(isinstance(x, str) for x in gpu_raw))
    )
    if not ok_shape:
        log.warning("the baked host GPU at %s is unusable: every launch probes it", path)
        return LIVE
    if data.get("versions") != _versions():
        log.warning("the host GPU was baked with other camoucat/camoucore versions: every launch probes it")
        return LIVE
    try:
        import camoucore.camoucat.host_rendering as hr
    except ImportError:
        log.warning("camoucore has no camoucat.host_rendering: every launch probes the host GPU")
        return LIVE
    if not callable(getattr(hr, "_probe_host_gpu", None)):
        log.warning("camoucore has no _probe_host_gpu: every launch probes the host GPU")
        return LIVE
    gpu = (gpu_raw[0], gpu_raw[1]) if gpu_raw else None

    def baked(*_args: Any, **_kwargs: Any) -> tuple[str, str] | None:
        return gpu

    hr._probe_host_gpu = baked
    return BAKED

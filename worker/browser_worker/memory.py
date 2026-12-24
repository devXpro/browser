"""The container's memory, as its cgroup counts it: what the browser may still use before the kernel kills it.

The usage is memory.current less the inactive file cache (which the kernel drops before it kills anything), the
working set an OOM kill is decided on. /work, /tmp and /dev/shm are tmpfs: what is stored there counts too.
"""

from __future__ import annotations

import contextlib
from pathlib import Path

NO_LIMIT = 1 << 60  # cgroup v1 writes a huge number for "no limit"


def _stat(path: Path, key: str) -> int:
    with contextlib.suppress(OSError, ValueError):
        for line in path.read_text().splitlines():
            name, _, value = line.partition(" ")
            if name == key:
                return int(value)
    return 0


def usage(root: Path = Path("/sys/fs/cgroup")) -> tuple[int, int] | None:
    """(bytes in use, the limit), or None when the container has no limit or no cgroup to read."""
    try:  # cgroup v2
        limit_text = (root / "memory.max").read_text().strip()
        current = int((root / "memory.current").read_text())
        if limit_text == "max":
            return None
        limit = int(limit_text)
        inactive = _stat(root / "memory.stat", "inactive_file")
    except OSError, ValueError:
        try:  # cgroup v1
            v1 = root / "memory"
            limit = int((v1 / "memory.limit_in_bytes").read_text())
            current = int((v1 / "memory.usage_in_bytes").read_text())
            inactive = _stat(v1 / "memory.stat", "total_inactive_file")
        except OSError, ValueError:
            return None
    if limit <= 0 or limit >= NO_LIMIT:
        return None
    return max(0, current - inactive), limit

"""The browser profile on disk: what is kept between sessions, unpacking it safely, and per-site clearing.

What leaves the worker is a whitelist: cookies, the sites' own storage (localStorage, IndexedDB, Cache API, service
workers) and site permissions, plus the worker's own identity file. Never the browser's configuration (prefs, user.js,
Preferences, Secure Preferences, Local State), extensions, certificate overrides, form history, autofill or login
databases, history or caches: a session that went wrong cannot plant anything in the next one. Unpacking applies the
same whitelist (to archives saved before it too) and caps entries and bytes.

Pack keeps to the limits unpack enforces, so a saved profile always comes back: a profile over them is trimmed,
the largest stores of single sites (or a store shared by all of them) first, never the cookies, and the answer
names what was left out.
"""

from __future__ import annotations

import contextlib
import hashlib
import json
import os
import shutil
import sqlite3
import stat
import tarfile
from collections.abc import Callable, Iterator
from compression import zstd
from dataclasses import dataclass, field
from pathlib import Path, PurePosixPath
from typing import Any, BinaryIO, Protocol, cast
from urllib.parse import unquote, urlsplit

from .sites import host_in_site, origin_of, registrable_domain

WORKER_DIR = ".browser-worker"  # the worker's own files inside the profile; they travel with it
ZSTD_LEVEL = 3


class Layout(Protocol):
    name: str

    def allowed(self, rel: PurePosixPath, is_dir: bool) -> bool:
        """Whether a file is kept, or a directory may hold kept files."""

    def before_pack(self, root: Path) -> None:
        """Writes the worker's own files the next session needs from what is not kept."""

    def unit_of(self, rel: PurePosixPath) -> str | None:
        """The store a kept path belongs to, which a save over the limits may leave out whole; None: always kept."""

    def label(self, unit: str) -> str:
        """The store's name for the person: an origin where the path tells it."""

    def group_of(self, unit: str) -> tuple[str, bool]:
        """(the site the store's data belongs to: the top-level site it was stored under, else its own; whether it
        is a third-party store). A store the path names no site for is a group of its own, named by label()."""

    def clear_site(self, root: Path, site: str) -> dict[str, int]: ...

    def sites(self, root: Path) -> list[str]: ...


# ---------------------------------------------------------------- packing


class _HashingWriter:
    def __init__(self, fh: BinaryIO) -> None:
        self._fh = fh
        self.sha = hashlib.sha256()
        self.size = 0

    def write(self, data: bytes | bytearray | memoryview) -> int:
        self.sha.update(data)
        self.size += len(data)
        return self._fh.write(data)

    def flush(self) -> None:
        self._fh.flush()


def _walk(root: Path, layout: Layout) -> Iterator[tuple[Path, PurePosixPath, bool, int]]:
    for dirpath, dirnames, filenames in os.walk(root, topdown=True, followlinks=False):
        base = Path(dirpath)
        rel_base = PurePosixPath(base.relative_to(root).as_posix()) if base != root else PurePosixPath()
        keep = []
        for d in sorted(dirnames):
            rel = rel_base / d
            full = base / d
            if full.is_symlink() or not layout.allowed(rel, True):
                continue
            keep.append(d)
            yield full, rel, True, 0
        dirnames[:] = keep
        for f in sorted(filenames):
            rel = rel_base / f
            full = base / f
            try:
                st = full.lstat()
            except OSError:
                continue
            if not stat.S_ISREG(st.st_mode) or not layout.allowed(rel, False):
                continue
            yield full, rel, False, st.st_size


# ---------------------------------------------------------------- limits

MAX_ENTRIES = 50_000
MAX_PROFILE_BYTES = 1 << 30  # no profile unpacks bigger, whatever the box
MAX_ARCHIVE_BYTES = 512 << 20  # main's cap on one stored profile archive (its store.DefaultProfileMax)
_ARCHIVE_MARGIN = 1 << 20  # the archive's end blocks and zstd's own framing, with room to spare
_PACK_ROUNDS = 6


def byte_cap(work: Path) -> int:
    """What a saved profile may hold unpacked: a quarter of /work (the box's tmpfs, which the profile shares with
    downloads and with its own archive), at most MAX_PROFILE_BYTES. Unpacking allows twice that, so a profile saved
    in a box of the same size always comes back."""
    try:
        total = shutil.disk_usage(work).total
    except OSError:
        return MAX_PROFILE_BYTES
    return max(1 << 20, min(MAX_PROFILE_BYTES, total // 4))


def _ceil512(n: int) -> int:
    return (n + 511) // 512 * 512


def _archived(rel: PurePosixPath, size: int) -> int:
    """The most a member may take in the archive before compression: its header, a PAX header, its padded data."""
    return 1024 + _ceil512(len(rel.as_posix().encode()) + 64) + _ceil512(size)


SMALL_STORE_BYTES = 1 << 20  # a group of stores this small (and with fewer files), that the profile brought in, is
SMALL_STORE_FILES = 200  # left out only when nothing else is left to leave out
MAX_TRIMMED_NAMES = 50


@dataclass
class _Totals:
    entries: int = 0
    files: int = 0
    bytes: int = 0
    archived: int = 0

    def add(self, rel: PurePosixPath, size: int, is_dir: bool) -> None:
        self.entries += 1
        self.files += 0 if is_dir else 1
        self.bytes += size
        self.archived += _archived(rel, size)

    def merge(self, other: _Totals) -> None:
        self.entries += other.entries
        self.files += other.files
        self.bytes += other.bytes
        self.archived += other.archived

    def take(self, other: _Totals) -> None:
        self.entries -= other.entries
        self.files -= other.files
        self.bytes -= other.bytes
        self.archived -= other.archived


@dataclass(eq=False)
class _Group:
    """The stores of one site: a third-party group holds what other origins stored under that top-level site (their
    partition key), so the shards a page spreads over many origins weigh as one."""

    name: str
    third_party: bool
    units: list[str] = field(default_factory=list)
    totals: _Totals = field(default_factory=_Totals)
    grew: bool = False
    grown_files: int = 0  # how much it grew this session (all of it, for a store the profile did not bring in)
    grown_bytes: int = 0

    @property
    def small(self) -> bool:
        return self.totals.bytes < SMALL_STORE_BYTES and self.totals.files < SMALL_STORE_FILES


def _drop_order(groups: list[_Group], by_files: bool) -> list[_Group]:
    """The order a save leaves groups out in. First every group that grew this session, the largest growth first
    (third-party groups first at equal growth): what a page added goes before anything the profile brought in. Then
    the big groups the profile brought in, third-party ones first, the heaviest first; its small ones only last,
    before a save would be refused. `by_files`: the limit the save is over counts entries, else bytes."""

    def growth(g: _Group) -> int:
        return g.grown_files if by_files else g.grown_bytes

    def weight(g: _Group) -> int:
        return g.totals.entries if by_files else g.totals.archived

    grown = sorted((g for g in groups if g.grew), key=lambda g: (-growth(g), not g.third_party))
    old = [g for g in groups if not g.grew]
    old_big = sorted((g for g in old if not g.small), key=lambda g: (not g.third_party, -weight(g)))
    old_small = sorted((g for g in old if g.small), key=lambda g: (not g.third_party, -weight(g)))
    return grown + old_big + old_small


def measure(root: Path, layout: Layout) -> dict[str, tuple[int, int]]:
    """Each store's (bytes, files), taken when a profile comes in: a save then knows which stores grew since."""
    out: dict[str, tuple[int, int]] = {}
    for _, rel, is_dir, size in _walk(root, layout):
        unit = layout.unit_of(rel)
        if unit is not None and not is_dir:
            b, f = out.get(unit, (0, 0))
            out[unit] = (b + size, f + 1)
    return out


Member = tuple[Path, PurePosixPath, bool, int]


def _write(kept: list[Member], out: Path) -> tuple[int, str, int]:
    files = 0
    with out.open("wb") as raw:
        hw = _HashingWriter(raw)
        with (
            zstd.ZstdFile(cast(BinaryIO, hw), mode="w", level=ZSTD_LEVEL) as zf,
            tarfile.open(fileobj=zf, mode="w|", format=tarfile.PAX_FORMAT) as tar,
        ):
            for full, rel, is_dir, size in kept:
                info = tar.gettarinfo(str(full), arcname=rel.as_posix())
                info.uid = info.gid = 0
                info.uname = info.gname = ""
                if is_dir:
                    tar.addfile(info)
                    continue
                try:
                    with full.open("rb") as fh:
                        info.size = os.fstat(fh.fileno()).st_size
                        if info.size > size:
                            continue  # grew since it was counted: left out rather than over the limits
                        tar.addfile(info, fh)
                except OSError, tarfile.TarError:
                    continue  # a file that vanished or changed size mid-read is left out
                files += 1
        hw.flush()
    return hw.size, hw.sha.hexdigest(), files


def pack(
    root: Path,
    out: Path,
    layout: Layout,
    work: Path,
    max_bytes: int = MAX_ARCHIVE_BYTES,
    baseline: dict[str, tuple[int, int]] | None = None,
) -> tuple[int, str, int, list[str]]:
    """Writes root as tar.zst to out, within the limits unpack enforces and with the archive at most max_bytes (main's
    cap for the person). A profile over them is trimmed by whole groups of stores, in _drop_order; the files that are
    always kept (cookies, permissions, the worker's own) never go. `baseline` (measure() of the profile that came in;
    None: it came in empty) tells which stores grew this session and by how much. Returns (archive size, archive
    SHA-256, number of files, the sites whose stores were left out). Raises ProfileTooLarge when what may not be left
    out does not fit."""
    layout.before_pack(root)
    members = list(_walk(root, layout))
    total = _Totals()
    units: dict[str, _Totals] = {}
    for _, rel, is_dir, size in members:
        total.add(rel, size, is_dir)
        unit = layout.unit_of(rel)
        if unit is not None:
            units.setdefault(unit, _Totals()).add(rel, size, is_dir)
    by_name: dict[tuple[bool, str], _Group] = {}
    for unit, t in units.items():
        name, third_party = layout.group_of(unit)
        group = by_name.setdefault((third_party, name), _Group(name, third_party))
        group.units.append(unit)
        group.totals.merge(t)
        before = (0, 0) if baseline is None else baseline.get(unit, (0, 0))
        if t.bytes > before[0] or t.files > before[1]:
            group.grew = True
            group.grown_bytes += max(0, t.bytes - before[0])
            group.grown_files += max(0, t.files - before[1])
    groups = list(by_name.values())
    gone: list[_Group] = []

    def drop(order: list[_Group], fits: Callable[[], bool]) -> None:
        for group in order:
            if fits():
                return
            if group not in gone:
                gone.append(group)
                total.take(group.totals)

    cap = byte_cap(work)
    # The limits unpack enforces, counted exactly: the entries first, then the unpacked bytes.
    drop(_drop_order(groups, by_files=True), lambda: total.entries <= MAX_ENTRIES)
    drop(_drop_order(groups, by_files=False), lambda: total.bytes <= cap)
    if total.entries > MAX_ENTRIES or total.bytes > cap:
        raise ProfileTooLarge("what the profile may not leave out is over the limits")
    # The archive's size, measured. Over the cap, groups go (in the same order) until what they took before
    # compression covers the excess (as if they did not compress: no more is left out than that), and the archive is
    # packed again; after a few rounds, until the whole archive would fit uncompressed.
    limit = max(0, min(MAX_ARCHIVE_BYTES, max_bytes))
    bound = limit - _ARCHIVE_MARGIN
    for attempt in range(_PACK_ROUNDS + 1):
        left_out = {u for g in gone for u in g.units}
        kept = [m for m in members if layout.unit_of(m[1]) not in left_out]
        size, digest, files = _write(kept, out)
        if size <= limit:
            return size, digest, files, sorted({g.name for g in gone})[:MAX_TRIMMED_NAMES]
        order = _drop_order(groups, by_files=False)
        if attempt == _PACK_ROUNDS - 1:
            drop(order, lambda: total.archived <= bound)
            continue
        excess, freed = size - limit, 0
        for group in order:
            if freed >= excess:
                break
            if group not in gone:
                gone.append(group)
                total.take(group.totals)
                freed += group.totals.archived
        if not freed:
            break
    raise ProfileTooLarge("the profile does not fit the archive's cap")


def unpack_cap(work: Path) -> int:
    return min(MAX_PROFILE_BYTES, 2 * byte_cap(work))


class ProfileError(Exception):
    """An archive that is refused: not a tar.zst, or an entry outside the profile."""


class ProfileTooLarge(ProfileError):
    """An archive over a limit: too many entries, too many bytes unpacked."""


def unpack(archive: Path, root: Path, layout: Layout, work: Path) -> int:
    """Replaces root with the archive's whitelisted contents. Links, devices, absolute paths and `..` are refused or
    skipped; entries and bytes are capped (unpack_cap). On any failure root is left empty."""
    if root.exists():
        shutil.rmtree(root)
    root.mkdir(parents=True)
    limit = unpack_cap(work)
    files = entries = total = 0
    try:
        with tarfile.open(str(archive), mode="r|zst") as tar:
            for member in tar:
                entries += 1
                if entries > MAX_ENTRIES:
                    raise ProfileTooLarge("too many entries")
                if not (member.isfile() or member.isdir()):
                    continue  # links and devices never come back
                rel = PurePosixPath(member.name)
                if rel.is_absolute() or ".." in rel.parts:
                    raise ProfileError("an entry outside the profile")
                total += member.size  # skipped entries count too: reading through them costs as much
                if total > limit:
                    raise ProfileTooLarge("the profile unpacks too big")
                if not layout.allowed(rel, member.isdir()):
                    continue
                tar.extract(member, root, filter="data")
                if member.isfile():
                    files += 1
    except (ProfileError, tarfile.TarError, zstd.ZstdError, OSError) as exc:
        shutil.rmtree(root, ignore_errors=True)
        root.mkdir(parents=True, exist_ok=True)
        if isinstance(exc, (tarfile.TarError, zstd.ZstdError)):
            raise ProfileError("not a profile archive") from exc
        raise
    return files


# ---------------------------------------------------------------- shared helpers


def _sqlite_delete(db: Path, table: str, key: str, match: Any) -> int:
    """Deletes the rows of `table` whose `key` column satisfies match(value). Returns the number deleted."""
    if not db.is_file():
        return 0
    con = sqlite3.connect(str(db))
    try:
        try:
            rows = con.execute(f'SELECT rowid, "{key}" FROM "{table}"').fetchall()  # noqa: S608 (fixed names)
        except sqlite3.DatabaseError:
            return 0
        ids = [(rid,) for rid, value in rows if isinstance(value, str) and match(value)]
        if ids:
            con.executemany(f'DELETE FROM "{table}" WHERE rowid = ?', ids)  # noqa: S608
            con.commit()
        return len(ids)
    finally:
        con.close()


def _sqlite_values(db: Path, table: str, key: str) -> list[str]:
    if not db.is_file():
        return []
    try:
        con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
    except sqlite3.DatabaseError:
        return []
    try:
        return [v for (v,) in con.execute(f'SELECT DISTINCT "{key}" FROM "{table}"') if isinstance(v, str)]  # noqa: S608
    except sqlite3.DatabaseError:
        return []
    finally:
        con.close()


def _rmtree(path: Path) -> None:
    if path.is_dir() and not path.is_symlink():
        shutil.rmtree(path, ignore_errors=True)
    else:
        with contextlib.suppress(OSError):
            path.unlink()


def _sorted_sites(hosts: list[str]) -> list[str]:
    out = {registrable_domain(h.lstrip(".")) for h in hosts if h and h.strip(".")}
    return sorted(s for s in out if s)


# ---------------------------------------------------------------- Firefox


_FF_FILES = frozenset(
    {
        "cookies.sqlite",
        "cookies.sqlite-wal",
        "permissions.sqlite",
        "permissions.sqlite-wal",
        "webappsstore.sqlite",
        "webappsstore.sqlite-wal",
        "storage.sqlite",
        "storage/ls-archive.sqlite",
        "SiteSecurityServiceState.bin",  # HSTS: a site seen on HTTPS stays HTTPS-only
        f"{WORKER_DIR}/identity.json",
    }
)
_FF_DIRS = ("storage/default", "storage/permanent", "storage/temporary")


def _within(path: str, dirs: tuple[str, ...]) -> bool:
    return any(path == d or path.startswith(d + "/") for d in dirs)


def _ancestor_of(path: str, targets: tuple[str, ...] | frozenset[str]) -> bool:
    return any(t.startswith(path + "/") for t in targets)


def _ff_origin_dir_sites(name: str) -> tuple[str | None, str | None]:
    """'https+++www.example.com+8443^partitionKey=%28https%2Cother.org%29' -> ('www.example.com', 'other.org')."""
    base, _, attrs = name.partition("^")
    if "+++" not in base:
        return None, None
    scheme, _, rest = base.partition("+++")
    host = None
    if scheme in {"http", "https"} and rest and not rest.startswith("["):
        host = rest.split("+", 1)[0]
    partition = None
    for attr in attrs.split("&"):
        k, _, v = attr.partition("=")
        if k == "partitionKey":
            parts = unquote(v).strip("()").split(",")
            if len(parts) >= 2:
                partition = parts[1]
        elif k == "firstPartyDomain" and v:
            partition = unquote(v)
    return host, partition


def _ff_origin(name: str) -> str:
    """'https+++www.example.com+8443^partitionKey=…' -> 'https://www.example.com:8443'."""
    scheme, sep, rest = name.partition("^")[0].partition("+++")
    if not sep or not rest:
        return name[:200]
    host, port = rest, ""
    if rest.startswith("[") and "]" in rest:
        end = rest.index("]")
        host, tail = rest[: end + 1].replace("+", ":"), rest[end + 1 :]
        port = tail[1:] if tail.startswith("+") else ""
    elif "+" in rest:
        host, _, port = rest.rpartition("+")
    return (f"{scheme}://{host}:{port}" if port.isdigit() else f"{scheme}://{host}")[:200]


class FirefoxLayout:
    name = "firefox"

    def before_pack(self, root: Path) -> None:
        pass  # Firefox names its storage directories by origin

    def unit_of(self, rel: PurePosixPath) -> str | None:
        parts = rel.parts
        if len(parts) >= 3 and "/".join(parts[:2]) in _FF_DIRS:
            return "/".join(parts[:3])  # one origin's storage: localStorage, IndexedDB, Cache API, OPFS
        return None

    def label(self, unit: str) -> str:
        return _ff_origin(unit.rsplit("/", 1)[-1])

    def group_of(self, unit: str) -> tuple[str, bool]:
        host, partition = _ff_origin_dir_sites(unit.rsplit("/", 1)[-1])
        if partition:
            return registrable_domain(partition) or partition, True
        if host:
            return registrable_domain(host) or host, False
        return self.label(unit), False

    def allowed(self, rel: PurePosixPath, is_dir: bool) -> bool:
        p = rel.as_posix()
        if any(part.startswith("moz-extension+++") for part in rel.parts) or p.startswith("storage/permanent/chrome"):
            return False  # extensions' own storage and the browser's internal storage
        if is_dir:
            return _within(p, _FF_DIRS) or _ancestor_of(p, _FF_DIRS) or _ancestor_of(p, _FF_FILES)
        if p.endswith(("-shm", ".tmp")):
            return False
        return p in _FF_FILES or _within(p, _FF_DIRS)

    def clear_site(self, root: Path, site: str) -> dict[str, int]:
        cookies = _sqlite_delete(root / "cookies.sqlite", "moz_cookies", "host", lambda h: host_in_site(h, site))
        storage = 0
        for bucket in ("default", "permanent", "temporary"):
            base = root / "storage" / bucket
            if not base.is_dir():
                continue
            for entry in base.iterdir():
                host, partition = _ff_origin_dir_sites(entry.name)
                if (host and host_in_site(host, site)) or (partition and host_in_site(partition, site)):
                    _rmtree(entry)
                    storage += 1

        def legacy(key: str) -> bool:
            host = key.split(":", 1)[0][::-1].strip(".")
            return host_in_site(host, site)

        storage += _sqlite_delete(root / "webappsstore.sqlite", "webappsstore2", "originKey", legacy)

        def perm(origin: str) -> bool:
            host = urlsplit(origin.split("^", 1)[0]).hostname or ""
            return host_in_site(host, site)

        permissions = _sqlite_delete(root / "permissions.sqlite", "moz_perms", "origin", perm)
        sw = root / "serviceworker.txt"
        with contextlib.suppress(OSError):
            if sw.is_file() and site in sw.read_text(errors="replace"):
                sw.unlink()
        for name in ("sessionstore.jsonlz4",):
            with contextlib.suppress(OSError):
                (root / name).unlink()
        _rmtree(root / "sessionstore-backups")
        return {"cookies": cookies, "storage": storage, "permissions": permissions}

    def sites(self, root: Path) -> list[str]:
        hosts = _sqlite_values(root / "cookies.sqlite", "moz_cookies", "host")
        base = root / "storage" / "default"
        if base.is_dir():
            for entry in base.iterdir():
                host, partition = _ff_origin_dir_sites(entry.name)
                if host and not partition:  # third-party storage partitioned under a site is that site's
                    hosts.append(host)
        return _sorted_sites(hosts)


# ---------------------------------------------------------------- Chromium


_CR_FILES = frozenset(
    {
        "Default/Network/Cookies",
        "Default/Network/Cookies-journal",
        "Default/Cookies",
        "Default/Cookies-journal",
        "Default/Network/TransportSecurity",  # HSTS: a site seen on HTTPS stays HTTPS-only
        f"{WORKER_DIR}/pending-clear.json",
        f"{WORKER_DIR}/origins.json",
    }
)
_CR_DIRS = (
    "Default/Local Storage",
    "Default/IndexedDB",
    "Default/WebStorage",
    "Default/Service Worker/Database",
    "Default/File System",
)
PENDING_CLEAR = "pending-clear.json"
ORIGINS = "origins.json"  # the origins the profile was used on (History is not kept); site.clear needs them
MAX_ORIGINS = 5000


def _saved_origins(root: Path) -> list[str]:
    try:
        got = json.loads((root / WORKER_DIR / ORIGINS).read_text())
    except OSError, ValueError:
        return []
    if not isinstance(got, list):
        return []
    return [o for o in got[:MAX_ORIGINS] if isinstance(o, str) and o and origin_of(o) == o]


def _history_origins(root: Path) -> list[str]:
    return [o for o in (origin_of(u) for u in _sqlite_values(root / "Default" / "History", "urls", "url")) if o]


def _cr_idb_host(name: str) -> str | None:
    """'https_www.example.com_0.indexeddb.leveldb' -> 'www.example.com'."""
    if ".indexeddb." not in name:
        return None
    stem = name.split(".indexeddb.", 1)[0]
    scheme, _, rest = stem.partition("_")
    if scheme not in {"http", "https"}:
        return None
    host, _, _port = rest.rpartition("_")
    return host or None


_CR_SHARED = {
    "Default/Local Storage/leveldb": "every site's local storage",
    "Default/Service Worker/Database": "every site's service workers",
}


class ChromiumLayout:
    name = "chromium"

    def unit_of(self, rel: PurePosixPath) -> str | None:
        p = rel.as_posix()
        for shared in _CR_SHARED:
            if p == shared or p.startswith(shared + "/"):
                return shared  # one database for every site: kept or left out whole
        for d in _CR_DIRS:
            if p.startswith(d + "/"):
                return f"{d}/{p[len(d) + 1 :].split('/', 1)[0]}"
        return None

    def label(self, unit: str) -> str:
        if unit in _CR_SHARED:
            return _CR_SHARED[unit]
        name = unit.rsplit("/", 1)[-1]
        if unit.startswith("Default/IndexedDB/") and ".indexeddb." in name:
            scheme, _, rest = name.split(".indexeddb.", 1)[0].partition("_")
            host, _, port = rest.rpartition("_")
            if scheme in {"http", "https"} and host:
                return f"{scheme}://{host}" + (f":{port}" if port not in ("", "0") else "")
        return "a site's file storage" if unit.startswith("Default/File System/") else "a site's storage"

    def group_of(self, unit: str) -> tuple[str, bool]:
        # Chromium keeps third-party storage unpartitioned here (one directory per origin): a site's subdomains
        # still add up to one group.
        host = _cr_idb_host(unit.rsplit("/", 1)[-1]) if unit.startswith("Default/IndexedDB/") else None
        if host:
            return registrable_domain(host) or host, False
        return self.label(unit), False

    def allowed(self, rel: PurePosixPath, is_dir: bool) -> bool:
        p = rel.as_posix()
        if is_dir:
            return _within(p, _CR_DIRS) or _ancestor_of(p, _CR_DIRS) or _ancestor_of(p, _CR_FILES)
        if rel.name.endswith(".tmp") or rel.name == "LOCK":
            return False
        return p in _CR_FILES or _within(p, _CR_DIRS)

    def before_pack(self, root: Path) -> None:
        origins = list(dict.fromkeys(_history_origins(root) + _saved_origins(root)))[:MAX_ORIGINS]
        if origins:
            path = root / WORKER_DIR / ORIGINS
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(json.dumps(origins))

    def _cookie_dbs(self, root: Path) -> list[Path]:
        return [root / "Default" / "Network" / "Cookies", root / "Default" / "Cookies"]

    def clear_site(self, root: Path, site: str) -> dict[str, int]:
        cookies = sum(
            _sqlite_delete(db, "cookies", "host_key", lambda h: host_in_site(h, site)) for db in self._cookie_dbs(root)
        )
        storage = 0
        idb = root / "Default" / "IndexedDB"
        if idb.is_dir():
            for entry in idb.iterdir():
                host = _cr_idb_host(entry.name)
                if host and host_in_site(host, site):
                    _rmtree(entry)
                    storage += 1
        # Local Storage and service workers live in LevelDB files that cannot be edited here: the engine clears
        # those origins through the browser before the first page loads (see engines/patchright.py).
        origins = {f"{scheme}://{h}" for h in (site, "www." + site) for scheme in ("https", "http")}
        for o in _history_origins(root) + _saved_origins(root):
            h = urlsplit(o).hostname
            if h and host_in_site(h, site):
                origins.add(o)
        pending_path = root / WORKER_DIR / PENDING_CLEAR
        pending: dict[str, list[str]] = {"origins": []}
        with contextlib.suppress(OSError, ValueError):
            pending = json.loads(pending_path.read_text())
        origins.update(pending.get("origins", []))
        pending_path.parent.mkdir(parents=True, exist_ok=True)
        pending_path.write_text(json.dumps({"origins": sorted(origins)}))
        return {"cookies": cookies, "storage": storage, "permissions": 0}

    def sites(self, root: Path) -> list[str]:
        hosts: list[str] = []
        for db in self._cookie_dbs(root):
            hosts += _sqlite_values(db, "cookies", "host_key")
        idb = root / "Default" / "IndexedDB"
        if idb.is_dir():
            hosts += [h for h in (_cr_idb_host(e.name) for e in idb.iterdir()) if h]
        return _sorted_sites(hosts)


def layout_for(engine: str) -> Layout:
    return FirefoxLayout() if engine == "camoufox" else ChromiumLayout()

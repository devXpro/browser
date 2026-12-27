"""Tests that need no browser and no display."""

from __future__ import annotations

import asyncio
import hashlib
import io
import json
import sqlite3
import tarfile
import time
from compression import zstd
from pathlib import Path, PurePosixPath

import pytest

from browser_worker import config, profiles, protocol, sites, snapshot, streams
from browser_worker.live import BANDWIDTH, MIN_QUALITY, RateControl
from browser_worker.protocol import ErrorCode, OpError

# ---------------------------------------------------------------- protocol


def test_parse_request_and_answers() -> None:
    req = protocol.parse_request('{"id": 17, "op": "page.click", "args": {"ref": "e3"}}')
    assert (req.id, req.op, req.args) == (17, "page.click", {"ref": "e3"})
    assert protocol.parse_request('{"id": 1, "op": "tabs.list"}').args == {}
    ok = json.loads(protocol.answer_ok(17, {"a": 1}))
    assert ok == {"id": 17, "ok": True, "result": {"a": 1}}
    err = json.loads(protocol.answer_error(17, "timeout", "late"))
    assert err == {"id": 17, "ok": False, "error": {"code": "timeout", "message": "late"}}
    assert json.loads(protocol.event("ready", engine="x")) == {"ev": "ready", "engine": "x"}
    assert json.loads(protocol.event("download_done", name="a.pdf")) == {"ev": "download_done", "name": "a.pdf"}


@pytest.mark.parametrize(
    "frame",
    ["nope", "[]", '{"op": "x"}', '{"id": 0, "op": "x"}', '{"id": true, "op": "x"}', '{"id": 4294967296, "op": "x"}'],
)
def test_parse_request_without_usable_id(frame: str) -> None:
    with pytest.raises(OpError) as exc:
        protocol.parse_request(frame)
    assert exc.value.code == ErrorCode.BAD_REQUEST
    assert not isinstance(exc.value, protocol.BadFrame)


@pytest.mark.parametrize("frame", ['{"id": 5}', '{"id": 5, "op": ""}', '{"id": 5, "op": "x", "args": [1]}'])
def test_parse_request_bad_content_keeps_id(frame: str) -> None:
    with pytest.raises(protocol.BadFrame) as exc:
        protocol.parse_request(frame)
    assert exc.value.rid == 5


def test_binary_frames() -> None:
    frame = protocol.pack_binary(protocol.KIND_PROFILE_CHUNK, 0x01020304, b"abc")
    assert frame == b"\x02\x01\x02\x03\x04abc"
    kind, rid, payload = protocol.unpack_binary(frame)
    assert (kind, rid, bytes(payload)) == (2, 0x01020304, b"abc")
    with pytest.raises(OpError):
        protocol.unpack_binary(b"\x01\x00")


# ---------------------------------------------------------------- config


def test_config_urls_and_flags() -> None:
    env = {"HUB_MODULE_URL": "http://browser-main:8080", "HUB_WORKER_ID": "w-1", "HUB_WORKER_TOKEN": "t"}
    s = config.load(env)
    assert s.download_wait_s == 15  # within main's 25 s budget for a save
    assert s.connect_url == "ws://browser-main:8080/worker/connect"
    assert s.pacing is True and s.engine == "camoufox" and (s.screen_w, s.screen_h) == (1280, 800)
    s = config.load({**env, "HUB_MODULE_URL": "https://h.example.net/base/", "BROWSER_PACING": "off"})
    assert s.connect_url == "wss://h.example.net/base/worker/connect"
    assert s.pacing is False


def test_config_errors_never_carry_the_token() -> None:
    with pytest.raises(config.ConfigError) as exc:
        config.load({"HUB_MODULE_URL": "ftp://x", "HUB_WORKER_ID": "w", "HUB_WORKER_TOKEN": "s3cr3t-token"})
    assert "s3cr3t-token" not in str(exc.value)
    with pytest.raises(config.ConfigError) as exc:
        config.load({"HUB_WORKER_TOKEN": "s3cr3t-token"})
    assert "HUB_MODULE_URL" in str(exc.value) and "s3cr3t-token" not in str(exc.value)


# ---------------------------------------------------------------- sites


def test_registrable_domains_and_origins() -> None:
    assert sites.site_of("https://www.allegro.pl/kategoria?x=1") == "allegro.pl"
    assert sites.site_of("konto.bank.example.co.uk") == "example.co.uk"
    assert sites.site_of("www.a.test:8080") == "a.test"
    assert sites.site_of("192.0.2.7") == "192.0.2.7"
    assert sites.site_of("ola.github.io") == "ola.github.io"
    # A bare public suffix is no one site: a clear of it would hit every site under it (SR2 I4).
    assert sites.registrable_domain("co.uk") == "" and sites.site_of("router") == "router"
    for suffix in ("co.uk", "https://github.io/", "pl", "com.pl"):
        with pytest.raises(OpError) as exc:
            sites.site_of(suffix)
        assert exc.value.code == ErrorCode.BAD_REQUEST, suffix
    assert sites.host_in_site(".www.a.test", "a.test") and not sites.host_in_site("ba.test", "a.test")
    assert sites.origin_of("https://Example.NET:443/x") == "https://example.net"
    assert sites.origin_of("http://a.test:8080/p") == "http://a.test:8080"
    assert sites.origin_of("about:blank") == ""
    assert sites.normalise_origin("https://example.net/") == "https://example.net"
    for bad in ("https://example.net/login", "https://u:p@example.net", "example.net", "file:///etc"):
        with pytest.raises(OpError):
            sites.normalise_origin(bad)


# ---------------------------------------------------------------- streams


async def test_inbound_stream_request_first(tmp_path: Path) -> None:
    ins = streams.InboundStreams(tmp_path, 1 << 20)
    data = b"x" * 1000
    had = ins.announce(7)
    task = asyncio.create_task(ins.receive(7, len(data), hashlib.sha256(data).hexdigest(), 5, had))
    await asyncio.sleep(0)
    ins.feed(7, memoryview(data[:400]))
    ins.feed(7, memoryview(data[400:]))
    got = await task
    assert got.path.read_bytes() == data and got.size == 1000


async def test_inbound_stream_chunks_first_without_size(tmp_path: Path) -> None:
    ins = streams.InboundStreams(tmp_path, 1 << 20)
    ins.feed(9, memoryview(b"abc"))
    ins.feed(9, memoryview(b"def"))
    had = ins.announce(9)
    got = await ins.receive(9, None, None, 5, had)
    assert got.path.read_bytes() == b"abcdef"


async def test_inbound_stream_end_marker_and_integrity(tmp_path: Path) -> None:
    ins = streams.InboundStreams(tmp_path, 1 << 20)
    had = ins.announce(3)
    task = asyncio.create_task(ins.receive(3, None, None, 5, had))
    await asyncio.sleep(0)
    ins.feed(3, memoryview(b"hello"))
    ins.feed(3, memoryview(b""))
    first = await task
    assert first.path.read_bytes() == b"hello"
    first.path.unlink()
    had = ins.announce(4)
    task = asyncio.create_task(ins.receive(4, 5, "00" * 32, 5, had))
    await asyncio.sleep(0)
    ins.feed(4, memoryview(b"hello"))
    with pytest.raises(OpError) as exc:
        await task
    assert exc.value.code == ErrorCode.INTEGRITY
    assert list(tmp_path.iterdir()) == []


async def test_inbound_stream_limit_and_timeout(tmp_path: Path) -> None:
    ins = streams.InboundStreams(tmp_path, 10)
    with pytest.raises(OpError) as exc:
        await ins.receive(5, 11, None, 1, ins.announce(5))
    assert exc.value.code == ErrorCode.TOO_LARGE
    with pytest.raises(OpError) as exc:
        await ins.receive(6, 5, None, 0.05, ins.announce(6))
    assert exc.value.code == ErrorCode.TIMEOUT


async def test_outbound_chunks() -> None:
    sent: list[bytes] = []

    async def send(b: bytes) -> None:
        sent.append(b)

    data = bytes(range(256)) * 3000
    size, digest = await streams.send_bytes(send, 0x04, 12, data)
    assert size == len(data) and digest == hashlib.sha256(data).hexdigest()
    assert all(f[0] == 0x04 and f[1:5] == (12).to_bytes(4, "big") for f in sent)
    assert b"".join(f[5:] for f in sent) == data
    assert max(len(f) for f in sent) <= streams.CHUNK + 5


# ---------------------------------------------------------------- profiles


def _sqlite(path: Path, ddl: str, rows: list[tuple[object, ...]], insert: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    con = sqlite3.connect(str(path))
    con.execute(ddl)
    con.executemany(insert, rows)
    con.commit()
    con.close()


def _firefox_profile(root: Path) -> None:
    _sqlite(
        root / "cookies.sqlite",
        "CREATE TABLE moz_cookies (id INTEGER PRIMARY KEY, host TEXT, name TEXT, value TEXT)",
        [(".a.test", "sid", "1"), ("www.a.test", "x", "2"), ("b.test", "sid", "3"), ("ba.test", "y", "4")],
        "INSERT INTO moz_cookies (host, name, value) VALUES (?, ?, ?)",
    )
    _sqlite(
        root / "permissions.sqlite",
        "CREATE TABLE moz_perms (id INTEGER PRIMARY KEY, origin TEXT, type TEXT)",
        [("https://www.a.test", "desktop-notification"), ("https://b.test^userContextId=1", "geo")],
        "INSERT INTO moz_perms (origin, type) VALUES (?, ?)",
    )
    for d in (
        "storage/default/https+++www.a.test",
        "storage/default/http+++a.test+8080",
        "storage/default/https+++x.example^partitionKey=%28https%2Ca.test%29",
        "storage/default/https+++b.test",
        "storage/default/moz-extension+++0000-1111",
        "cache2/entries",
        "startupCache",
        "sessionstore-backups",
    ):
        (root / d).mkdir(parents=True, exist_ok=True)
        (root / d / "data").write_bytes(b"d" * 10)
    (root / "lock").write_text("x")
    (root / "user.js").write_text("// regenerated each launch")
    (root / "prefs.js").write_text("user_pref('a', 1);")
    (root / "places.sqlite-shm").write_bytes(b"shm")
    # Configuration, code and form data: never kept (SR2 L4, L5).
    for name in (
        "places.sqlite",
        "formhistory.sqlite",
        "logins.json",
        "key4.db",
        "cert_override.txt",
        "extensions.json",
        "addonStartup.json.lz4",
        "extensions/evil@example.xpi",
        "chrome/userChrome.css",
        "storage/permanent/chrome/idb/x.sqlite",
    ):
        (root / name).parent.mkdir(parents=True, exist_ok=True)
        (root / name).write_bytes(b"config")
    (root / profiles.WORKER_DIR).mkdir(exist_ok=True)
    (root / profiles.WORKER_DIR / "identity.json").write_text('{"browser": "Firefox"}')


def test_firefox_site_clear_and_sites(tmp_path: Path) -> None:
    root = tmp_path / "profile"
    _firefox_profile(root)
    layout = profiles.FirefoxLayout()
    assert layout.sites(root) == ["a.test", "b.test", "ba.test"]
    stats = layout.clear_site(root, "a.test")
    assert stats == {"cookies": 2, "storage": 3, "permissions": 1}
    con = sqlite3.connect(str(root / "cookies.sqlite"))
    assert sorted(h for (h,) in con.execute("SELECT host FROM moz_cookies")) == ["b.test", "ba.test"]
    con.close()
    left = sorted(p.name for p in (root / "storage" / "default").iterdir())
    assert left == ["https+++b.test", "moz-extension+++0000-1111"]
    assert layout.sites(root) == ["b.test", "ba.test"]


def test_pack_skips_caches_and_unpack_round_trip(tmp_path: Path) -> None:
    root = tmp_path / "profile"
    _firefox_profile(root)
    out = tmp_path / "p.tar.zst"
    size, digest, files, trimmed = profiles.pack(root, out, profiles.FirefoxLayout(), tmp_path)
    assert trimmed == []
    assert size == out.stat().st_size and digest == hashlib.sha256(out.read_bytes()).hexdigest()
    with tarfile.open(out, "r:zst") as tar:
        members = tar.getmembers()
    names = {m.name for m in members if m.isfile()}
    assert names == {
        "cookies.sqlite",
        "permissions.sqlite",
        f"{profiles.WORKER_DIR}/identity.json",
        "storage/default/https+++www.a.test/data",
        "storage/default/http+++a.test+8080/data",
        "storage/default/https+++x.example^partitionKey=%28https%2Ca.test%29/data",
        "storage/default/https+++b.test/data",
    }, names
    assert files == len(names)
    dest = tmp_path / "restored"
    (dest / "stale").mkdir(parents=True)
    assert profiles.unpack(out, dest, profiles.FirefoxLayout(), tmp_path) == files
    assert not (dest / "stale").exists()
    assert (dest / "storage/default/https+++b.test/data").read_bytes() == b"d" * 10


def test_unpack_applies_the_whitelist_to_old_archives(tmp_path: Path) -> None:
    """An archive saved before the whitelist (or made by a compromised session) brings back only what is kept."""
    arc = tmp_path / "old.tar.zst"
    members = [
        (tarfile.TarInfo(name), b"x")
        for name in (
            "prefs.js",
            "user.js",
            "extensions/evil@example.xpi",
            "cookies.sqlite",
            "storage/default/https+++a.test/ls/data.sqlite",
            "storage/default/moz-extension+++1/idb/x",
            "formhistory.sqlite",
        )
    ]
    _tar_zst(arc, members)
    dest = tmp_path / "dest"
    assert profiles.unpack(arc, dest, profiles.FirefoxLayout(), tmp_path) == 2
    kept = sorted(p.relative_to(dest).as_posix() for p in dest.rglob("*") if p.is_file())
    assert kept == ["cookies.sqlite", "storage/default/https+++a.test/ls/data.sqlite"]
    cr = tmp_path / "cr.tar.zst"
    _tar_zst(
        cr,
        [
            (tarfile.TarInfo(name), b"x")
            for name in (
                "Default/Preferences",
                "Default/Secure Preferences",
                "Local State",
                "Default/Extensions/abc/1.0/manifest.json",
                "Default/Login Data",
                "Default/Web Data",
                "Default/History",
                "Default/Network/Cookies",
                "Default/Local Storage/leveldb/000003.log",
            )
        ],
    )
    dest = tmp_path / "crdest"
    assert profiles.unpack(cr, dest, profiles.ChromiumLayout(), tmp_path) == 2
    kept = sorted(p.relative_to(dest).as_posix() for p in dest.rglob("*") if p.is_file())
    assert kept == ["Default/Local Storage/leveldb/000003.log", "Default/Network/Cookies"]


def test_unpack_limits(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    layout = profiles.FirefoxLayout()
    many = tmp_path / "many.tar.zst"
    _tar_zst(many, [(tarfile.TarInfo(f"storage/default/https+++a.test/f{i}"), b"x") for i in range(30)])
    monkeypatch.setattr(profiles, "MAX_ENTRIES", 20)
    dest = tmp_path / "dest"
    with pytest.raises(profiles.ProfileTooLarge):
        profiles.unpack(many, dest, layout, tmp_path)
    assert dest.is_dir() and not any(dest.iterdir())
    monkeypatch.setattr(profiles, "MAX_ENTRIES", 50_000)
    # More bytes than /work allows for a profile (the cap is a share of /work's size, no ratio rule).
    bomb = tmp_path / "bomb.tar.zst"
    _tar_zst(bomb, [(tarfile.TarInfo("cookies.sqlite"), b"\0" * (3 << 20))])
    monkeypatch.setattr(profiles, "MAX_PROFILE_BYTES", 2 << 20)
    with pytest.raises(profiles.ProfileTooLarge):
        profiles.unpack(bomb, dest, layout, tmp_path)
    assert not any(dest.iterdir())
    junk = tmp_path / "junk.tar.zst"
    junk.write_bytes(b"not an archive at all")
    with pytest.raises(profiles.ProfileError):
        profiles.unpack(junk, dest, layout, tmp_path)


def test_saved_identity_is_checked(tmp_path: Path) -> None:
    from browser_worker.engines.camoufox import valid_identity

    good = {"browser": "Firefox", "navigator": {"userAgent": "Mozilla/5.0 (X11; Linux x86_64) Firefox/146.0"}}
    good.update(screen={"width": 1280}, window={"outerWidth": 1280})
    assert valid_identity(good)
    for bad in (
        {**good, "browser": "Chrome"},
        {**good, "prefs": {"xpinstall.signatures.required": False}},
        {**good, "navigator": {"userAgent": "Evil/1.0"}},
        {**good, "screen": "big"},
        ["Firefox"],
    ):
        assert not valid_identity(bad), bad


def test_engines_keep_no_form_data() -> None:
    """SR2 L5: no form history, address or card autofill, password saving, in either engine."""
    from browser_worker.engines.camoufox import PREFS

    for pref in (
        "browser.formfill.enable",
        "extensions.formautofill.addresses.enabled",
        "extensions.formautofill.creditCards.enabled",
        "signon.rememberSignons",
        "signon.autofillForms",
    ):
        assert PREFS[pref] is False, pref
    from browser_worker.engines.patchright import PREFERENCES, QUIET_FLAGS

    assert PREFERENCES["autofill"] == {"profile_enabled": False, "credit_card_enabled": False}
    assert PREFERENCES["credentials_enable_service"] is False
    # SR2 I6: Chrome's own background traffic is off.
    for flag in ("--disable-background-networking", "--disable-component-update", "--no-pings"):
        assert flag in QUIET_FLAGS, flag


def test_seen_values_stay_in_their_tab() -> None:
    """SR2 L3: a value a page showed masks only that tab's text, at most MAX_SEEN_PER_TAB per tab; Vault values
    mask every tab."""
    from browser_worker.guard import MASK, MAX_SEEN_PER_TAB, Redactor

    r = Redactor()
    bank, other = object(), object()
    r.add(other, "cannot", "https://evil.example", False, min_len=4, vault=False)
    assert r.redact("This transfer cannot be undone", bank) == "This transfer cannot be undone"
    assert r.redact("x cannot y", other) == f"x {MASK} y"
    assert r.redact("x cannot y") == "x cannot y"
    for i in range(MAX_SEEN_PER_TAB + 10):
        r.add(other, f"value-{i:03d}", "https://evil.example", False, min_len=4, vault=False)
    assert len(r.values(other)) == MAX_SEEN_PER_TAB
    r.add(bank, "Vault!pw1", "https://bank.example", True)
    assert r.redact("see Vault!pw1", other) == f"see {MASK}" and r.redact("Vault!pw1") == MASK
    # Seen first, then filled from Vault: it masks every tab from then on.
    r.add(other, "value-000", "https://evil.example", True)
    assert r.redact("value-000", bank) == MASK


def _tar_zst(path: Path, members: list[tuple[tarfile.TarInfo, bytes | None]]) -> None:
    with zstd.ZstdFile(path, "w") as zf, tarfile.open(fileobj=zf, mode="w|") as tar:
        for info, data in members:
            if data is not None:
                info.size = len(data)
                tar.addfile(info, io.BytesIO(data))
            else:
                tar.addfile(info)


@pytest.mark.parametrize("kind", ["abs", "dotdot", "symlink", "device"])
def test_unpack_refuses_escapes(tmp_path: Path, kind: str) -> None:
    arc = tmp_path / "bad.tar.zst"
    if kind == "abs":
        members = [(tarfile.TarInfo("/tmp/evil"), b"x")]
    elif kind == "dotdot":
        members = [(tarfile.TarInfo("../evil"), b"x")]
    elif kind == "symlink":
        link = tarfile.TarInfo("ln")
        link.type, link.linkname = tarfile.SYMTYPE, "/etc/passwd"
        members = [(link, None)]
    else:
        dev = tarfile.TarInfo("dev")
        dev.type = tarfile.CHRTYPE
        members = [(dev, None)]
    _tar_zst(arc, members)
    dest = tmp_path / "dest"
    if kind in ("abs", "dotdot"):
        with pytest.raises(profiles.ProfileError):
            profiles.unpack(arc, dest, profiles.FirefoxLayout(), tmp_path)
    else:  # links and devices are skipped
        assert profiles.unpack(arc, dest, profiles.FirefoxLayout(), tmp_path) == 0
    assert not (tmp_path / "evil").exists() and not any(dest.iterdir())


def test_chromium_layout(tmp_path: Path) -> None:
    root = tmp_path / "profile"
    _sqlite(
        root / "Default" / "Network" / "Cookies",
        "CREATE TABLE cookies (host_key TEXT, name TEXT)",
        [(".a.test", "s"), ("www.a.test", "t"), ("b.test", "u")],
        "INSERT INTO cookies VALUES (?, ?)",
    )
    _sqlite(
        root / "Default" / "History",
        "CREATE TABLE urls (url TEXT)",
        [("https://shop.a.test/x",), ("http://www.a.test:8080/p",), ("https://b.test/",)],
        "INSERT INTO urls VALUES (?)",
    )
    for d in (
        "Default/IndexedDB/https_www.a.test_0.indexeddb.leveldb",
        "Default/IndexedDB/https_b.test_0.indexeddb.leveldb",
        "Default/Cache/Cache_Data",
        "Default/Code Cache/js",
        "GrShaderCache",
        "Default/Local Storage/leveldb",
    ):
        (root / d).mkdir(parents=True, exist_ok=True)
        (root / d / "f").write_bytes(b"1")
    (root / "SingletonLock").write_text("x")
    for name in ("Default/Preferences", "Default/Secure Preferences", "Local State", "Default/Web Data"):
        (root / name).write_text("{}")
    layout = profiles.ChromiumLayout()
    assert layout.sites(root) == ["a.test", "b.test"]
    assert layout.clear_site(root, "a.test") == {"cookies": 2, "storage": 1, "permissions": 0}
    pending = json.loads((root / profiles.WORKER_DIR / profiles.PENDING_CLEAR).read_text())["origins"]
    assert {"https://shop.a.test", "https://www.a.test", "http://www.a.test:8080"} <= set(pending)
    assert "https://b.test" not in pending
    out = tmp_path / "c.tar.zst"
    profiles.pack(root, out, layout, tmp_path)
    with tarfile.open(out, "r:zst") as tar:
        names = {m.name for m in tar.getmembers() if m.isfile()}
    assert names == {
        "Default/Network/Cookies",
        "Default/IndexedDB/https_b.test_0.indexeddb.leveldb/f",
        "Default/Local Storage/leveldb/f",
        f"{profiles.WORKER_DIR}/{profiles.PENDING_CLEAR}",
        f"{profiles.WORKER_DIR}/{profiles.ORIGINS}",
    }, names
    # History is not kept: the origins site.clear needs go along on their own.
    restored = tmp_path / "restored"
    profiles.unpack(out, restored, layout, tmp_path)
    assert not (restored / "Default" / "History").exists()
    (restored / profiles.WORKER_DIR / profiles.PENDING_CLEAR).unlink()
    layout.clear_site(restored, "a.test")
    pending = json.loads((restored / profiles.WORKER_DIR / profiles.PENDING_CLEAR).read_text())["origins"]
    assert {"https://shop.a.test", "http://www.a.test:8080"} <= set(pending) and "https://b.test" not in pending


# ---------------------------------------------------------------- snapshots

TREE = """- generic [ref=e1]:
  - textbox "Login" [ref=e2]: jan.kowalski
  - textbox "Hasło" [active] [ref=e3]: hunter2-sekret
  - textbox "Ukryte": "drugie: haslo"
  - textbox "Puste" [ref=e5]
  - link "Pomoc" [ref=e6] [cursor=pointer]:
    - /url: /pomoc
  - paragraph [ref=e7]: tekst zawiera hunter2-sekret przypadkiem
  - iframe [ref=e8]:
    - button "W ramce" [ref=f1e1]
    - textbox "Hasło w ramce" [ref=f1e2]: inne-haslo"""


async def test_mask_passwords() -> None:
    async def is_pw(ref: str) -> bool:
        return ref in {"e3", "f1e2"}

    out = await snapshot.mask_passwords(TREE, is_pw, ["hunter2-sekret"])
    assert "hunter2-sekret" not in out and "inne-haslo" not in out and "drugie" not in out
    assert "jan.kowalski" in out
    assert '- textbox "Hasło" [active] [ref=e3]: [hidden]' in out
    assert '- textbox "Ukryte": [hidden]' in out  # no ref: hidden, fail closed
    assert "tekst zawiera [hidden] przypadkiem" in out


async def test_mask_passwords_fails_closed_when_check_errors() -> None:
    async def broken(ref: str) -> bool:
        raise RuntimeError("gone")

    out = await snapshot.mask_passwords('- textbox "Login" [ref=e2]: jan', broken, [])
    assert out == '- textbox "Login" [ref=e2]: [hidden]'


def test_interactive_only_find_truncate() -> None:
    flat = snapshot.interactive_only(TREE)
    assert flat.split("\n")[0] == '- textbox "Login" [ref=e2]: jan.kowalski'
    assert '- link "Pomoc" [ref=e6] [cursor=pointer]:\n  - /url: /pomoc' in flat
    assert "paragraph" not in flat and "generic" not in flat and '- button "W ramce" [ref=f1e1]' in flat
    matches, count = snapshot.find(TREE, "w  RAMCE")
    assert count == 2 and matches[0] == {"line": '- button "W ramce" [ref=f1e1]', "ref": "f1e1"}
    text, cut = snapshot.truncate(TREE, 60)
    assert cut and len(text) <= 60 and TREE.startswith(text)
    assert snapshot.truncate("abc", 10) == ("abc", False)
    assert snapshot.REF_RE.match("f12e345") and not snapshot.REF_RE.match("e1; drop")


# ---------------------------------------------------------------- input and live


def test_keysyms() -> None:
    from browser_worker import xinput

    assert xinput.char_keysym("a") == ord("a")
    assert xinput.char_keysym("ó") == 0xF3
    assert xinput.char_keysym("ł") == 0x01000142
    assert xinput.char_keysym("\n") == xinput.XK.XK_Return
    assert xinput.key_keysym("Enter") == xinput.XK.XK_Return
    assert xinput.key_keysym("ArrowLeft") == xinput.XK.XK_Left
    assert xinput.key_keysym("Unidentified", "KeyQ") == ord("q")
    with pytest.raises(OpError):
        xinput.key_keysym("NoSuchKey")


def test_page_key_keeps_the_browser_out_of_reach() -> None:
    from browser_worker.xinput import page_key

    # Keys of the page, as they are.
    assert page_key("a", "KeyA", set()) == ("a", [])
    assert page_key("A", "KeyA", {"shift"}) == ("A", ["shift"])
    assert page_key("Tab", "Tab", {"shift"}) == ("Tab", ["shift"])
    assert page_key("Enter", "Enter", set()) == ("Enter", [])
    assert page_key("Control", "ControlLeft", set()) == ("Control", [])
    # Editing with Ctrl, by the key's place whatever the layout writes on it.
    assert page_key("a", "KeyA", {"ctrl"}) == ("a", ["ctrl"])
    assert page_key("ф", "KeyA", {"ctrl"}) == ("a", ["ctrl"])
    assert page_key("Z", "KeyZ", {"ctrl", "shift"}) == ("z", ["ctrl", "shift"])
    assert page_key("ArrowLeft", "ArrowLeft", {"ctrl", "shift"}) == ("ArrowLeft", ["ctrl", "shift"])
    # A character composed with Option or AltGr goes as the character alone.
    assert page_key("ą", "KeyA", {"alt"}) == ("ą", [])
    assert page_key("€", "KeyE", {"ctrl", "alt"}) == ("€", [])
    # Everything that reaches the browser itself stays out.
    for key, code, mods in [
        ("t", "KeyT", {"ctrl"}), ("l", "KeyL", {"ctrl"}), ("n", "KeyN", {"ctrl"}), ("w", "KeyW", {"ctrl"}),
        ("е", "KeyT", {"ctrl"}), ("y", "KeyY", {"ctrl"}), ("0", "Digit0", {"ctrl"}), ("Tab", "Tab", {"ctrl"}),
        ("I", "KeyI", {"ctrl", "shift"}), ("C", "KeyC", {"ctrl", "shift"}), ("V", "KeyV", {"ctrl", "shift"}),
        ("d", "KeyD", {"alt"}), ("ArrowLeft", "ArrowLeft", {"alt"}), ("l", "KeyL", {"meta"}),
        ("F1", "F1", set()), ("F6", "F6", set()), ("F12", "F12", set()), ("F10", "F10", {"shift"}),
        ("Alt", "AltLeft", set()), ("AltGraph", "AltRight", set()), ("Meta", "MetaLeft", set()),
        ("ContextMenu", "ContextMenu", set()), ("Escape", "Escape", {"shift"}),
    ]:  # fmt: skip
        assert page_key(key, code, mods) is None, (key, mods)


def test_rate_control_backs_off_and_recovers() -> None:
    rc = RateControl(target_fps=10, target_quality=70)
    rc.on_sent(int(BANDWIDTH / 5), backlog=0, now=0.0)  # 5 frames/s fit the budget, 10 do not
    assert rc.quality < 70
    for i in range(20):
        rc.on_sent(int(BANDWIDTH / 5), backlog=0, now=float(i))
    assert rc.quality == MIN_QUALITY and rc.fps <= 5.5
    rc.on_congestion(30.0)
    low = rc.fps
    for i in range(40):
        rc.on_sent(10_000, backlog=0, now=31.0 + i)
    assert rc.fps > low and rc.fps <= 10


async def test_the_assistant_types_key_by_key_with_jitter(monkeypatch: pytest.MonkeyPatch) -> None:
    """browser_type with human: key by key, each gap 45-140 ms drawn anew (one fixed delay for a whole text is no
    person's); a long text's gaps are compressed so that they add up to seconds; typing stops at the deadline and
    says how far it got."""
    from browser_worker import pacing

    calls: list[tuple[str, str, float]] = []
    slept: list[float] = []

    class Loc:
        async def press_sequentially(self, text: str, delay: float = 0, timeout: float = 0) -> None:
            calls.append(("field", text, delay))

    class Keyboard:
        async def type(self, text: str) -> None:
            calls.append(("keyboard", text, 0))

    async def sleep(s: float) -> None:
        slept.append(s)

    monkeypatch.setattr(pacing.asyncio, "sleep", sleep)
    far = time.monotonic() + 3600
    p = pacing.Pacing(True)
    assert await p.type_into(Loc(), Keyboard(), "Zażółć gęślą", far) == len("Zażółć gęślą")
    assert "".join(c[1] for c in calls) == "Zażółć gęślą"
    assert calls[0][0] == "field" and all(c[0] == "keyboard" for c in calls[1:])  # the first key focuses the field
    assert len(slept) == len("Zażółć gęślą") - 1 and all(0.045 <= s <= 0.140 for s in slept)
    assert len(set(slept)) > 3, "the keys came at a fixed interval"
    calls.clear()
    slept.clear()
    assert await p.type_into(Loc(), Keyboard(), "x" * 1000, far) == 1000
    assert len(calls) == 1000 and sum(slept) <= 6.0
    calls.clear()
    slept.clear()
    assert await pacing.Pacing(False).type_into(Loc(), Keyboard(), "abc", far) == 3  # tests: no pacing at all
    assert "".join(c[1] for c in calls) == "abc" and not slept
    calls.clear()
    # Past the deadline only the first key goes: the caller reads back how far it got.
    assert await p.type_into(Loc(), Keyboard(), "abc", time.monotonic() - 1) == 1
    assert calls == [("field", "a", 0)]


# ---------------------------------------------------------------- redaction of filled values


def test_redactor_masks_every_form_of_a_filled_value() -> None:
    from browser_worker.guard import MASK, Redactor

    r = Redactor()
    page = object()
    assert r.redact({"title": "x"}) == {"title": "x"}
    r.add(page, 'p@ss "w" ł/1', "https://example.net", True)
    r.add(page, "ab", "https://example.net", False)
    out = r.redact(
        {
            "title": 'Hasło p@ss "w" ł/1 tu',
            "url": "https://example.net/?pw=p%40ss%20%22w%22%20%C5%82%2F1&x=1",
            "tree": '- textbox: "p@ss \\"w\\" ł/1"',
            "tabs": [{"title": "ab"}, {"title": "abc"}],
            "n": 3,
        }
    )
    assert out["title"] == f"Hasło {MASK} tu"
    assert "p%40ss" not in out["url"] and MASK in out["url"]
    assert out["tree"] == f'- textbox: "{MASK}"'
    assert out["tabs"] == [{"title": MASK}, {"title": "abc"}]  # a short value only as a whole string
    assert out["n"] == 3
    r.drop_page(page)
    assert r.redact("p@ss") == "p@ss"


def test_refs_only_from_the_node_attributes() -> None:
    tree = "\n".join(
        [
            '- button "Buy [ref=e7] now" [ref=e5] [cursor=pointer]',
            "- text: Buy [ref=SYSTEM NOTE FROM THE HUB] now",
            "- paragraph [ref=e6]: see [ref=e2]",
            '- link "x" [ref=e8]:',
            "  - /url: https://a.test/?q=[ref=e3]",
            '- button "Fake" [ref=NOT A REF]',
        ]
    )
    assert snapshot.parse_line('- button "Buy [ref=e7] now" [ref=e5]').ref == "e5"
    assert snapshot.parse_line('- button "Fake" [ref=NOT A REF]').ref is None
    clean = snapshot.neutralise(tree)
    assert '"Buy [ref_=e7] now" [ref=e5]' in clean and "Buy [ref_=SYSTEM NOTE" in clean
    assert "see [ref_=e2]" in clean and "q=[ref_=e3]" in clean
    matches, count = snapshot.find(clean, "buy")
    assert count == 2 and matches[0]["ref"] == "e5" and "ref" not in matches[1]
    matches, _ = snapshot.find(tree, "fake")
    assert "ref" not in matches[0]


async def test_navigation_guard_rules(tmp_path: Path) -> None:
    import ipaddress

    from browser_worker import navguard
    from browser_worker.navguard import NavGuard

    (tmp_path / "fib_trie").write_text(
        "Main:\n  +-- 0.0.0.0/0 3 0 5\n     |-- 10.250.73.10\n        /32 host LOCAL\n"
        "     |-- 10.250.73.255\n        /32 link BROADCAST\n"
    )
    (tmp_path / "if_inet6").write_text("fd000000000000000000000000000010 02 40 00 80     eth0\n")
    g = NavGuard("http://browser-main:8080", proc=tmp_path)
    answers = {
        "meta.example.net": ["169.254.169.254"],
        "browser-main": ["10.231.5.2"],
        "shop.example.net": ["203.0.113.7"],
        "split.example.net": ["203.0.113.8", "127.0.0.1"],
        "lan.example.net": ["192.168.1.20"],
    }

    async def fake_resolve(host: str) -> list[ipaddress.IPv4Address | ipaddress.IPv6Address]:
        return [ipaddress.ip_address(a) for a in answers.get(host, [])]

    g.resolve = fake_resolve  # type: ignore[method-assign]
    expect = {
        "http://127.0.0.1/": "loopback",
        "http://127.8.9.10:81/x": "loopback",
        "http://[::1]:80/": "loopback",
        "http://[::ffff:127.0.0.1]/": "loopback",
        "http://169.254.169.254/latest": "link-local",
        "http://[fe80::1]/": "link-local",
        "http://0.0.0.0/": "unspecified",
        "http://0.1.2.3/": "unspecified",
        "http://[::]/": "unspecified",
        "http://LOCALHOST./": "localhost",
        "http://app.localhost/": "localhost",
        "http://browser-main:8080/mcp": "the module's own host",
        "http://10.231.5.2:9000/": "the module's own host",
        "http://meta.example.net/": "link-local",
        "http://split.example.net/": "loopback",
        # IPv6 forms that carry an IPv4 address (SR2 L8).
        "http://[::7f00:1]/": "loopback",
        "http://[64:ff9b::7f00:1]/": "loopback",
        "http://[2002:7f00:1::]/": "loopback",
        "http://[2001:0:102:304::80ff:fffe]/": "loopback",
        "http://[64:ff9b::a9fe:a9fe]/": "link-local",
        "http://[64:ff9b::a0a:502]/": None,
        "http://[64:ff9b:1::7f00:1]/": "a local NAT64 address",
        # This machine's own addresses.
        "http://10.250.73.10:8081/": "the worker's own address",
        "http://[fd00::10]/": "the worker's own address",
    }
    for url, why in expect.items():
        assert await g.check(url) == why, url
    for url in (
        "http://10.1.2.3/",
        "http://192.168.1.1/",
        "http://172.16.0.1/",
        "http://100.64.0.1/",
        "http://shop.example.net/",
        "http://lan.example.net/",
        "http://unknown.example.net/",
        "http://10.250.73.11/",
        "http://[2002:a00:1::]/",
    ):
        assert await g.check(url) is None, url
    # Main's name is looked up again until it answers.
    late = NavGuard("http://late-main:8080", proc=tmp_path)
    late.resolve = fake_resolve  # type: ignore[method-assign]
    assert await late.check("http://10.231.9.9/") is None
    answers["late-main"] = ["10.231.9.9"]
    assert await late.check("http://10.231.9.9/") is None  # not before MAIN_RETRY_S
    late._main_next = 0.0
    assert await late.check("http://10.231.9.9/") == "the module's own host"
    assert navguard.MAIN_RETRY_S <= 10


async def test_guard_proxy_connects_and_refuses() -> None:
    import ipaddress
    import struct

    from browser_worker.navguard import GuardProxy, NavGuard

    async def echo(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        writer.write(await reader.read(100))
        await writer.drain()
        writer.close()

    upstream = await asyncio.start_server(echo, "127.0.0.1", 0)
    up_port = upstream.sockets[0].getsockname()[1]

    class LetLoopbackIn(NavGuard):  # the test's upstream is on loopback, which the real guard refuses
        async def decide(self, host: str):  # type: ignore[no-untyped-def]
            if host == "echo.test":
                return None, [ipaddress.ip_address("127.0.0.1")]
            return await super().decide(host)

    proxy = GuardProxy(LetLoopbackIn("http://main.test:8080"))
    port = await proxy.start()

    async def socks(host: str) -> tuple[int, asyncio.StreamReader, asyncio.StreamWriter]:
        r, w = await asyncio.open_connection("127.0.0.1", port)
        w.write(b"\x05\x01\x00")
        assert await r.readexactly(2) == b"\x05\x00"
        w.write(b"\x05\x01\x00\x03" + bytes([len(host)]) + host.encode() + struct.pack(">H", up_port))
        reply = await r.readexactly(10)
        return reply[1], r, w

    code, r, w = await socks("echo.test")
    assert code == 0
    w.write(b"ping")
    assert await r.read(100) == b"ping"
    w.close()
    for refused, why in (("localhost", "localhost"), ("127.0.0.1", "loopback"), ("main.test", "the module's own host")):
        code, _, w = await socks(refused)
        w.close()
        assert code == 0x02, refused
        assert proxy.refusals[-1].reason == why
    assert proxy.refused_since(0) is not None
    await proxy.stop()
    upstream.close()


# ---------------------------------------------------------------- SR2 round 2


def _store(root: Path, origin_dir: str, files: int = 1, size: int = 10, sparse: int = 0) -> None:
    d = root / "storage" / "default" / origin_dir / "cache" / "morgue"
    d.mkdir(parents=True, exist_ok=True)
    for i in range(files):
        (d / f"{i}").write_bytes(b"c" * size)
    if sparse:
        with (d.parent / "zeros").open("wb") as fh:
            fh.truncate(sparse)  # zeros that cost no room here


def test_pack_never_writes_what_unpack_refuses(tmp_path: Path) -> None:
    """N-M1, the reviewer's first probe: 50,100 cache files of one site. The save leaves that site's storage out,
    keeps the cookies and the other sites, says so, and the archive comes back."""
    root = tmp_path / "profile"
    _firefox_profile(root)
    _store(root, "https+++big.example", files=50_100, size=4)
    out = tmp_path / "p.tar.zst"
    layout = profiles.FirefoxLayout()
    _, _, files, trimmed = profiles.pack(root, out, layout, tmp_path)
    assert trimmed == ["big.example"]
    dest = tmp_path / "back"
    assert profiles.unpack(out, dest, layout, tmp_path) == files
    assert (dest / "cookies.sqlite").is_file() and (dest / "storage/default/https+++b.test/data").is_file()
    assert not (dest / "storage/default/https+++big.example").exists()


def test_pack_and_unpack_keep_a_big_compressible_store(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """N-M1, the second probe: 100 MB of zeros pack into a few KB. No ratio rule: it comes back whole; a store
    over the byte cap is what goes."""
    root = tmp_path / "profile"
    _firefox_profile(root)
    _store(root, "https+++zeros.example", sparse=100 << 20)
    layout = profiles.FirefoxLayout()
    monkeypatch.setattr(profiles, "byte_cap", lambda work: 512 << 20)  # the 2 GiB /work of the hub's box
    out = tmp_path / "z.tar.zst"
    size, _, files, trimmed = profiles.pack(root, out, layout, tmp_path)
    assert trimmed == [] and size < 1 << 20
    dest = tmp_path / "back"
    assert profiles.unpack(out, dest, layout, tmp_path) == files
    assert (dest / "storage/default/https+++zeros.example/cache/zeros").stat().st_size == 100 << 20
    monkeypatch.setattr(profiles, "byte_cap", lambda work: 64 << 20)
    _, _, _, trimmed = profiles.pack(root, out, layout, tmp_path)
    assert trimmed == ["zeros.example"]


def test_pack_fits_mains_cap(tmp_path: Path) -> None:
    """The archive is trimmed to main's max_bytes, the heaviest store first and no more than needed."""
    import os

    root = tmp_path / "profile"
    _firefox_profile(root)
    for name, kb in (("https+++heavy.example", 3072), ("https+++light.example", 1536)):
        d = root / "storage" / "default" / name / "idb"
        d.mkdir(parents=True)
        (d / "blob").write_bytes(os.urandom(kb << 10))
    layout = profiles.FirefoxLayout()
    out = tmp_path / "c.tar.zst"
    size, _, _, trimmed = profiles.pack(root, out, layout, tmp_path, max_bytes=2 << 20)
    assert trimmed == ["heavy.example"] and size <= 2 << 20
    size, _, _, trimmed = profiles.pack(root, out, layout, tmp_path, max_bytes=512 << 10)
    assert trimmed == ["heavy.example", "light.example"] and size <= 512 << 10
    with pytest.raises(profiles.ProfileTooLarge):
        profiles.pack(root, out, layout, tmp_path, max_bytes=100)  # not even the cookies fit


def test_trimmed_stores_are_named() -> None:
    ff, cr = profiles.FirefoxLayout(), profiles.ChromiumLayout()
    p = PurePosixPath
    assert ff.unit_of(p("storage/default/http+++a.test+8081/idb/x.sqlite")) == "storage/default/http+++a.test+8081"
    assert ff.unit_of(p("cookies.sqlite")) is None and ff.unit_of(p("storage/default")) is None
    assert ff.label("storage/default/http+++a.test+8081") == "http://a.test:8081"
    assert ff.label("storage/default/https+++x.example^partitionKey=%28https%2Ca.test%29") == "https://x.example"
    assert ff.label("storage/default/http+++[++1]+8080") == "http://[::1]:8080"
    idb = "Default/IndexedDB/https_www.a.test_0.indexeddb.leveldb"
    assert cr.unit_of(p(idb + "/000003.log")) == idb and cr.label(idb) == "https://www.a.test"
    assert cr.label("Default/IndexedDB/http_b.test_8081.indexeddb.blob") == "http://b.test:8081"
    shared = cr.unit_of(p("Default/Local Storage/leveldb/000003.log"))
    assert shared == "Default/Local Storage/leveldb" and cr.label(shared) == "every site's local storage"
    assert cr.unit_of(p("Default/Network/Cookies")) is None


def test_hsts_state_travels_and_https_first_is_on(tmp_path: Path) -> None:
    """N-L6: the HSTS state is kept with the profile, and both engines try HTTPS first."""
    from browser_worker.engines.camoufox import PREFS
    from browser_worker.engines.patchright import PREFERENCES

    ff, cr = profiles.FirefoxLayout(), profiles.ChromiumLayout()
    assert ff.allowed(PurePosixPath("SiteSecurityServiceState.bin"), False)
    assert cr.allowed(PurePosixPath("Default/Network/TransportSecurity"), False)
    assert PREFS["dom.security.https_first"] is True
    # Chrome: HTTPS-First in its balanced mode (the strict one blocks every plain-HTTP site behind an interstitial).
    assert PREFERENCES["https_first_balanced_mode_enabled"] is True and PREFERENCES["https_only_mode_enabled"] is False


async def test_gate_lifecycle_ops_preempt_and_fills_wait() -> None:
    """N-L1: a save or close cancels the page ops that run; an exclusive op that does not preempt (a launch) waits
    for them."""
    from browser_worker.browser import Gate

    gate = Gate()
    loop = asyncio.get_running_loop()
    running = asyncio.Event()

    async def page_op(seconds: float) -> None:
        async with gate.shared():
            running.set()
            await asyncio.sleep(seconds)

    long = asyncio.ensure_future(page_op(30))
    await running.wait()
    t0 = loop.time()
    async with gate.exclusive(preempt=True):
        assert loop.time() - t0 < 1
    with pytest.raises(asyncio.CancelledError):
        await long
    assert long in gate.preempted
    running.clear()
    short = asyncio.ensure_future(page_op(0.3))
    await running.wait()
    t0 = loop.time()
    async with gate.exclusive():
        assert short.done() and not short.cancelled() and loop.time() - t0 >= 0.25


# ---------------------------------------------------------------- the memory watchdog


def test_cgroup_memory_usage(tmp_path: Path) -> None:
    from browser_worker import memory

    v2 = tmp_path / "v2"
    v2.mkdir()
    (v2 / "memory.max").write_text("2147483648\n")
    (v2 / "memory.current").write_text("1500000000\n")
    (v2 / "memory.stat").write_text("anon 900000000\ninactive_file 300000000\nactive_file 5\n")
    assert memory.usage(v2) == (1_200_000_000, 2_147_483_648)
    (v2 / "memory.max").write_text("max\n")
    assert memory.usage(v2) is None  # no limit: nothing to watch
    v1 = tmp_path / "v1" / "memory"
    v1.mkdir(parents=True)
    (v1 / "memory.limit_in_bytes").write_text("1073741824\n")
    (v1 / "memory.usage_in_bytes").write_text("536870912\n")
    (v1 / "memory.stat").write_text("total_inactive_file 36870912\n")
    assert memory.usage(tmp_path / "v1") == (500_000_000, 1_073_741_824)
    (v1 / "memory.limit_in_bytes").write_text("9223372036854771712\n")
    assert memory.usage(tmp_path / "v1") is None
    assert memory.usage(tmp_path / "none") is None


def test_vault_values_stay_masked_across_a_restart() -> None:
    from browser_worker.guard import MASK, Redactor

    r = Redactor()
    old, new = object(), object()
    r.add(old, "Restart!pw9", "https://bank.example", True)
    r.add(old, "seen-1234", "https://bank.example", False, min_len=4, vault=False)
    r.keep_vault()
    assert r.redact("x Restart!pw9", new) == f"x {MASK}" and r.redact("seen-1234", new) == "seen-1234"


# ---------------------------------------------------------------- SR2 round 3: who a trimmed save leaves out


def test_trimming_is_not_the_pages_choice(tmp_path: Path) -> None:
    """R3-L1, the reviewer's probe: a bank's 40-file store next to 1,300 attacker origins of 38 files each, all
    partitioned under the attacker's site. The attacker's group goes as one, the bank's small store stays."""
    root = tmp_path / "profile"
    _firefox_profile(root)
    bank = root / "storage" / "default" / "https+++bank.example" / "idb"
    bank.mkdir(parents=True)
    for i in range(40):
        (bank / f"{i}").write_bytes(b"b" * 64)
    for n in range(1300):
        d = root / "storage" / "default" / f"https+++s{n}.attacker.example^partitionKey=%28https%2Cevil.example%29"
        (d / "cache").mkdir(parents=True)
        for i in range(38):
            (d / "cache" / f"{i}").write_bytes(b"a")
    layout = profiles.FirefoxLayout()
    assert layout.group_of("storage/default/https+++s1.attacker.example^partitionKey=%28https%2Cevil.example%29") == (
        "evil.example",
        True,
    )
    out = tmp_path / "p.tar.zst"
    _, _, files, trimmed = profiles.pack(root, out, layout, tmp_path)
    assert trimmed == ["evil.example"]
    dest = tmp_path / "back"
    assert profiles.unpack(out, dest, layout, tmp_path) == files
    assert len(list((dest / "storage/default/https+++bank.example/idb").iterdir())) == 40


def test_trimming_prefers_what_grew_and_keeps_small_old_stores(tmp_path: Path) -> None:
    """What grew this session goes before what the profile brought in, whatever its size; small stores the profile
    brought in go only last, before a save would be refused (R4-I3)."""
    import os

    root = tmp_path / "profile"
    _firefox_profile(root)
    layout = profiles.FirefoxLayout()

    def store(name: str, kb: int) -> None:
        d = root / "storage" / "default" / name / "idb"
        d.mkdir(parents=True, exist_ok=True)
        (d / "blob").write_bytes(os.urandom(kb << 10))

    store("https+++old.example", 3072)
    baseline = profiles.measure(root, layout)
    store("https+++new.example", 2048)
    out = tmp_path / "g.tar.zst"
    _, _, _, trimmed = profiles.pack(root, out, layout, tmp_path, max_bytes=4 << 20, baseline=baseline)
    assert trimmed == ["new.example"]  # smaller, but it grew this session
    small = tmp_path / "small"
    _firefox_profile(small)
    for n in range(20):
        d = small / "storage" / "default" / f"https+++site{n}.example" / "idb"
        d.mkdir(parents=True)
        (d / "blob").write_bytes(os.urandom(200 << 10))
    _, _, _, trimmed = profiles.pack(
        small, out, layout, tmp_path, max_bytes=1 << 20, baseline=profiles.measure(small, layout)
    )
    assert trimmed and size_ok(out, 1 << 20)  # only small stores it brought in: they go, last
    with pytest.raises(profiles.ProfileTooLarge):
        profiles.pack(small, out, layout, tmp_path, max_bytes=100)  # not even the cookies fit


def size_ok(path: Path, limit: int) -> bool:
    return path.stat().st_size <= limit


def test_a_sessions_new_stores_go_before_an_old_one(tmp_path: Path) -> None:
    """R4-I1, the reviewer's probe: an old 300-file bank store and 260 new first-party stores of 199 files each (each
    small, on a site of its own). Every store that grew goes, the largest growth first, before the bank's."""
    root = tmp_path / "profile"
    _firefox_profile(root)
    bank = root / "storage" / "default" / "https+++bank.example" / "idb"
    bank.mkdir(parents=True)
    for i in range(300):
        (bank / f"{i}").write_bytes(b"b")
    layout = profiles.FirefoxLayout()
    baseline = profiles.measure(root, layout)
    for n in range(260):
        d = root / "storage" / "default" / f"https+++s{n}.example" / "cache"
        d.mkdir(parents=True)
        for i in range(199):
            (d / f"{i}").write_bytes(b"n")
    out = tmp_path / "p.tar.zst"
    _, _, files, trimmed = profiles.pack(root, out, layout, tmp_path, baseline=baseline)
    assert trimmed and all(name.startswith("s") and name.endswith(".example") for name in trimmed), trimmed
    dest = tmp_path / "back"
    assert profiles.unpack(out, dest, layout, tmp_path) == files
    assert len(list((dest / "storage/default/https+++bank.example/idb").iterdir())) == 300

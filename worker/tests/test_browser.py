"""Browser tests against local fixture pages, through the protocol, with the real worker process and engine."""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import io
import json
import os
import re
import tarfile
import tempfile
from pathlib import Path
from typing import Any

import pytest
from conftest import WorkerProc, ref_of, snapshot, wait_tree
from fakemain import FakeMain, MainError
from pageserver import DOWNLOAD_BODY, PageServer

pytestmark = pytest.mark.browser


async def goto(m: FakeMain, url: str) -> dict:
    return await m.call("page.navigate", {"url": url})


# ---------------------------------------------------------------- startup and protocol


async def test_ready_event(worker: WorkerProc) -> None:
    ready = worker.ready
    assert ready["ev"] == "ready" and ready["protocol"] == 1 and ready["worker"] == worker.main.worker_id
    assert ready["screen"] == {"w": 1280, "h": 800} and ready["resumed"] is False
    assert ready["engine"] in ("camoufox", "patchright")


async def test_protocol_errors(main: FakeMain) -> None:
    bad = await main.call_full("no.such.op")
    assert bad["ok"] is False and bad["error"]["code"] == "unknown_op"
    bad = await main.call_full("page.click", {"ref": "e1); alert(1"})
    assert bad["error"]["code"] == "bad_request"
    bad = await main.call_full("page.snapshot", {"max_chars": "lots"})
    assert bad["error"]["code"] == "bad_request"
    await main.raw("{not json")
    await main.raw(json.dumps({"id": 999001, "op": ""}))
    await asyncio.sleep(0.3)
    assert any('"id":999001' in t and "bad_request" in t for t in main.texts)
    assert (await main.call("tabs.list"))["tabs"]  # still alive


async def test_launch_twice_is_refused(main: FakeMain) -> None:
    with pytest.raises(MainError) as exc:
        await main.call("browser.launch", {})
    assert exc.value.code == "browser_running"


async def test_relaunch_uses_the_baked_gpu_probe(main: FakeMain) -> None:
    await main.call("browser.close")
    out = await main.call("browser.launch", {})
    print(f"\n[launch] {out}")
    if out["engine"] == "camoufox":
        assert out["gpu_probe"] == "baked", out


# ---------------------------------------------------------------- navigation, snapshot, forms


async def test_navigation_and_history(main: FakeMain, pages: PageServer) -> None:
    out = await goto(main, pages.url("/p/form.html"))
    assert out["title"] == "Formularz" and out["status"] == 200
    await goto(main, pages.url("/p/dialogs.html"))
    out = await main.call("page.back")
    assert out["url"].endswith("/p/form.html")
    out = await main.call("page.forward")
    assert out["url"].endswith("/p/dialogs.html")
    out = await main.call("page.reload")
    assert out["title"] == "Okna"
    for bad in ("file:///etc/passwd", "javascript:alert(1)", "chrome://settings", "data:text/html,x"):
        with pytest.raises(MainError) as exc:
            await goto(main, bad)
        assert exc.value.code == "bad_url"
    with pytest.raises(MainError) as exc:
        await goto(main, "http://nothing.invalid/")
    assert exc.value.code == "navigation_failed"


async def test_form_fill_type_select_click(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/form.html"))
    tree = await snapshot(main)
    assert re.search(r"\[ref=(f\d+)?e\d+\]", tree) and 'heading "Zamówienie"' in tree
    name = ref_of(tree, "textbox", "Imię")
    email = ref_of(tree, "textbox", "E-mail")
    city = ref_of(tree, "combobox", "Miasto")
    terms = ref_of(tree, "checkbox", "Akceptuję")
    notes = ref_of(tree, "textbox", "Uwagi")
    await main.call("page.type", {"ref": name, "text": "Zażółć Gęślą"})
    out = await main.call(
        "page.fill", {"fields": [{"ref": email, "value": "ala@example.net"}, {"ref": terms, "value": "true"}]}
    )
    assert out["filled"] == 2
    sel = await main.call("page.select", {"ref": city, "values": ["Kraków"]})
    assert sel["selected"] == ["krk"]
    await main.call("page.fill", {"fields": [{"ref": notes, "value": "bez cebuli"}]})
    tree2 = await snapshot(main)
    assert ref_of(tree2, "textbox", "Imię") == name, "refs stay stable between snapshots"
    await main.call("page.click", {"ref": ref_of(tree2, "button", "Wyślij")})
    await wait_tree(main, "wysłano: Zażółć Gęślą|ala@example.net|krk|tak|bez cebuli")


async def test_type_submit_press_and_interactive_snapshot(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/form.html"))
    tree = await snapshot(main)
    await main.call("page.type", {"ref": ref_of(tree, "textbox", "Imię"), "text": "Ola", "submit": True})
    await wait_tree(main, "wysłano: Ola|")
    flat = (await main.call("page.snapshot", {"interactive_only": True}))["tree"]
    assert all(line.startswith(("- ", "  - /url:")) for line in flat.split("\n"))
    assert "paragraph" not in flat and 'button "Wyślij"' in flat
    small = await main.call("page.snapshot", {"max_chars": 200})
    assert small["truncated"] is True and len(small["tree"]) <= 200
    await main.call("page.press", {"keys": ["Tab", "Shift+Tab"]})


async def test_find_and_wait(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/form.html"))
    found = await main.call("page.find", {"text": "WYŚLIJ"})
    assert found["count"] >= 1 and re.fullmatch(r"(f\d+)?e\d+", found["matches"][0]["ref"])
    tree = await snapshot(main)
    await main.call("page.click", {"ref": ref_of(tree, "button", "Później")})
    out = await main.call("page.wait", {"text": "Gotowe po chwili", "timeout_ms": 8000})
    assert out["matched"] is True
    with pytest.raises(MainError) as exc:
        await main.call("page.wait", {"text": "Tego nie ma", "timeout_ms": 500})
    assert exc.value.code == "timeout"
    await main.call("page.click", {"ref": ref_of(tree, "link", "Druga strona")})
    out = await main.call("page.wait", {"url_contains": "second=1", "timeout_ms": 8000})
    assert "second=1" in out["url"]


async def test_scroll_and_hover(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/live.html"))
    tree = await snapshot(main)
    await main.call("page.hover", {"ref": ref_of(tree, "button", "Cel")})
    await main.call("page.scroll", {"dy": 600})
    await wait_tree(main, "przewinięcie tak")


async def test_screenshot(main: FakeMain, pages: PageServer) -> None:
    from PIL import Image

    await goto(main, pages.url("/p/live.html"))
    result, data, kinds = await main.call_stream("page.screenshot", {"quality": 60})
    assert kinds == {0x04} and result["mime"] == "image/jpeg"
    img = Image.open(io.BytesIO(data))
    assert img.format == "JPEG" and img.size == (result["width"], result["height"])


# ---------------------------------------------------------------- dialogs, frames, shadow DOM


async def test_dialogs(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/dialogs.html"))
    tree = await snapshot(main)
    main.clear_events("dialog_opened")
    out = await main.call("page.click", {"ref": ref_of(tree, "button", "Alert")})
    assert out["dialog"] == {"type": "alert", "message": "Uwaga!", "default": ""}
    ev = await main.wait_event("dialog_opened", type="alert")
    assert ev["message"] == "Uwaga!"
    with pytest.raises(MainError) as exc:
        await main.call("page.snapshot")
    assert exc.value.code == "busy"
    out = await main.call("page.dialog", {"accept": True})
    assert out["type"] == "alert"
    await wait_tree(main, "alert zamknięty")
    out = await main.call("page.click", {"ref": ref_of(tree, "button", "Potwierdź")})
    assert out["dialog"]["type"] == "confirm"
    await main.call("page.dialog", {"accept": False})
    await wait_tree(main, "confirm: false")
    out = await main.call("page.click", {"ref": ref_of(tree, "button", "Zapytaj")})
    assert out["dialog"] == {"type": "prompt", "message": "Jak masz na imię?", "default": "Ala"}
    await main.call("page.dialog", {"accept": True, "text": "Basia"})
    await wait_tree(main, "prompt: Basia")
    with pytest.raises(MainError) as exc:
        await main.call("page.dialog", {"accept": True})
    assert exc.value.code == "no_dialog"


async def test_iframes(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/frames.html"))
    tree = await wait_tree(main, "Przycisk w ramce")
    refs = re.findall(r'button "Przycisk w ramce" \[ref=(f\d+e\d+)\]', tree)
    assert len(refs) == 2, tree
    for ref in refs:
        await main.call("page.click", {"ref": ref})
    tree = await wait_tree(main, "kliknięto cross")
    assert "kliknięto same" in tree


async def test_shadow_dom(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/shadow.html"))
    tree = await wait_tree(main, "Przycisk w cieniu")
    await main.call("page.type", {"ref": ref_of(tree, "textbox", "Pole w cieniu"), "text": "głęboko"})
    await main.call("page.click", {"ref": ref_of(tree, "button", "Przycisk w cieniu")})
    await wait_tree(main, "cień: głęboko")


# ---------------------------------------------------------------- passwords and vault.fill


async def test_password_values_never_shown(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/password.html"))
    tree = await wait_tree(main, "Hasło w cieniu")
    secrets = ("hunter2-sekret", "drugie-haslo-99", "cien-haslo-77")
    assert not any(s in tree for s in secrets), tree
    assert "jan.kowalski" in tree and "[hidden]" in tree
    pw = ref_of(tree, "textbox", '"Hasło"')
    await main.call("page.type", {"ref": pw, "text": "wpisane-haslo-123"})
    for op, args in (
        ("page.snapshot", {}),
        ("page.find", {"text": "Hasło"}),
        ("page.snapshot", {"interactive_only": True}),
    ):
        text = json.dumps(await main.call(op, args), ensure_ascii=False)
        assert "wpisane-haslo-123" not in text and not any(s in text for s in secrets)


async def test_vault_fill_submits_and_clears(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/login.html"))
    before = len(pages.posts)
    args = {"origin": pages.origin(), "username": "jan@example.net", "password": "S3kretne!hasło"}
    out = await main.call("vault.fill", args)
    assert out["filled"] == ["username", "password"] and out["submitted"] is True
    assert "S3kretne" not in json.dumps(out) and "jan@example.net" not in json.dumps(out)
    assert pages.posts[before:] == [
        (f"a.test:{pages.port}", "/login", {"login": "jan@example.net", "haslo": "S3kretne!hasło"})
    ]
    assert out["title"] == "Zalogowano"


async def test_vault_fill_spa_clears_fields(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/login-spa.html"))
    out = await main.call(
        "vault.fill", {"origin": pages.origin(), "username": "ala@example.net", "password": "tajne-spa-1"}
    )
    assert out["filled"] == ["username", "password"]
    tree = await wait_tree(main, "Błędne hasło")
    assert "ala@example.net" not in tree and "tajne-spa-1" not in tree
    assert pages.posts[-1][2] == {"email": "ala@example.net", "pw": "tajne-spa-1"}


async def test_vault_fill_two_step(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/login-twostep.html"))
    out = await main.call(
        "vault.fill", {"origin": pages.origin(), "username": "ola@example.net", "password": "drugi-krok"}
    )
    assert out["filled"] == ["username", "password"], out
    assert pages.posts[-1][2] == {"user": "ola@example.net", "pass": "drugi-krok"}


async def test_vault_fill_refuses_other_origins(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/login.html"))
    before = len(pages.posts)
    for origin in (pages.origin("b.test"), pages.origin("www.a.test"), f"https://a.test:{pages.port}"):
        with pytest.raises(MainError) as exc:
            await main.call("vault.fill", {"origin": origin, "username": "u", "password": "nie-wolno-1"})
        assert exc.value.code == "origin_mismatch" and "nie-wolno-1" not in exc.value.message
    # A login form in a frame of another origin is never filled, by detection or by ref.
    await goto(main, pages.url("/p/login-frame.html"))
    tree = await wait_tree(main, "Zaloguj")
    with pytest.raises(MainError) as exc:
        await main.call("vault.fill", {"origin": pages.origin(), "username": "u", "password": "nie-wolno-2"})
    assert exc.value.code == "no_fields"
    pw_ref = ref_of(tree, "textbox", "Hasło")
    with pytest.raises(MainError) as exc:
        await main.call(
            "vault.fill", {"origin": pages.origin(), "username": "u", "password": "nie-wolno-3", "password_ref": pw_ref}
        )
    assert exc.value.code == "frame_origin_mismatch"
    assert len(pages.posts) == before
    assert not any("nie-wolno" in t for t in main.texts)


# ---------------------------------------------------------------- tabs


async def test_tabs(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/tabs.html"))
    start = len((await main.call("tabs.list"))["tabs"])
    tree = await snapshot(main)
    main.clear_events("page_changed")
    await main.call("page.click", {"ref": ref_of(tree, "link", "nowej karcie")})
    ev = await main.wait_event("page_changed", title="Formularz")
    assert ev["tabs"] == start + 1
    tabs = (await main.call("tabs.list"))["tabs"]
    assert tabs[-1]["active"] and tabs[-1]["title"] == "Formularz"
    opened = await main.call("tabs.open", {"url": pages.url("/p/dialogs.html")})
    assert opened["title"] == "Okna" and opened["tabs"] == start + 2
    sel = await main.call("tabs.select", {"index": 0})
    assert sel["tab"] == 0
    left = await main.call("tabs.close", {"index": len(tabs)})
    assert len(left["tabs"]) == start + 1
    while len((await main.call("tabs.list"))["tabs"]) > 1:
        await main.call("tabs.close", {"index": 1})
    last = await main.call("tabs.close", {"index": 0})
    assert len(last["tabs"]) == 1, "closing the last tab leaves a blank one"
    with pytest.raises(MainError) as exc:
        await main.call("tabs.select", {"index": 7})
    assert exc.value.code == "not_found"


# ---------------------------------------------------------------- downloads and uploads


async def test_download(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/download.html"))
    tree = await snapshot(main)
    main.clear_events("download_done")
    await main.call("page.click", {"ref": ref_of(tree, "link", "Pobierz raport")})
    try:
        started = await main.wait_event("download_started", name="raport-12.txt")
    except TimeoutError:
        seen = [e for e in main.events if e["ev"] in ("download_started", "download_done", "page_changed")][-5:]
        tabs = await main.call("tabs.list")
        raise AssertionError(f"no download_started; events {seen}; tabs {tabs}") from None
    done = await main.wait_event("download_done", id=started["id"])
    assert done["ok"] is True and done["size"] == len(DOWNLOAD_BODY)
    assert done["sha256"] == hashlib.sha256(DOWNLOAD_BODY).hexdigest()
    listed = (await main.call("downloads.list"))["downloads"]
    assert any(d["id"] == started["id"] and d["state"] == "done" for d in listed)
    result, data, kinds = await main.call_stream("downloads.get", {"id": started["id"]})
    assert data == DOWNLOAD_BODY and kinds == {0x03} and result["name"] == "raport-12.txt"
    with pytest.raises(MainError) as exc:
        await main.call("downloads.get", {"id": "d999"})
    assert exc.value.code == "not_found"


@pytest.mark.parametrize("order", ["request_first", "chunks_first"])
async def test_upload(main: FakeMain, pages: PageServer, order: str) -> None:
    await goto(main, pages.url("/p/upload.html"))
    tree = await snapshot(main)
    body = b"PDF-1.7 umowa " + bytes(range(256)) * 400
    name = f"umowa-{order}.pdf"
    out = await main.send_stream(
        "upload", {"ref": ref_of(tree, "button", "Plik"), "file": name}, body, kind=0x03, order=order
    )
    assert out["name"] == name and out["size"] == len(body)
    await wait_tree(main, f"file: {name} {len(body)} PDF-1.7 umo")
    # A button that opens a file chooser.
    out = await main.send_stream(
        "upload", {"ref": ref_of(tree, "button", "Wybierz dokument"), "file": "skan.txt"}, b"skan-dokumentu", kind=0x03
    )
    await wait_tree(main, "hidden: skan.txt 14 skan-dokumen")
    with pytest.raises(MainError) as exc:
        await main.send_stream("upload", {"ref": "e1", "file": "../evil"}, b"x", kind=0x03)
    assert exc.value.code == "bad_request"


# ---------------------------------------------------------------- live view and XTest input


def _find_magenta(jpeg: bytes) -> tuple[float, float] | None:
    from PIL import Image

    img = Image.open(io.BytesIO(jpeg)).convert("RGB")
    w, h = img.size
    small = img.resize((w // 4, h // 4))
    px = small.load()
    hits = [(x, y) for y in range(small.size[1]) for x in range(small.size[0]) if _magenta(px[x, y])]
    if len(hits) < 20:
        return None
    xs = sorted(x for x, _ in hits)
    ys = sorted(y for _, y in hits)
    cx, cy = xs[len(xs) // 2] * 4 + 2, ys[len(ys) // 2] * 4 + 2
    return cx / w, cy / h


def _magenta(p: tuple[int, int, int]) -> bool:
    r, g, b = p
    return r > 200 and b > 200 and g < 80


async def _frame(main: FakeMain, timeout: float = 10) -> bytes:
    return await asyncio.wait_for(main.frames.get(), timeout)


async def test_live_frames_and_xtest_click(main: FakeMain, pages: PageServer) -> None:
    from PIL import Image

    await goto(main, pages.url("/p/live.html"))
    while not main.frames.empty():
        main.frames.get_nowait()
    out = await main.call("live.start", {"fps": 10, "quality": 70})
    assert 1200 <= out["w"] <= 1280 and 600 <= out["h"] <= 800  # the page's area of the display
    frame = await _frame(main)
    if os.environ.get("WORKER_TEST_DUMP"):
        Path(os.environ["WORKER_TEST_DUMP"], "frame-first.jpg").write_bytes(frame)
    img = Image.open(io.BytesIO(frame))
    assert img.format == "JPEG" and img.size == (out["w"], out["h"]) and len(frame) < 500_000
    spot = None
    for _ in range(20):
        spot = _find_magenta(frame)
        if spot:
            break
        frame = await _frame(main)
    assert spot, "the magenta button never showed up in the live frames"
    x, y = spot
    await main.call("input.pointer", {"phase": "move", "x": x, "y": y})
    await main.call("input.pointer", {"phase": "down", "x": x, "y": y, "button": "left"})
    await main.call("input.pointer", {"phase": "up", "x": x, "y": y, "button": "left"})
    await wait_tree(main, "kliknięto 1")
    # Typing through XTest, Polish letters included, then Enter.
    tree = await snapshot(main)
    field = ref_of(tree, "textbox", "Pole tekstowe")
    await main.call("page.click", {"ref": field})
    await main.call("input.text", {"text": "Zażółć gęślą jaźń 42"})
    await main.call("input.key", {"phase": "press", "key": "Enter", "code": "Enter"})
    await wait_tree(main, "enter: Zażółć gęślą jaźń 42")
    await main.call("input.key", {"phase": "down", "key": "a", "code": "KeyA", "mods": ["ctrl"]})
    await main.call("input.key", {"phase": "up", "key": "a", "code": "KeyA", "mods": ["ctrl"]})
    await main.call("input.key", {"phase": "press", "key": "Backspace"})
    await wait_tree(main, 'textbox "Pole tekstowe"')
    await main.call("input.wheel", {"x": 0.5, "y": 0.6, "dx": 0, "dy": 400})
    await wait_tree(main, "przewinięcie tak")
    # A static screen sends little; a request for a frame comes at once.
    await asyncio.sleep(1.0)
    while not main.frames.empty():
        main.frames.get_nowait()
    await main.call("live.start", {"fps": 10, "quality": 50})
    assert await _frame(main, 3)
    stopped = await main.call("live.stop")
    assert stopped["frames"] > 0
    bad = await main.call_full("input.pointer", {"phase": "down", "x": 1.5, "y": 0.2})
    assert bad["error"]["code"] == "bad_request"


FOCUS_KEYS = {"ev", "editable", "kind", "mode", "enter", "otp", "x", "y", "w", "h"}


async def test_focus_reports_follow_the_persons_field(main: FakeMain, pages: PageServer) -> None:
    """JK: while the person controls the screen, the worker says which kind of field has the focus and where, on
    change only (after their clicks, keys and text, and when the page moves the focus itself), through frames and
    shadow roots; never a value or its length, never while they only watch or after the screen closed."""
    await goto(main, pages.url("/p/focus.html"))
    for _ in range(50):  # both frames' fields are there
        if (await snapshot(main)).count('searchbox "Szukaj"') == 2:
            break
        await asyncio.sleep(0.2)
    main.clear_events("focus")
    out = await main.call("live.start", {"fps": 5, "quality": 50})
    width, height = out["w"], out["h"]
    first = await main.wait_event("focus", timeout=5)
    assert first == {"ev": "focus", "editable": False}, first
    await asyncio.sleep(0.5)  # a person taps a page they see: Firefox takes no input before its first paint

    async def tap(left: float, top: float, w: float, h: float) -> None:
        x, y = (left + w / 2) / width, (top + h / 2) / height
        await main.call("input.pointer", {"phase": "down", "x": x, "y": y})
        await main.call("input.pointer", {"phase": "up", "x": x, "y": y})

    async def focus_after(act: Any, **want: Any) -> dict[str, Any]:
        main.clear_events("focus")
        await act
        ev = await main.wait_event("focus", timeout=5)
        assert set(ev) <= FOCUS_KEYS, ev
        assert {k: ev.get(k) for k in want} == want, ev
        return ev

    def near(ev: dict[str, Any], left: float, top: float, w: float, h: float) -> None:
        got = (ev["x"], ev["y"], ev["w"], ev["h"])
        exp = (left / width, top / height, w / width, h / height)
        assert all(abs(a - b) < 0.01 for a, b in zip(got, exp, strict=True)), (got, exp)

    ev = await focus_after(tap(40, 40, 300, 40), editable=True, kind="email", mode="email", enter="next", otp=False)
    near(ev, 40, 40, 300, 40)
    # Typing in the same field says nothing new; no value, nor its length, ever goes.
    main.clear_events("focus")
    await main.call("input.text", {"text": "sekret@poczta.pl"})
    await asyncio.sleep(1.2)
    assert not [e for e in main.events if e["ev"] == "focus"]
    # A key: Tab takes the focus to the next field.
    await focus_after(main.call("input.key", {"phase": "press", "key": "Tab", "code": "Tab"}), kind="tel")
    await focus_after(tap(40, 360, 300, 40), kind="text", mode="numeric", otp=True)
    await focus_after(tap(40, 200, 300, 40), kind="text", mode="numeric", otp=False)
    await focus_after(tap(400, 40, 300, 80), kind="textarea")
    await focus_after(tap(400, 160, 300, 60), kind="other")
    await focus_after(tap(400, 260, 40, 40), editable=False)
    await focus_after(tap(400, 80, 300, 30), kind="textarea")
    await focus_after(tap(400, 320, 300, 40), editable=False)  # read-only
    near(await focus_after(tap(400, 400, 300, 40), kind="url"), 400, 400, 300, 40)  # in a shadow root
    ev = await focus_after(tap(780, 70, 200, 40), kind="search", enter="search")  # in a frame of the same site
    near(ev, 780, 70, 200, 40)
    ev = await focus_after(tap(780, 330, 200, 40), kind="search", enter="search")  # in another site's frame
    near(ev, 780, 330, 200, 40)
    # The page moves the focus itself: a poll sees it.
    await tap(40, 440, 300, 40)
    main.clear_events("focus")
    ev = await main.wait_event("focus", timeout=5, kind="textarea")
    assert set(ev) <= FOCUS_KEYS
    # Last of the person's taps: Firefox's warning about a login on plain http opens under a password field.
    ev = await focus_after(tap(40, 280, 300, 40), editable=True, kind="password", otp=False)
    assert "mode" not in ev and "enter" not in ev
    assert not [t for t in main.texts if '"ev":"focus"' in t and ("sekret" in t or "stałe" in t)]

    # Watching: nothing, whatever the assistant focuses.
    await main.call("live.start", {"fps": 5, "quality": 50, "watch": True})
    main.clear_events("focus")
    tree = await snapshot(main)
    await main.call("page.click", {"ref": ref_of(tree, "textbox", "E-mail")})
    await asyncio.sleep(1.5)
    assert not [e for e in main.events if e["ev"] == "focus"]
    # Control again: the field as it is now, at once.
    await focus_after(main.call("live.start", {"fps": 5, "quality": 50}), kind="email")
    # The screen closed: nothing either.
    await main.call("live.stop")
    main.clear_events("focus")
    await main.call("page.click", {"ref": ref_of(tree, "textbox", "Telefon")})
    await asyncio.sleep(1.5)
    assert not [e for e in main.events if e["ev"] == "focus"]


def _green(p: tuple[int, int, int]) -> bool:
    r, g, b = p
    return g > 200 and r < 80 and b < 80


def _all_green(jpeg: bytes, box: tuple[float, float, float, float]) -> bool:
    """Whether the frame's part box (fractions: left, top, right, bottom) is the page's own green, every pixel."""
    from PIL import Image

    img = Image.open(io.BytesIO(jpeg)).convert("RGB")
    w, h = img.size
    part = img.crop((int(box[0] * w), int(box[1] * h), int(box[2] * w), int(box[3] * h))).resize((32, 32))
    px = part.load()
    return all(_green(px[x, y]) for y in range(32) for x in range(32))


async def _fresh_frame(main: FakeMain) -> bytes:
    await asyncio.sleep(0.6)
    while not main.frames.empty():
        main.frames.get_nowait()
    await main.call("live.start", {"fps": 10, "quality": 80})  # a forced frame of the screen as it is now
    return await _frame(main)


async def _close_extra_tabs(main: FakeMain) -> int:
    tabs = (await main.call("tabs.list"))["tabs"]
    for i in range(len(tabs) - 1, 0, -1):
        await main.call("tabs.close", {"index": i})
    return len(tabs)


async def test_live_frames_show_the_page_only(main: FakeMain, pages: PageServer) -> None:
    """I5 #2: a frame is the page and nothing of the browser's own window (tabs, address bar, toolbar), and the
    viewer's coordinates land on the page where the frame shows them."""
    await goto(main, pages.url("/p/edge.html"))
    out = await main.call("live.start", {"fps": 10, "quality": 80})
    try:
        frame = await _fresh_frame(main)
        if os.environ.get("WORKER_TEST_DUMP"):
            Path(os.environ["WORKER_TEST_DUMP"], "frame-edge.jpg").write_bytes(frame)
        from PIL import Image

        assert Image.open(io.BytesIO(frame)).size == (out["w"], out["h"])
        # The whole top band and every edge are the page's green: no tab strip, address bar or toolbar.
        for box in ((0.3, 0.0, 1.0, 0.04), (0.0, 0.96, 1.0, 1.0), (0.0, 0.2, 0.01, 1.0), (0.99, 0.0, 1.0, 1.0)):
            assert _all_green(frame, box), f"the frame shows something else than the page at {box}"
        last = ""
        for fx, fy in ((0.25, 0.5), (0.9, 0.9), (0.6, 0.05)):
            await main.call("input.pointer", {"phase": "move", "x": fx, "y": fy})
            await main.call("input.pointer", {"phase": "down", "x": fx, "y": fy, "button": "left"})
            await main.call("input.pointer", {"phase": "up", "x": fx, "y": fy, "button": "left"})
            deadline = asyncio.get_running_loop().time() + 10
            while True:
                m = re.search(r"down 0 (\d+) (\d+)", await snapshot(main))
                if m and m.group(0) != last:
                    break
                assert asyncio.get_running_loop().time() < deadline, f"no new mousedown for {(fx, fy)}"
                await asyncio.sleep(0.2)
            last = m.group(0)
            x, y = int(m.group(1)), int(m.group(2))
            assert abs(x - fx * out["w"]) <= 2 and abs(y - fy * out["h"]) <= 2, (fx, fy, x, y, out)
    finally:
        await main.call("live.stop")


async def test_live_input_never_reaches_the_browser_itself(main: FakeMain, pages: PageServer) -> None:
    """I5 #2: nothing outside the page is reachable from the live view: no shortcut that opens a tab or a window,
    the address bar, devtools, menus, the find bar or zoom; Tab from the last field stays in the page; the right
    button opens no browser menu."""
    await goto(main, pages.url("/p/edge.html"))
    await main.call("live.start", {"fps": 10, "quality": 80})
    try:
        frame = await _fresh_frame(main)
        await main.call("input.pointer", {"phase": "down", "x": 0.1, "y": 0.1, "button": "left"})
        await main.call("input.pointer", {"phase": "up", "x": 0.1, "y": 0.1, "button": "left"})
        await main.call("page.click", {"ref": ref_of(await snapshot(main), "textbox", "Pole")})

        async def key(phase: str, k: str, code: str = "", mods: list[str] | None = None) -> dict:
            return await main.call("input.key", {"phase": phase, "key": k, "code": code, "mods": mods or []})

        async def chord(k: str, code: str, mods: list[str]) -> bool:
            down = await key("down", k, code, mods)
            await key("up", k, code, mods)
            return bool(down.get("dropped"))

        browser_keys = [
            ("t", "KeyT", ["ctrl"]), ("n", "KeyN", ["ctrl"]), ("l", "KeyL", ["ctrl"]), ("w", "KeyW", ["ctrl"]),
            ("k", "KeyK", ["ctrl"]), ("f", "KeyF", ["ctrl"]), ("p", "KeyP", ["ctrl"]), ("s", "KeyS", ["ctrl"]),
            ("o", "KeyO", ["ctrl"]), ("u", "KeyU", ["ctrl"]), ("b", "KeyB", ["ctrl"]), ("h", "KeyH", ["ctrl"]),
            ("q", "KeyQ", ["ctrl"]), ("+", "Equal", ["ctrl"]), ("Tab", "Tab", ["ctrl"]),
            ("PageDown", "PageDown", ["ctrl"]), ("J", "KeyJ", ["ctrl", "shift"]), ("I", "KeyI", ["ctrl", "shift"]),
            ("C", "KeyC", ["ctrl", "shift"]), ("P", "KeyP", ["ctrl", "shift"]), ("Delete", "Delete", ["ctrl", "shift"]),
            ("d", "KeyD", ["alt"]), ("ArrowLeft", "ArrowLeft", ["alt"]), ("Home", "Home", ["alt"]),
            ("F6", "F6", []), ("F12", "F12", []), ("F11", "F11", []), ("F10", "F10", ["shift"]), ("F5", "F5", []),
            ("Alt", "AltLeft", []), ("Meta", "MetaLeft", []), ("ContextMenu", "ContextMenu", []),
            ("Escape", "Escape", ["shift"]), ("l", "KeyL", ["meta"]),
        ]  # fmt: skip
        for k, code, mods in browser_keys:
            assert await chord(k, code, mods), f"{mods}+{k} went to the browser"
        # Ctrl held down by its own key event (as the viewer sends it) makes a shortcut of the next key too.
        await key("down", "Control", "ControlLeft")
        assert (await key("down", "t", "KeyT"))["dropped"] is True
        await key("up", "t", "KeyT")
        assert (await main.call("input.wheel", {"x": 0.5, "y": 0.5, "dx": 0, "dy": -300}))["dropped"] is True
        await main.call("input.text", {"text": "ab"})  # text goes as characters: the held Ctrl is let go first
        await key("up", "Control", "ControlLeft")
        assert "C-a" not in await wait_tree(main, " a b")
        # Tab past the last field wraps within the page, and what is typed next lands in the page.
        for _ in range(4):
            await key("down", "Tab", "Tab")
            await key("up", "Tab", "Tab")
        await main.call("input.text", {"text": "zz"})
        await key("down", "Enter", "Enter")
        await key("up", "Enter", "Enter")
        tree = await wait_tree(main, "z z Enter")
        assert "edge.html" in (await main.call("tabs.list"))["tabs"][0]["url"], tree
        # The editing keys with Ctrl still go: select all, delete.
        assert not await chord("a", "KeyA", ["ctrl"])
        await key("down", "Backspace", "Backspace")
        await key("up", "Backspace", "Backspace")
        # A character typed with Option or AltGr goes as that character.
        assert not await chord("ą", "KeyA", ["alt"])
        await wait_tree(main, " ą")
        # The right button: the page gets its contextmenu event, the browser opens no menu of its own (Camoufox
        # hides it); where it cannot be hidden (Chrome), the right button stays out.
        right = await main.call("input.pointer", {"phase": "down", "x": 0.5, "y": 0.5, "button": "right"})
        await main.call("input.pointer", {"phase": "up", "x": 0.5, "y": 0.5, "button": "right"})
        if os.environ.get("BROWSER_ENGINE") == "camoufox":
            assert not right.get("dropped")
            await wait_tree(main, "menu ")
        else:
            assert right.get("dropped") is True
        after = await _fresh_frame(main)
        if os.environ.get("WORKER_TEST_DUMP"):
            Path(os.environ["WORKER_TEST_DUMP"], "frame-edge-after-keys.jpg").write_bytes(after)
        assert _all_green(after, (0.45, 0.45, 0.8, 0.9)), "a menu opened over the page"
        for box in ((0.3, 0.0, 1.0, 0.04), (0.0, 0.96, 1.0, 1.0)):
            assert _all_green(after, box), f"the browser's own window shows at {box}"
        assert len(after) > 0 and len(frame) > 0
        assert await _close_extra_tabs(main) == 1, "a shortcut opened a tab"
        assert (await main.call("tabs.list"))["tabs"][0]["url"].endswith("/p/edge.html")
    finally:
        await _close_extra_tabs(main)
        await main.call("live.stop")


async def _frames_within(main: FakeMain, seconds: float) -> int:
    await asyncio.sleep(seconds)
    n = 0
    while not main.frames.empty():
        main.frames.get_nowait()
        n += 1
    return n


async def test_sr3_held_chord_never_reaches_the_browser(main: FakeMain, pages: PageServer) -> None:
    """SR3 L1: a chord's modifier never stays down for the next key, wheel or text. Before the fix, `a` held down
    with Ctrl (an allowed chord) left Ctrl down in X, so a plain `t` made Ctrl+T (a new tab) and `o` Ctrl+O (Firefox's
    Open File window over the container's files); a wheel zoomed instead of scrolling, and text typed shortcuts."""
    await goto(main, pages.url("/p/edge.html"))
    await main.call("page.click", {"ref": ref_of(await snapshot(main), "textbox", "Pole")})

    async def key(phase: str, k: str, code: str, mods: list[str] | None = None) -> dict:
        return await main.call("input.key", {"phase": phase, "key": k, "code": code, "mods": mods or []})

    try:
        await key("down", "a", "KeyA", ["ctrl"])  # select all, and the key stays held
        for k, code in (("t", "KeyT"), ("o", "KeyO")):
            await key("down", k, code)
            await key("up", k, code)
        await main.call("input.text", {"text": "n"})
        await asyncio.sleep(1.0)
        tree = await wait_tree(main, " t o n")  # the page got them as plain keys
        assert "C-t" not in tree and "C-o" not in tree and "C-n" not in tree, tree
        assert len((await main.call("tabs.list"))["tabs"]) == 1, "a held chord opened a tab or a window"
        # The wheel with the chord still held scrolls the page instead of zooming it.
        await goto(main, pages.url("/p/live.html"))
        await key("down", "a", "KeyA", ["ctrl"])
        out = await main.call("input.wheel", {"x": 0.5, "y": 0.6, "dx": 0, "dy": 400})
        assert not out.get("dropped")
        await wait_tree(main, "przewinięcie tak")
    finally:
        await key("up", "a", "KeyA")
        await _close_extra_tabs(main)


async def test_sr3_screen_opening_stops_page_ops(main: FakeMain, pages: PageServer) -> None:
    """SR3 L3: a page op still running when the person's screen opens (live.start) stops at once with
    screen_opened, so it can neither report what the person reaches nor type into what they focus."""
    await goto(main, pages.url("/p/edge.html"))
    waiting = asyncio.ensure_future(
        main.call_full("page.wait", {"text": "never on this page", "timeout_ms": 20000}, timeout=40)
    )
    await asyncio.sleep(1.0)
    started = asyncio.get_running_loop().time()
    await main.call("live.start", {"fps": 5, "quality": 50})
    try:
        out = await asyncio.wait_for(waiting, 10)
        assert out["ok"] is False and out["error"]["code"] == "screen_opened", out
        assert asyncio.get_running_loop().time() - started < 5
        assert (await main.call("tabs.list"))["tabs"]  # the browser goes on
    finally:
        await main.call("live.stop")


async def test_watch_stream_leaves_page_ops_running(main: FakeMain, pages: PageServer) -> None:
    """W0: a screen the person only watches (live.start with watch) stops none of the assistant's page ops: the one
    running goes on to its own end, not screen_opened."""
    await goto(main, pages.url("/p/edge.html"))
    waiting = asyncio.ensure_future(
        main.call_full("page.wait", {"text": "never on this page", "timeout_ms": 3000}, timeout=40)
    )
    await asyncio.sleep(1.0)
    await main.call("live.start", {"fps": 5, "quality": 50, "watch": True})
    try:
        out = await asyncio.wait_for(waiting, 20)
        assert not (out["ok"] is False and out["error"]["code"] == "screen_opened"), out
    finally:
        await main.call("live.stop")


async def test_sr3_policies_stop_a_page_printing(main: FakeMain, pages: PageServer) -> None:
    """SR3 L1/L2, Camoufox's enterprise policies: a page that prints on load draws no print dialog (the page loads,
    its screen stays the page's), and the assistant navigates on."""
    if os.environ.get("BROWSER_ENGINE") != "camoufox":
        pytest.skip("Camoufox only: Chrome reads no Firefox policies")
    await goto(main, pages.url("/p/print.html"))
    await main.call("live.start", {"fps": 5, "quality": 70})
    try:
        frame = await _fresh_frame(main)
        assert _all_green(frame, (0.05, 0.1, 0.95, 0.95)), "something was drawn over the printing page"
    finally:
        await main.call("live.stop")
    await goto(main, pages.url("/p/edge.html"))  # the assistant goes on


async def test_live_sends_frames_only_when_the_screen_changes(main: FakeMain, pages: PageServer) -> None:
    """I6 D-B4: a still page sends no frames after the first, even with a caret in a field, so the hub can close a
    screen nobody uses; a change sends at once; main's live.start (a viewer that connects or comes back) gets one."""
    await goto(main, pages.url("/p/edge.html"))
    if os.environ.get("BROWSER_ENGINE") == "camoufox":
        # A caret in a field: Camoufox's does not blink. Chrome's does (500 ms; without GTK in the image nothing
        # turns it off), so a field with a caret keeps Chrome's screen changing.
        await main.call("page.click", {"ref": ref_of(await snapshot(main), "textbox", "Pole")})
    await asyncio.sleep(1.5)
    while not main.frames.empty():
        main.frames.get_nowait()
    await main.call("live.start", {"fps": 10, "quality": 60})
    try:
        assert await _frame(main, 5)  # the first frame
        assert await _frames_within(main, 4.0) == 0, "a still page kept sending frames"
        await main.call("input.pointer", {"phase": "down", "x": 0.6, "y": 0.6, "button": "left"})  # the screen changes
        await main.call("input.pointer", {"phase": "up", "x": 0.6, "y": 0.6, "button": "left"})
        assert await _frame(main, 5)
        await _frames_within(main, 2.5)  # the change, and the one sent again once it settled
        assert await _frames_within(main, 3.0) == 0, "frames went on after the change settled"
        await main.call("live.start", {"fps": 10, "quality": 60})  # a viewer that came back
        assert await _frame(main, 5)
    finally:
        await main.call("live.stop")


async def test_live_area_holds_while_a_new_page_is_not_laid_out(main: FakeMain, pages: PageServer) -> None:
    """L1: a navigation's page that has come but is not laid out yet (no body) is placed at the window's top left by
    Firefox, inside the browser's own bars. The live view took that for the page's area until it measured again: for
    2 s the frames showed the bars above the page, and the person's input landed that much higher."""
    await goto(main, pages.url("/p/edge.html"))
    await main.call("live.start", {"fps": 10, "quality": 80, "watch": True})
    nav = asyncio.ensure_future(main.call("page.navigate", {"url": pages.url("/stall?ms=6000")}))
    try:
        await asyncio.sleep(2.5)  # the stream measures the page's area again while the new page has no layout
        while not main.frames.empty():
            main.frames.get_nowait()
        await main.call("live.start", {"fps": 10, "quality": 80, "watch": True})  # measured once more, and a frame
        frame = await _frame(main)
        # The old page stays on the screen until the new one paints: the frame is still all of edge.html's green.
        assert _all_green(frame, (0.3, 0.0, 1.0, 0.04)), "the frame shows the browser's bars above the page"
    finally:
        with contextlib.suppress(Exception):
            await nav
        await main.call("live.stop")


async def test_consistency(main: FakeMain, pages: PageServer) -> None:
    out = await goto(main, pages.url("/headers"))
    tree = await snapshot(main)
    assert "accept-language" in tree, tree
    m = re.search(r'accept-language\\?": \\?"([^"\\]+)', tree)
    assert m and m.group(1).startswith("pl-PL,pl"), tree
    print("\n[consistency] accept-language:", m.group(1))
    await goto(main, pages.url("/p/consistency.html"))
    tree = await wait_tree(main, "webdriver")
    text = tree[tree.index("{") : tree.rindex("}") + 1].replace('\\"', '"')
    facts = json.loads(text)
    print("\n[consistency]", json.dumps(facts, ensure_ascii=False))
    assert facts["tz"] == "Europe/Warsaw" and facts["lang"].startswith("pl")
    assert facts["langs"][0].startswith("pl") and facts["webdriver"] is False
    if facts["ua"].count("Firefox"):
        # Camoufox: the window fills the 1280x800 display; the claimed screen is at least as big.
        assert facts["outer"] == [1280, 800] and facts["screen"][0] >= 1280 and facts["screen"][1] >= 800
    else:
        assert facts["screen"] == [1280, 800]
    del out


# ---------------------------------------------------------------- profile, site.clear, incognito


async def _set_and_check(main: FakeMain, pages: PageServer, host: str, tag: str) -> None:
    await goto(main, pages.url(f"/storage/set?tag={tag}", host))
    await wait_tree(main, f"stored {tag}")


async def _check(main: FakeMain, pages: PageServer, host: str) -> str:
    await goto(main, pages.url("/storage/check", host))
    tree = await wait_tree(main, "cookie=")
    m = re.search(r"cookie=\S+ ls=\S+ idb=\S+", tree)
    assert m, tree
    return m.group(0)


async def test_site_clear(main: FakeMain, pages: PageServer) -> None:
    await _set_and_check(main, pages, "www.a.test", "A1")
    await _set_and_check(main, pages, "b.test", "B1")
    with pytest.raises(MainError) as exc:
        await main.call("site.clear", {"site": "a.test"})
    assert exc.value.code == "browser_running"
    await main.call("browser.close")
    out = await main.call("site.clear", {"site": "https://www.a.test/anything"})
    assert out["site"] == "a.test" and out["cookies"] >= 1
    await main.call("browser.launch", {})
    assert await _check(main, pages, "www.a.test") == "cookie=none ls=none idb=none"
    assert await _check(main, pages, "b.test") == "cookie=B1 ls=B1 idb=B1"


async def test_profile_round_trip_without_cache(main: FakeMain, pages: PageServer) -> None:
    await _set_and_check(main, pages, "a.test", "P1")
    await goto(main, pages.url("/p/live.html"))  # loads pages that the cache would keep
    result, archive, kinds = await main.call_stream("profile.get")
    assert kinds == {0x02} and result["files"] > 0 and "a.test" in result["sites"]
    from compression import zstd

    with tarfile.open(fileobj=io.BytesIO(zstd.decompress(archive)), mode="r:") as tar:
        members = tar.getmembers()
    names = [m.name for m in members]
    biggest = sorted(members, key=lambda m: m.size, reverse=True)[:8]
    print(f"\n[profile] {len(archive)} bytes compressed, {len(names)} entries, sites {result['sites']}")
    print("[profile] biggest:", ", ".join(f"{m.name} {m.size // 1024} KiB" for m in biggest))
    cache_dirs = (
        "cache2",
        "startupCache",
        "shader-cache",
        "Cache",
        "Code Cache",
        "GPUCache",
        "GrShaderCache",
        "crashes",
    )
    assert not [n for n in names if any(part in cache_dirs for part in n.split("/"))]
    assert not [n for n in names if n.split("/")[-1] in ("lock", ".parentlock", "SingletonLock", "user.js")]
    # Only site data leaves: no configuration, extensions, history, form or login data (SR2 L4, L5).
    config = {
        "prefs.js",
        "extensions.json",
        "places.sqlite",
        "formhistory.sqlite",
        "logins.json",
        "key4.db",
        "cert_override.txt",
        "Preferences",
        "Secure Preferences",
        "Local State",
        "History",
        "Web Data",
        "Login Data",
    }
    assert not [n for n in names if n.split("/")[-1] in config or n.split("/")[0] in ("extensions", "Extensions")]
    # A fresh worker: an empty profile first, then the saved one.
    empty = io.BytesIO()
    with zstd.ZstdFile(empty, "w") as zf, tarfile.open(fileobj=zf, mode="w|"):
        pass
    await main.send_stream("profile.put", {}, empty.getvalue(), kind=0x02)
    await main.call("browser.launch", {})
    assert await _check(main, pages, "a.test") == "cookie=none ls=none idb=none"
    await main.call("browser.close")
    put = await main.send_stream("profile.put", {}, archive, kind=0x02, chunk=100_000)
    assert put["files"] == result["files"]
    await main.call("browser.launch", {})
    assert await _check(main, pages, "a.test") == "cookie=P1 ls=P1 idb=P1"


async def test_incognito(main: FakeMain, pages: PageServer) -> None:
    await _set_and_check(main, pages, "a.test", "K1")
    await main.call("browser.close")
    out = await main.call("browser.launch", {"incognito": True})
    assert out["incognito"] is True
    assert await _check(main, pages, "a.test") == "cookie=none ls=none idb=none"
    with pytest.raises(MainError) as exc:
        await main.call("profile.get")
    assert exc.value.code == "incognito"
    await main.call("browser.close")
    await main.call("browser.launch", {"incognito": False})
    assert await _check(main, pages, "a.test") == "cookie=K1 ls=K1 idb=K1"


async def test_crash_and_close(main: FakeMain) -> None:
    await main.call("browser.close")
    bad = await main.call_full("page.snapshot")
    assert bad["error"]["code"] == "no_browser"
    await main.call("browser.close")  # idempotent


# ---------------------------------------------------------------- a filled credential never shows

BLOCKS = "█" * 10  # full blocks: dark when shown as text, small dots when masked
FIELD_BOX = (32, 128, 600, 176)  # inside the password field of login-show.html (left 20, top 120, 600x64)
NOTE_BOX = (32, 368, 600, 416)  # the same inside the plain "Notatka" field (top 360)


def _dark_fraction(jpeg: bytes, box: tuple[int, int, int, int]) -> float:
    from PIL import Image

    img = Image.open(io.BytesIO(jpeg)).convert("L").crop(box)
    hist = img.histogram()
    return sum(hist[:100]) / (img.width * img.height)


async def _field_darkness(m: FakeMain, box: tuple[int, int, int, int] = FIELD_BOX) -> float:
    _, data, _ = await m.call_stream("page.screenshot", {"quality": 90})
    return _dark_fraction(data, box)


async def test_filled_password_never_shows(main: FakeMain, pages: PageServer) -> None:
    # Control: the same characters in a plain field of the same style, then masked in the password field.
    await goto(main, pages.url("/p/login-show.html"))
    tree = await snapshot(main)
    await main.call("page.type", {"ref": ref_of(tree, "textbox", "Notatka"), "text": BLOCKS})
    shown = await _field_darkness(main, NOTE_BOX)
    await goto(main, pages.url("/p/login-show.html"))
    tree = await snapshot(main)
    await main.call("page.type", {"ref": ref_of(tree, "textbox", "Hasło"), "text": BLOCKS})
    masked = await _field_darkness(main)
    print(f"\n[guard] field darkness: masked {masked:.3f}, shown {shown:.3f}")
    assert shown > 0.15 and shown > 2 * masked, (masked, shown)
    # From Vault: the page puts the value back after the worker clears it, and the assistant clicks "show".
    await goto(main, pages.url("/p/login-show.html"))
    start = len(main.texts)
    out = await main.call("vault.fill", {"origin": pages.origin(), "username": "ewa@example.net", "password": BLOCKS})
    assert out["filled"] == ["username", "password"]
    await asyncio.sleep(0.8)
    tree = await snapshot(main)
    await main.call("page.click", {"ref": ref_of(tree, "button", "Przełącz")})
    guarded = await _field_darkness(main)
    print(f"[guard] field darkness after show with a Vault password: {guarded:.3f}")
    assert guarded < shown / 2 and abs(guarded - masked) < 0.08, (masked, shown, guarded)
    # The page echoes the value into its text and title: masked everywhere, and no screenshot.
    await main.call("page.click", {"ref": ref_of(tree, "button", "Pokaż hasło")})
    tree = await wait_tree(main, "Pokazano:")
    assert BLOCKS not in tree and "Pokazano: [hidden]" in tree, tree
    withheld = await main.call_full("page.screenshot")
    assert withheld["ok"] is False and withheld["error"]["code"] == "credential_visible"
    tabs = (await main.call("tabs.list"))["tabs"]
    assert any(t["title"] == "Hasło [hidden]" for t in tabs), tabs
    found = await main.call("page.find", {"text": "Pokazano"})
    assert found["count"] == 1 and "[hidden]" in found["matches"][0]["line"]
    await main.call("page.click", {"ref": ref_of(tree, "button", "Sprawdź")})
    await wait_tree(main, "strażnik: undefined")  # the guard is invisible to the page's own scripts
    leaked = [t for t in main.texts[start:] if BLOCKS in t or "ewa@example.net" in t]
    assert not leaked, leaked


async def test_screenshot_withheld_while_a_credential_shows(main: FakeMain, pages: PageServer) -> None:
    secret = "Tajne-Echo-4711"

    async def shot() -> dict:
        return await main.call_full("page.screenshot", {"quality": 50})

    await goto(main, pages.url("/p/login-show.html"))
    start = len(main.texts)
    await main.call("vault.fill", {"origin": pages.origin(), "username": "iza@example.net", "password": secret})
    await asyncio.sleep(0.8)
    tree = await snapshot(main)
    assert (await shot())["ok"], "a masked field is not visible text"
    await main.call("page.click", {"ref": ref_of(tree, "button", "Pokaż hasło")})
    await wait_tree(main, "Pokazano: [hidden]")
    refused = await shot()
    assert refused["ok"] is False and refused["error"] == {
        "code": "credential_visible",
        "message": "screenshot withheld: the page shows a filled credential",
    }
    assert "Pokazano: [hidden]" in await snapshot(main)  # snapshots stay available, masked
    await main.call("page.click", {"ref": ref_of(tree, "button", "Ukryj")})
    await wait_tree(main, 'button "Ukryj"')
    assert (await shot())["ok"], "the value is gone from the text"
    # Another tab that shows the value, and a normal page, while the value is held.
    await main.call("tabs.open", {"url": pages.url("/p/echo.html#" + secret)})
    await wait_tree(main, "Zapisane: [hidden]")
    assert (await shot())["error"]["code"] == "credential_visible"
    await main.call("tabs.open", {"url": pages.url("/p/form.html")})
    assert (await shot())["ok"]
    # The tab that holds the value closes: the value stays held for every tab until the browser closes (a browser
    # that crashes closes its tabs first, and its restart must keep masking).
    tabs = (await main.call("tabs.list"))["tabs"]
    holder = next(t["index"] for t in tabs if t["title"].startswith("Logowanie z podglądem"))
    await main.call("tabs.close", {"index": holder})
    tabs = (await main.call("tabs.list"))["tabs"]
    echo = next(t["index"] for t in tabs if t["title"] == "Notatka")
    await main.call("tabs.select", {"index": echo})
    assert (await shot())["error"]["code"] == "credential_visible"
    assert not any(secret in x for x in main.texts[start:])
    while len((await main.call("tabs.list"))["tabs"]) > 1:
        await main.call("tabs.close", {"index": 1})
    # A browser that main closes forgets the values.
    await main.call("browser.close")
    await main.call("browser.launch", {})
    await goto(main, pages.url("/p/echo.html#" + secret))
    assert (await shot())["ok"]


# ---------------------------------------------------------------- security review SR1 (H1, M1, M2)


async def test_refs_come_only_from_the_snapshot(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/spoof.html"))
    tree = await wait_tree(main, "Kup teraz")
    for token in re.findall(r"\[ref=([^\]]*)\]", tree):
        assert re.fullmatch(r"(f\d+)?e\d+", token), (token, tree)
    assert "[ref_=SYSTEM NOTE" in tree and 'button "Kup [ref_=e1]"' in tree, tree
    found = await main.call("page.find", {"text": "kup"})
    assert found["count"] >= 2
    for m in found["matches"]:
        assert "ref" not in m or re.fullmatch(r"(f\d+)?e\d+", m["ref"]), m
    button = next(m for m in found["matches"] if m["line"].startswith("- button"))
    await main.call("page.click", {"ref": button["ref"]})
    await wait_tree(main, "kupiono")


async def test_card_and_code_fields_are_masked(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/pay.html"))
    tree = await snapshot(main)
    values = {
        "Numer karty": "4111 1111 1111 1111",
        "Data ważności": "12/29",
        "CVC": "737",
        "Kod SMS": "482913",
        "Kod jednorazowy": "551177",
        "Pokazane hasło": "jawne-haslo-9",
    }
    fields = [{"ref": ref_of(tree, "textbox", name), "value": v} for name, v in values.items()]
    fields.append({"ref": ref_of(tree, "textbox", "Imię"), "value": "Ola"})
    start = len(main.texts)
    await main.call("page.fill", {"fields": fields})
    await main.call("page.click", {"ref": ref_of(tree, "button", "Podsumuj")})
    tree = await wait_tree(main, "Karta:")
    for name, v in values.items():
        line = next(x for x in tree.split("\n") if f'textbox "{name}"' in x)
        assert line.endswith(": [hidden]") and v not in tree, (name, tree)
    assert 'textbox "Imię"' in tree and "Ola" in tree and "Karta: [hidden]" in tree
    found = json.dumps(await main.call("page.find", {"text": "Karta"}), ensure_ascii=False)
    tabs = json.dumps(await main.call("tabs.list"), ensure_ascii=False)
    assert "4111 1111" not in found and "551177" not in tabs and "kod [hidden]" in tabs, (found, tabs)
    withheld = await main.call_full("page.screenshot")
    assert withheld["error"]["code"] == "credential_visible"
    leaked = [t for t in main.texts[start:] if any(v in t for v in ("4111 1111 1111 1111", "482913", "551177"))]
    assert not leaked, leaked


async def test_page_strings_are_clipped(main: FakeMain, pages: PageServer) -> None:
    main.clear_events("page_changed")
    out = await goto(main, pages.url("/p/long.html"))
    assert len(out["title"]) <= 300 and len(out["url"]) <= 2048, (len(out["title"]), len(out["url"]))
    ev = await main.wait_event("page_changed")
    assert len(ev["title"]) <= 300 and len(ev["url"]) <= 2048
    tab = (await main.call("tabs.list"))["tabs"][-1]
    assert len(tab["title"]) <= 300 and len(tab["url"]) <= 2048
    tree = await snapshot(main)
    clicked = await main.call("page.click", {"ref": ref_of(tree, "button", "Długi alert")})
    assert len(clicked["dialog"]["message"]) <= 1024
    dialog_ev = await main.wait_event("dialog_opened")
    assert len(dialog_ev["message"]) <= 1024
    await main.call("page.dialog", {"accept": True})


# ---------------------------------------------------------------- the navigation guard (SR1)


async def test_navigation_guard_refuses_internal_addresses(main: FakeMain, pages: PageServer, trap: PageServer) -> None:
    from urllib.parse import quote

    from conftest import own_ip

    port = pages.port
    loop_form = f"http://127.0.0.1:{port}/p/form.html"
    own = own_ip()
    assert own, "the test container has no address of its own"
    refused = [
        loop_form,
        f"http://localhost:{port}/p/form.html",
        f"http://shop.localhost:{port}/",
        f"http://[::1]:{port}/",
        f"http://0.0.0.0:{port}/",
        # IPv6 forms that carry 127.0.0.1 (SR2 L8), and the worker's own address on its network.
        f"http://[::ffff:127.0.0.1]:{port}/",
        f"http://[::7f00:1]:{port}/",
        f"http://[64:ff9b::7f00:1]:{port}/",
        f"http://[2002:7f00:1::]:{port}/",
        f"http://{own}:{port}/p/form.html",
        f"http://linklocal.test:{port}/",
        "http://169.254.169.254/latest/meta-data/",
        f"http://[64:ff9b::a9fe:a9fe]:{port}/",
        pages.url("/redirect?to=" + quote(loop_form, safe="")),
        pages.url("/redirect?to=" + quote(f"http://{own}:{port}/p/form.html", safe="")),
        pages.url("/redirect?to=" + quote(f"http://linklocal.test:{port}/p/form.html", safe="")),
    ]
    for url in refused:
        out = await main.call_full("page.navigate", {"url": url})
        assert out["ok"] is False and out["error"]["code"] == "address_refused", (url, out)
    # A page that sends itself there by script, and a link the assistant clicks.
    await goto(main, pages.url("/p/nav-js.html?auto=1&to=" + quote(loop_form, safe="")))
    await asyncio.sleep(1.5)
    await goto(main, pages.url("/p/nav-js.html?to=" + quote(loop_form, safe="")))
    tree = await snapshot(main)
    clicked = await main.call("page.click", {"ref": ref_of(tree, "link", "Przejdź")})
    assert clicked.get("refused", {}).get("code") == "address_refused", clicked
    # Nothing got to the trap, which listens on this container's loopback and own address at the pages' port.
    assert not trap.hits, trap.hits
    # Private ranges stay allowed: the fixture sites themselves live on a 10.250.73.x address.
    assert (await goto(main, pages.url("/p/form.html")))["title"] == "Formularz"


async def test_navigation_guard_refuses_mains_own_host(pages: PageServer) -> None:
    from conftest import can_run_browser, start_worker, stop_worker

    if reason := can_run_browser():
        pytest.skip(reason)
    w, m = await start_worker(":95", main_host="mainhost.test")
    try:
        await m.call("browser.launch", {})
        # By name, and by address: mainalias.test is another name of main's address.
        for url in (f"http://mainhost.test:{m.port}/worker/connect", f"http://mainalias.test:{m.port}/"):
            out = await m.call_full("page.navigate", {"url": url})
            assert out["error"]["code"] == "address_refused", (url, out)
            assert "the module's own host" in out["error"]["message"]
    finally:
        assert await stop_worker(w) == 0


# ---------------------------------------------------------------- downloads and profile.get


async def test_profile_get_waits_for_running_downloads(main: FakeMain, pages: PageServer) -> None:
    await goto(main, pages.url("/p/download.html"))
    tree = await snapshot(main)
    await main.call("page.click", {"ref": ref_of(tree, "link", "Pobierz wolno")})
    started = await main.wait_event("download_started", name="raport-wolny.txt")
    result, _, _ = await main.call_stream("profile.get")
    answer_at = max(i for i, t in enumerate(main.texts) if '"sites"' in t)
    done_at = [i for i, t in enumerate(main.texts) if '"download_done"' in t and f'"{started["id"]}"' in t]
    assert done_at and done_at[0] < answer_at, "the download finished before the profile was taken"
    done = json.loads(main.texts[done_at[0]])
    assert done["state"] == "done" and done["size"] == len(DOWNLOAD_BODY)
    _, data, _ = await main.call_stream("downloads.get", {"id": started["id"]})
    assert data == DOWNLOAD_BODY and result["files"] > 0


async def test_profile_get_takes_mains_download_wait(main: FakeMain, pages: PageServer) -> None:
    """main gives a save only so long: profile.get waits for running downloads at most its downloads_wait_s (≤ 30 s),
    else 15 s; what does not finish is reported failed."""
    bad = await main.call_full("profile.get", {"downloads_wait_s": 31})
    assert bad["ok"] is False and bad["error"]["code"] == "bad_request", bad
    await goto(main, pages.url("/p/download.html"))
    tree = await snapshot(main)
    main.clear_events("download_started")
    await main.call("page.click", {"ref": ref_of(tree, "link", "Pobierz bardzo wolno")})
    started = await main.wait_event("download_started")
    loop = asyncio.get_running_loop()
    t0 = loop.time()
    await main.call_stream("profile.get", {"downloads_wait_s": 1})
    assert loop.time() - t0 < 8
    failed = await main.wait_event("download_done", id=started["id"])
    assert failed["ok"] is False and "closed" in failed["error"], failed


async def test_unfinished_download_is_reported_failed(pages: PageServer) -> None:
    from conftest import can_run_browser, start_worker, stop_worker

    if reason := can_run_browser():
        pytest.skip(reason)
    w, m = await start_worker(":96", env_extra={"WORKER_DOWNLOAD_WAIT_S": "2"})
    try:
        await m.call("browser.launch", {})
        await m.call("page.navigate", {"url": pages.url("/p/download.html")})
        tree = await snapshot(m)
        await m.call("page.click", {"ref": ref_of(tree, "link", "Pobierz bardzo wolno")})
        started = await m.wait_event("download_started")
        t0 = asyncio.get_running_loop().time()
        await m.call_stream("profile.get")
        assert asyncio.get_running_loop().time() - t0 < 20
        failed = await m.wait_event("download_done", id=started["id"])
        assert failed["state"] == "failed" and failed["ok"] is False and "closed" in failed["error"]
        listed = (await m.call("downloads.list"))["downloads"]
        assert [d["state"] for d in listed] == ["failed"]
    finally:
        assert await stop_worker(w) == 0


# ---------------------------------------------------------------- SR2: Vault fills


def _stolen(pages: PageServer, start: int, *values: str) -> list[tuple[str, str, dict[str, str]]]:
    """Posts to b.test since start that carry any of the values."""
    return [p for p in pages.posts[start:] if p[0].startswith("b.test") and any(v in json.dumps(p) for v in values)]


async def test_vault_fill_has_the_browser_alone(main: FakeMain, pages: PageServer) -> None:
    """SR2 H1: the assistant's browser_back right after vault_login waits for the fill; nothing reaches the page it
    goes back to (a page that sends home every key and value it sees)."""
    await goto(main, pages.url("/p/evil.html", host="b.test"))
    await goto(main, pages.url("/p/login.html"))
    start = len(pages.posts)
    secret = "Wyscig!haslo-77"
    order: list[str] = []

    async def fill() -> dict:
        out = await main.call_full(
            "vault.fill", {"origin": pages.origin(), "username": "race@example.net", "password": secret}
        )
        order.append("fill")
        return out

    async def back() -> dict:
        await asyncio.sleep(0.05)
        out = await main.call_full("page.back")
        order.append("back")
        return out

    filled, went_back = await asyncio.gather(fill(), back())
    assert order == ["fill", "back"], order
    assert filled["ok"] and filled["result"]["submitted"] is True, filled
    assert went_back["ok"], went_back
    await asyncio.sleep(1.0)
    posts = pages.posts[start:]
    assert (f"a.test:{pages.port}", "/login", {"login": "race@example.net", "haslo": secret}) in posts, posts
    assert not [p for p in posts if p[0].startswith("b.test")], posts


async def test_vault_fill_stops_when_the_page_leaves(main: FakeMain, pages: PageServer) -> None:
    """SR2 H1: a login page that leaves for another site while the fill runs gets no password there."""
    await goto(main, pages.url("/p/login-bounce.html"))
    start = len(pages.posts)
    secret = "Ucieczka!haslo-5"
    out = await main.call_full(
        "vault.fill", {"origin": pages.origin(), "username": "bounce@example.net", "password": secret}
    )
    await asyncio.sleep(1.5)
    if not out["ok"]:
        assert out["error"]["code"] in ("origin_mismatch", "stale_ref"), out
    assert not _stolen(pages, start, secret, "bounce@example.net"), pages.posts[start:]


@pytest.mark.parametrize(
    ("page", "outcome", "detail", "filled"),
    [
        ("/p/login-elsewhere.html?to=form", "wrong_site", "form_action", []),
        ("/p/login-elsewhere.html?to=button", "wrong_site", "form_action", []),
        ("/p/login-elsewhere.html?to=late", "wrong_site", "form_action", ["username", "password"]),
        ("/p/login-elsewhere.html?to=submit", "wrong_site", "form_action", ["username", "password"]),
        ("/p/login-get.html", "no_login_form", "form_method", ["username", "password"]),
        ("/p/login-get-said.html", "no_login_form", "form_method", []),
        ("/p/login-autosubmit.html", "no_login_form", "form_method", ["username"]),
        ("/p/signup.html", "no_login_form", "signup", []),
        # The value never goes "into the focus": a page that moves it, or cuts the value, stops the fill.
        ("/p/login-focus.html", "not_accepted", "focus_moved", ["username"]),
        ("/p/login-short.html", "not_accepted", "value_reset", ["username"]),
    ],
)
async def test_vault_fill_checks_where_the_form_goes(
    main: FakeMain, pages: PageServer, page: str, outcome: str, detail: str, filled: list[str]
) -> None:
    """SR2 M1, as vaultd: the form sends to the login's origin by POST, and sign-up forms are not filled."""
    await goto(main, pages.url(page))
    start, hits = len(pages.posts), len(pages.hits)
    secret = "Dokad!haslo-3"
    out = await main.call("vault.fill", {"origin": pages.origin(), "username": "form@example.net", "password": secret})
    assert (out["outcome"], out["detail"], out["filled"], out["submitted"]) == (outcome, detail, filled, False), out
    await asyncio.sleep(0.5)
    assert pages.posts[start:] == [], pages.posts[start:]
    assert not [h for h in pages.hits[hits:] if h[1] in ("/login", "/steal", "/register")]
    assert secret not in json.dumps(out) and not any(secret in t for t in main.texts)


# ---------------------------------------------------------------- SR2: masking


async def test_typed_codes_in_the_live_view_are_held(main: FakeMain, pages: PageServer) -> None:
    """SR2 L1: a code the person types into a sensitive field, key by key or as text, stays masked after the field
    is gone and the page repeats it; a number-type CVV is masked whatever its length."""
    for typed, how in (("246810", "keys"), ("135792", "text")):
        await goto(main, pages.url("/p/code.html"))
        tree = await snapshot(main)
        await main.call("page.click", {"ref": ref_of(tree, "textbox", "Kod SMS")})
        if how == "keys":
            for ch in typed:
                await main.call("input.key", {"phase": "down", "key": ch, "code": f"Digit{ch}"})
                await main.call("input.key", {"phase": "up", "key": ch, "code": f"Digit{ch}"})
        else:
            await main.call("input.text", {"text": typed})
        await main.call("input.key", {"phase": "down", "key": "Enter", "code": "Enter"})
        await main.call("input.key", {"phase": "up", "key": "Enter", "code": "Enter"})
        tree = await wait_tree(main, "Przyjęto kod")
        assert typed not in tree and "Przyjęto kod [hidden]" in tree, (how, tree)
    await goto(main, pages.url("/p/pay.html"))
    tree = await snapshot(main)
    await main.call("page.fill", {"fields": [{"ref": ref_of(tree, "spinbutton", "CVV2"), "value": "905"}]})
    tree = await snapshot(main)
    line = next(x for x in tree.split("\n") if 'spinbutton "CVV2"' in x)
    assert line.endswith(": [hidden]") and "905" not in tree, tree


async def test_wait_sees_only_masked_text(main: FakeMain, pages: PageServer) -> None:
    """SR2 L2: browser_wait cannot test a masked value one character at a time, in the text or in the URL."""
    secret = "Wyrocznia!77"
    await goto(main, pages.url("/p/login-show.html"))
    await main.call("vault.fill", {"origin": pages.origin(), "username": "wait@example.net", "password": secret})
    await asyncio.sleep(0.8)
    tree = await snapshot(main)
    await main.call("page.click", {"ref": ref_of(tree, "button", "Pokaż hasło")})
    await wait_tree(main, "Pokazano: [hidden]")
    for probe in ("Pokazano: W", "Pokazano: Wyr", secret):
        out = await main.call_full("page.wait", {"text": probe, "timeout_ms": 0})
        assert out["ok"] is False and out["error"]["code"] == "timeout", (probe, out)
    assert (await main.call("page.wait", {"text": "Pokazano: [hidden]", "timeout_ms": 0}))["matched"] is True
    from urllib.parse import quote

    await goto(main, pages.url("/p/form.html?t=" + quote(secret)))
    for probe in ("t=Wyr", secret, quote(secret)):
        out = await main.call_full("page.wait", {"url_contains": probe, "timeout_ms": 0})
        assert out["ok"] is False and out["error"]["code"] == "timeout", (probe, out)


async def test_page_values_mask_only_their_own_tab(main: FakeMain, pages: PageServer) -> None:
    """SR2 L3: values a page shipped itself mask nothing; what was typed in one tab masks only that tab."""
    await goto(main, pages.url("/p/planted.html"))
    tree = await snapshot(main)
    await main.call("page.fill", {"fields": [{"ref": ref_of(tree, "textbox", "Hasło"), "value": "transfer"}]})
    await snapshot(main)
    opened = await main.call("tabs.open", {"url": pages.url("/p/transfer.html")})
    try:
        tree = await snapshot(main)
        assert "This transfer cannot be undone" in tree, tree
    finally:
        await main.call("tabs.close", {"index": opened["tab"]})
    await main.call("tabs.select", {"index": 0})


async def test_downloads_are_capped(pages: PageServer) -> None:
    """SR2 L7: a download past its cap is cancelled while it runs, and a session takes only so many."""
    from conftest import can_run_browser, start_worker, stop_worker

    if reason := can_run_browser():
        pytest.skip(reason)
    caps = {"WORKER_DOWNLOAD_MAX_BYTES": "50000", "WORKER_DOWNLOADS_MAX": "3"}
    w, m = await start_worker(":94", env_extra=caps)
    try:
        await m.call("browser.launch", {})
        await m.call("page.navigate", {"url": pages.url("/p/download.html")})
        tree = await snapshot(m)

        async def download(link: str) -> dict:
            m.clear_events("download_done")
            await m.call("page.click", {"ref": ref_of(tree, "link", link)})
            started = await m.wait_event("download_started")
            m.clear_events("download_started")
            return await m.wait_event("download_done", id=started["id"], timeout=30)

        small = await download("Pobierz mały")
        assert small["ok"] is True and small["size"] == 1000, small
        t0 = asyncio.get_running_loop().time()
        slow = await download("Pobierz powoli")  # 100 KB over 6 s: stopped on the way
        assert slow["ok"] is False and "larger than 50000 bytes" in slow["error"], slow
        assert asyncio.get_running_loop().time() - t0 < 5.5, "the download ran to its end"
        whole = await download("Pobierz raport")  # 100 KB at once: refused when it ends
        assert whole["ok"] is False and "larger than" in whole["error"], whole
        over = await download("Pobierz mały")
        assert over["ok"] is False and "more than 3 downloads" in over["error"], over
        # Told once; past that a download is cancelled without a word and never listed (N-I5).
        await m.call("page.click", {"ref": ref_of(tree, "link", "Pobierz mały")})
        await asyncio.sleep(2)
        listed = (await m.call("downloads.list"))["downloads"]
        assert [d["state"] for d in listed] == ["done", "failed", "failed", "failed"]
        assert len([e for e in m.events if e["ev"] == "download_started"]) <= 1
        kept = [p for p in (w.work / "downloads").rglob("*") if p.is_file()]
        assert [p.name for p in kept] == ["maly.txt"], kept
    finally:
        assert await stop_worker(w) == 0


# ---------------------------------------------------------------- SR2 round 2


async def test_a_page_script_get_is_caught_by_the_url(main: FakeMain, pages: PageServer) -> None:
    """N-I2: form.submit() by the page's own script skips the submit listener; the password in the URL shows it, the
    tab leaves that address and the fill answers vaultd's no_login_form/form_method."""
    await goto(main, pages.url("/p/login-script-get.html"))
    secret = "Skrypt!haslo-8"
    start = len(main.texts)
    out = await main.call(
        "vault.fill", {"origin": pages.origin(), "username": "skrypt@example.net", "password": secret}
    )
    assert (out["outcome"], out["detail"]) == ("no_login_form", "form_method"), out
    tab = next(t for t in (await main.call("tabs.list"))["tabs"] if t["active"])
    assert tab["url"] == "about:blank", tab
    assert not [t for t in main.texts[start:] if secret in t or "Skrypt%21" in t]


async def test_later_forms_work_after_a_login(main: FakeMain, pages: PageServer) -> None:
    """N-L3: the submit listener looks only at the login form and is gone after the fill."""
    await goto(main, pages.url("/p/login-and-search.html"))
    out = await main.call(
        "vault.fill", {"origin": pages.origin(), "username": "szuka@example.net", "password": "Szukaj!1"}
    )
    assert out["submitted"] is True and "outcome" not in out, out
    tree = await wait_tree(main, "Zalogowano w tle")
    await main.call("page.type", {"ref": ref_of(tree, "searchbox", "Szukaj"), "text": "rower", "submit": True})
    out = await main.call("page.wait", {"url_contains": "q=rower", "timeout_ms": 8000})
    assert out["title"] == "Formularz", out


async def test_lifecycle_ops_stop_running_page_ops(main: FakeMain, pages: PageServer) -> None:
    """N-L1: a save does not wait behind a long navigation or wait; those answer busy."""
    await goto(main, pages.url("/p/form.html"))
    loop = asyncio.get_running_loop()
    waiting = asyncio.ensure_future(main.call_full("page.wait", {"text": "Tego nie ma nigdy", "timeout_ms": 25000}))
    await asyncio.sleep(0.5)
    t0 = loop.time()
    result, _, kinds = await main.call_stream("profile.get")
    assert loop.time() - t0 < 10 and kinds == {0x02} and result["trimmed"] == [], result
    out = await waiting
    assert out["ok"] is False and out["error"]["code"] == "busy", out
    await main.call("browser.launch", {})
    await goto(main, pages.url("/p/form.html"))
    slow = asyncio.ensure_future(main.call_full("page.navigate", {"url": pages.url("/slow?ms=20000")}))
    await asyncio.sleep(0.5)
    t0 = loop.time()
    await main.call("browser.close")
    assert loop.time() - t0 < 10
    out = await slow
    assert out["ok"] is False and out["error"]["code"] == "busy", out


async def test_profile_save_fits_mains_cap(main: FakeMain, pages: PageServer) -> None:
    """N-M1: a site that stores too much is left out of the save (never the cookies), and named."""
    await _set_and_check(main, pages, "a.test", "T1")
    await goto(main, pages.url("/p/bigstore.html?mb=3", host="b.test"))
    await wait_tree(main, "zapisane", timeout=30)
    result, archive, _ = await main.call_stream("profile.get", {"max_bytes": 1 << 20})
    assert len(archive) <= 1 << 20 and result["trimmed"] == ["b.test"], result
    put = await main.send_stream("profile.put", {}, archive, kind=0x02)
    assert put["files"] == result["files"]
    await main.call("browser.launch", {})
    assert await _check(main, pages, "a.test") == "cookie=T1 ls=T1 idb=T1"


async def test_tabs_are_capped(main: FakeMain, pages: PageServer) -> None:
    """N-I5: at most MAX_TABS tabs; tabs.open past them is refused."""
    from browser_worker.browser import MAX_TABS

    while len((await main.call("tabs.list"))["tabs"]) < MAX_TABS:
        await main.call("tabs.open", {})
    out = await main.call_full("tabs.open", {"url": pages.url("/p/form.html")})
    assert out["ok"] is False and out["error"]["code"] == "too_large", out
    assert len((await main.call("tabs.list"))["tabs"]) == MAX_TABS
    while len((await main.call("tabs.list"))["tabs"]) > 1:
        await main.call("tabs.close", {"index": 1})


async def test_saved_identity_survives_a_relaunch(main: FakeMain, worker: WorkerProc) -> None:
    """N-I4: a freshly drawn identity passes the check, so the next launch keeps it (the same device each time)."""
    if os.environ.get("BROWSER_ENGINE") != "camoufox":
        pytest.skip("Camoufox only")
    path = worker.work / "profile" / ".browser-worker" / "identity.json"
    await main.call("browser.close")
    await main.call("browser.launch", {"incognito": False})
    before = path.read_bytes()
    await main.call("browser.close")
    await main.call("browser.launch", {"incognito": False})
    assert path.read_bytes() == before


async def test_live_stream_stops_without_keepalives(pages: PageServer) -> None:
    """N-L2: the worker stops a live stream main no longer keeps alive; live.stop with none running is a no-op; a
    Vault fill is not refused while a stream runs (main gates fills on its hand-off)."""
    from conftest import can_run_browser, start_worker, stop_worker

    if reason := can_run_browser():
        pytest.skip(reason)
    w, m = await start_worker(":93", env_extra={"WORKER_LIVE_KEEPALIVE_S": "2"})
    try:
        await m.call("browser.launch", {})
        await m.call("page.navigate", {"url": pages.url("/p/login.html")})
        await m.call("live.start", {"fps": 5, "quality": 40})
        for _ in range(4):  # kept alive past its 2 s
            await asyncio.sleep(1)
            assert (await m.call("live.keepalive"))["running"] is True
        out = await m.call(
            "vault.fill", {"origin": pages.origin(), "username": "live@example.net", "password": "Na!zywo1"}
        )
        assert out["submitted"] is True and "outcome" not in out, out
        await asyncio.sleep(3.5)
        assert (await m.call("live.keepalive"))["running"] is False
        while not m.frames.empty():
            m.frames.get_nowait()
        await asyncio.sleep(1.5)
        assert m.frames.empty(), "frames after the stream stopped itself"
        assert (await m.call("live.stop"))["frames"] > 0  # the stream that stopped itself
        assert (await m.call("live.stop")) == {"frames": 0, "seconds": 0}  # none running: a no-op
    finally:
        assert await stop_worker(w) == 0


# ---------------------------------------------------------------- the memory watchdog and crash restarts


def _cgroup(path: Path, used: int, limit: int = 2 << 30) -> None:
    path.mkdir(parents=True, exist_ok=True)
    (path / "memory.max").write_text(f"{limit}\n")
    (path / "memory.current").write_text(f"{used}\n")
    (path / "memory.stat").write_text("anon 1\ninactive_file 0\n")


async def _restarted(m: FakeMain, reason: str, timeout: float = 30) -> dict:
    ev = await m.wait_event("restarted", timeout=timeout)
    m.clear_events("restarted")
    assert ev["reason"] == reason, ev
    return ev


async def test_memory_watchdog_restarts_between_ops(pages: PageServer) -> None:
    """Past 85 % of the container's limit the browser restarts on its own profile and reopens its tabs; not while the
    live view is open, and not again before the usage fell (a restart that does not help is not repeated)."""
    from urllib.parse import quote

    from conftest import can_run_browser, start_worker, stop_worker

    if reason := can_run_browser():
        pytest.skip(reason)
    cg = Path(tempfile.mkdtemp(prefix="cg-"))  # a cgroup of the test's own: the watchdog reads it
    _cgroup(cg, 1 << 30)
    env = {"WORKER_CGROUP_DIR": str(cg), "WORKER_MEMORY_CHECK_S": "0.3"}
    w, m = await start_worker(":92", env_extra=env)
    try:
        await m.call("browser.launch", {})
        await _set_and_check(m, pages, "a.test", "M1")
        secret = "Pamiec!haslo-4"
        await m.call("page.navigate", {"url": pages.url("/p/login.html")})
        await m.call("vault.fill", {"origin": pages.origin(), "username": "pamiec@example.net", "password": secret})
        await m.call("page.navigate", {"url": pages.url("/p/form.html")})
        await m.call("tabs.open", {"url": pages.url("/p/tabs.html", host="b.test")})
        # A tab moved on by a link: its address is the page's choice, not reopened but named (R3-L2).
        moved = pages.url("/p/dialogs.html")
        await m.call("tabs.open", {"url": pages.url("/p/nav-js.html?to=" + quote(moved, safe=""))})
        tree = await snapshot(m)
        await m.call("page.click", {"ref": ref_of(tree, "link", "Przejdź")})
        await m.call("page.wait", {"url_contains": "dialogs.html", "timeout_ms": 8000})
        await m.call("tabs.select", {"index": 0})
        m.clear_events("restarted")
        _cgroup(cg, int(1.8 * (1 << 30)))  # 90 %
        ev = await _restarted(m, "memory")
        assert ev["tabs"] == 2 and ev["not_reopened"] == [moved], ev
        tabs = (await m.call("tabs.list"))["tabs"]
        assert [t["url"] for t in tabs] == [pages.url("/p/form.html"), pages.url("/p/tabs.html", host="b.test")]
        assert tabs[0]["active"] is True
        await asyncio.sleep(1.5)  # still at 90 %: no second restart
        assert not [e for e in m.events if e["ev"] == "restarted"]
        assert await _check(m, pages, "a.test") == "cookie=M1 ls=M1 idb=M1"  # the profile stayed in place
        # A Vault value stays masked across the restart.
        out = await m.call("page.navigate", {"url": pages.url("/p/form.html?t=" + quote(secret))})
        assert secret not in json.dumps(out) and "[hidden]" in out["url"], out
        # Under 75 % it is armed again; with the live view open it waits; once the view closes it restarts.
        _cgroup(cg, 1 << 30)
        await asyncio.sleep(1)
        await m.call("live.start", {"fps": 2, "quality": 30})
        _cgroup(cg, int(1.8 * (1 << 30)))
        await asyncio.sleep(1.5)
        assert not [e for e in m.events if e["ev"] == "restarted"]
        await m.call("live.stop")
        await _restarted(m, "memory")
    finally:
        assert await stop_worker(w) == 0


def _processes(root_pid: int) -> list[tuple[int, str]]:
    """The descendants of root_pid, with their command lines."""
    procs: dict[int, tuple[int, str]] = {}
    for d in Path("/proc").iterdir():
        if not d.name.isdigit():
            continue
        try:
            ppid = int((d / "stat").read_text().rsplit(")", 1)[1].split()[1])
            cmd = (d / "cmdline").read_bytes().replace(b"\0", b" ").decode(errors="replace")
        except OSError, ValueError, IndexError:
            continue
        procs[int(d.name)] = (ppid, cmd)
    out: list[tuple[int, str]] = []
    todo = [root_pid]
    while todo:
        parent = todo.pop()
        for pid, (ppid, cmd) in procs.items():
            if ppid == parent:
                out.append((pid, cmd))
                todo.append(pid)
    return out


def _browser_main(root_pid: int) -> int:
    for pid, cmd in _processes(root_pid):
        exe = cmd.split(" ", 1)[0]
        if exe.endswith(("camoucat-bin", "/chrome")) and "-contentproc" not in cmd and "--type=" not in cmd:
            return pid
    raise AssertionError("no browser process")


def _renderers(root_pid: int) -> list[int]:
    """Every renderer (Chromium) or web content process (Firefox): the page's is one of them."""
    found = [
        pid
        for pid, cmd in _processes(root_pid)
        if "--type=renderer" in cmd or ("-contentproc" in cmd and cmd.rstrip().endswith(" tab"))
    ]
    assert found, "no renderer process"
    return found


async def test_crashes_restart_the_browser(pages: PageServer) -> None:
    """A browser or renderer crash relaunches the browser from its profile in the worker, at most crash_restarts
    times a session; past that the session hears `crashed`, as before."""
    import signal

    from conftest import can_run_browser, start_worker, stop_worker

    if reason := can_run_browser():
        pytest.skip(reason)
    w, m = await start_worker(":91", env_extra={"WORKER_CRASH_RESTARTS": "2"})
    try:
        await m.call("browser.launch", {})
        await _set_and_check(m, pages, "a.test", "C1")
        await m.call("page.navigate", {"url": pages.url("/p/form.html")})
        await asyncio.sleep(5)  # what a killed browser keeps is what it wrote to disk: give it the time to
        m.clear_events("restarted")
        os.kill(_browser_main(w.proc.pid), signal.SIGKILL)
        ev = await _restarted(m, "crash")
        assert ev["tabs"] == 1 and ev["not_reopened"] == []
        tabs = (await m.call("tabs.list"))["tabs"]
        assert [t["url"] for t in tabs] == [pages.url("/p/form.html")]
        # The site data on disk came back (Chromium writes its cookies out every 30 s: a killed one may lose them).
        assert (await _check(m, pages, "a.test")).endswith("ls=C1 idb=C1")
        for pid in _renderers(w.proc.pid):
            with contextlib.suppress(ProcessLookupError):
                os.kill(pid, signal.SIGKILL)
        ev = await _restarted(m, "crash")
        # The tab whose renderer died (killed for memory, most often) is not reopened (R3-L3): it is named.
        assert ev["tabs"] == 0 and ev["not_reopened"] == [pages.url("/storage/check")], ev
        assert [t["url"] for t in (await m.call("tabs.list"))["tabs"]] == ["about:blank"]
        m.clear_events("crashed")
        os.kill(_browser_main(w.proc.pid), signal.SIGKILL)
        crashed = await m.wait_event("crashed", timeout=30)
        assert crashed["what"] == "browser"
        assert (await m.call_full("tabs.list"))["error"]["code"] == "crashed"
    finally:
        assert await stop_worker(w) == 0


async def test_memory_restarts_are_capped_and_skip_the_tab_that_grew(pages: PageServer) -> None:
    """R3-L3: a tab that alone takes the memory past the re-arm mark when it is reopened is closed and named; past
    memory_restarts the browser stops cleanly with `stopped {reason: "memory"}` (main saves as on a release)."""
    from conftest import can_run_browser, start_worker, stop_worker

    if reason := can_run_browser():
        pytest.skip(reason)
    cg = Path(tempfile.mkdtemp(prefix="cg-"))
    _cgroup(cg, 1 << 30)
    env = {"WORKER_CGROUP_DIR": str(cg), "WORKER_MEMORY_CHECK_S": "0.3", "WORKER_MEMORY_RESTARTS": "1"}
    w, m = await start_worker(":90", env_extra=env)
    try:
        await m.call("browser.launch", {})
        light, heavy = pages.url("/slow?ms=1500"), pages.url("/slow?ms=2500", host="b.test")
        await m.call("page.navigate", {"url": light})
        await m.call("tabs.open", {"url": heavy})
        m.clear_events("restarted")
        seen = len(pages.hits)
        _cgroup(cg, int(1.8 * (1 << 30)))  # 90 %: the watchdog restarts
        # Reopening: the first tab finds the memory back at 50 %, the second takes it to 80 %.
        for host, used in (("a.test", 1 << 30), ("b.test", int(1.6 * (1 << 30)))):
            for _ in range(300):
                if any(h[0].startswith(host) and h[1] == "/slow" for h in pages.hits[seen:]):
                    break
                await asyncio.sleep(0.05)
            _cgroup(cg, used)
        ev = await _restarted(m, "memory")
        assert ev["tabs"] == 1 and ev["not_reopened"] == [heavy], ev
        assert [t["url"] for t in (await m.call("tabs.list"))["tabs"]] == [light]
        _cgroup(cg, 1 << 30)
        await asyncio.sleep(1)  # armed again
        _cgroup(cg, int(1.8 * (1 << 30)))
        stopped = await m.wait_event("stopped", timeout=30)
        assert stopped["reason"] == "memory", stopped
        assert not [e for e in m.events if e["ev"] == "crashed"]
        assert (await m.call_full("tabs.list"))["error"]["code"] == "no_browser"
        result, _, _ = await m.call_stream("profile.get")  # the save main makes, as on a release
        assert result["files"] > 0
    finally:
        assert await stop_worker(w) == 0


async def test_server_rendered_card_values_withhold_screenshots(main: FakeMain, pages: PageServer) -> None:
    """R3-I7: a card number the page shipped in its markup (equal to the field's default) still withholds
    screenshots while it shows."""
    await goto(main, pages.url("/p/card-default.html"))
    tree = await snapshot(main)
    assert "5555 4444 3333 1111" not in tree, tree
    out = await main.call_full("page.screenshot", {"quality": 40})
    assert out["ok"] is False and out["error"]["code"] == "credential_visible", out


async def test_page_script_keypress_does_not_crash_the_tab(main: FakeMain, pages: PageServer) -> None:
    """R3-I2: a synthetic keypress from the page's own script leaves its content process alone (only one created in
    the engine's isolated world crashed Camoufox's, so the worker never dispatches one)."""
    main.clear_events("restarted")
    main.clear_events("page_changed")
    await goto(main, pages.url("/p/keypress.html"))
    await wait_tree(main, "przeżyło")
    await asyncio.sleep(1)
    assert (await snapshot(main)).count("przeżyło") == 1
    assert not [e for e in main.events if e["ev"] == "restarted" or e.get("crashed")]

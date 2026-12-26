"""The fill engine's operations (engine.*): Paseo's seven browser calls on the worker's own tabs, through the protocol,
with the real worker process and engine, on local fixture pages."""

from __future__ import annotations

import asyncio
import base64
import contextlib
import json
import re
import time
from typing import Any

import pytest
from conftest import ref_of, snapshot
from fakemain import FakeMain, MainError
from pageserver import CHECK_PASSWORD, PageServer

pytestmark = pytest.mark.browser

# vaultd's parser of a snapshot's element lines (internal/vaultd/backend/paseo/paseo.go, lineRe).
LINE_RE = re.compile(r'^\s*- ([a-z]+)(?: ("(?:[^"\\]|\\.)*"))? \[(?:[^\]]* )?ref=(@?[A-Za-z0-9_-]{1,32})\]$')
BROWSER_ID_RE = re.compile(r"^\d{13,}-[0-9a-f]+$")
LOGIN = "bella@example.com"


def elements(snap: str) -> list[tuple[str, str, str]]:
    out = []
    for line in snap.split("\n"):
        m = LINE_RE.match(line)
        if m:
            out.append((m[1], json.loads(m[2]) if m[2] else "", m[3]))
    return out


def ref_named(snap: str, name: str, role: str = "") -> str:
    for r, n, ref in elements(snap):
        if n == name and (not role or r == role):
            return ref
    raise AssertionError(f"no element {name!r} in:\n{snap}")


async def engine_error(m: FakeMain, op: str, args: dict[str, Any]) -> str:
    with pytest.raises(MainError) as exc:
        await m.call(op, args)
    return exc.value.code


async def open_tab(m: FakeMain, url: str, until: str = "") -> str:
    out = await m.call("engine.new_tab", {"url": url})
    bid = out["browserId"]
    assert BROWSER_ID_RE.match(bid), out
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        snap = await m.call("engine.snapshot", {"browserId": bid})
        if snap["url"].startswith(url.split("?", 1)[0]) and (not until or until in snap["snapshot"]):
            return bid
        await asyncio.sleep(0.2)
    raise AssertionError(f"{url} never loaded")


async def evaluate(m: FakeMain, bid: str, fn: str, ref: str | None = None) -> Any:
    args = {"browserId": bid, "function": fn}
    if ref:
        args["ref"] = ref
    out = await m.call("engine.evaluate", args)
    assert out["command"] == "evaluate" and out["truncated"] is False
    return json.loads(out["resultJson"])


async def close_all_but_one(m: FakeMain) -> None:
    tabs = (await m.call("engine.tabs"))["tabs"]
    for t in tabs[1:]:
        await m.call("engine.close_tab", {"browserId": t["browserId"]})


async def test_tabs_new_list_close(main: FakeMain, pages: PageServer) -> None:
    await close_all_but_one(main)
    url = pages.url("/p/engine-login.html")
    bid = await open_tab(main, url, "Sign in")
    tabs = (await main.call("engine.tabs"))["tabs"]
    mine = [t for t in tabs if t["browserId"] == bid]
    assert mine and mine[0]["url"] == url and mine[0]["title"] == "Engine login" and mine[0]["isActive"] is True
    # The id stays the tab's: a second listing names it the same.
    assert bid in [t["browserId"] for t in (await main.call("engine.tabs"))["tabs"]]
    assert (await main.call("engine.close_tab", {"browserId": bid}))["browserId"] == bid
    assert bid not in [t["browserId"] for t in (await main.call("engine.tabs"))["tabs"]]
    assert await engine_error(main, "engine.close_tab", {"browserId": bid}) == "browser_tab_not_found"
    assert await engine_error(main, "engine.snapshot", {"browserId": bid}) == "browser_tab_not_found"
    assert await engine_error(main, "engine.new_tab", {"url": "file:///etc/passwd"}) == "browser_invalid_argument"


async def test_snapshot_has_paseos_format(main: FakeMain, pages: PageServer) -> None:
    bid = await open_tab(main, pages.url("/p/engine-login.html"), "Sign in")
    snap = await main.call("engine.snapshot", {"browserId": bid})
    assert snap["format"] == "aria-yaml" and snap["title"] == "Engine login" and snap["truncated"] is False
    text = snap["snapshot"]
    assert text.startswith('- document "Engine login"'), text
    els = elements(text)
    assert ("textbox", "E-mail", "@e1") in els and ("textbox", "Password", "@e2") in els, text
    assert any(r == "button" and n == "Sign in" for r, n, _ in els), text
    assert '- heading "Sign in" [level=1]' in text
    await main.call("engine.close_tab", {"browserId": bid})


async def test_evaluate_with_and_without_a_ref(main: FakeMain, pages: PageServer) -> None:
    bid = await open_tab(main, pages.url("/p/engine-login.html"), "Sign in")
    snap = (await main.call("engine.snapshot", {"browserId": bid}))["snapshot"]
    email = ref_named(snap, "E-mail")
    assert await evaluate(main, bid, "(el) => [el.name, el.type]", email) == ["email", "email"]
    assert await evaluate(main, bid, "() => document.title") == "Engine login"
    assert await evaluate(main, bid, "async () => { await new Promise((r) => setTimeout(r, 50)); return 7; }") == 7
    # A value with no JSON form answers null; a thrown error answers browser_unknown_error with its message.
    assert await evaluate(main, bid, "() => undefined") is None
    with pytest.raises(MainError) as exc:
        await main.call("engine.evaluate", {"browserId": bid, "function": "() => { throw new Error('nope'); }"})
    assert exc.value.code == "browser_unknown_error" and "nope" in exc.value.message
    # A ref the last snapshot did not give, or one of a document that is gone, is stale.
    assert await engine_error(main, "engine.evaluate", {"browserId": bid, "function": "(e) => 1", "ref": "@e99"}) == (
        "browser_stale_ref"
    )
    await main.call("engine.reload", {"browserId": bid})
    assert await engine_error(main, "engine.evaluate", {"browserId": bid, "function": "(e) => 1", "ref": email}) == (
        "browser_stale_ref"
    )
    await main.call("engine.close_tab", {"browserId": bid})


async def test_refs_stay_out_of_the_pages_reach(main: FakeMain, pages: PageServer) -> None:
    """The snapshot's ref table lives in the engine's isolated world; a page function runs in the page's own world,
    as in Paseo (it sees the page's globals, and its events reach the page)."""
    bid = await open_tab(main, pages.url("/p/engine-login.html"), "Sign in")
    snap = (await main.call("engine.snapshot", {"browserId": bid}))["snapshot"]
    await evaluate(main, bid, "() => { window.__slot = 'kept'; document.dispatchEvent(new Event('engine-probe')); }")
    assert await evaluate(main, bid, "() => document.getElementById('seen').textContent") == "page sees undefined"
    assert await evaluate(main, bid, "() => [window.__slot, window.pageGlobal]") == ["kept", "page"]
    # The element of a ref reaches the function without a trace in the page.
    email = ref_named(snap, "E-mail")
    assert await evaluate(main, bid, "(el) => el.getAttributeNames().join(',')", email) == "name,type,autocomplete"
    with pytest.raises(MainError):
        await main.call("engine.evaluate", {"browserId": bid, "function": "(el) => { syntax error", "ref": email})
    names = "() => Array.from(document.querySelectorAll('input')).map((e) => e.getAttributeNames().join(','))"
    assert await evaluate(main, bid, names) == ["name,type,autocomplete", "name,type,autocomplete"]
    await main.call("engine.close_tab", {"browserId": bid})


# A page function as vaultd's fill function works: a drop input first in the body, a change listener that reads the
# uploaded file, pastes the values with the native setter and paste-like events (a Meta+v chord without a character)
# and sends the form; its state in a slot a later function reads. (vaultd's drop file is AES-GCM ciphertext that the
# function decrypts with WebCrypto, which pages have in secure contexts only: the fixture sites are plain http.)
ARM = """(el) => {
  const doc = el.ownerDocument; const win = doc.defaultView;
  const inp = doc.createElement('input'); inp.type = 'file'; inp.setAttribute('aria-label', 'vault-drop-test');
  inp.style.cssText = 'position:fixed;left:-10000px;top:0;width:2px;height:2px;';
  doc.body.insertBefore(inp, doc.body.firstChild);
  window.__state = 'armed';
  const setV = Object.getOwnPropertyDescriptor(win.HTMLInputElement.prototype, 'value').set;
  const fill = (f, v) => {
    f.focus();
    const key = (type, key, code, keyCode, metaKey) =>
      f.dispatchEvent(new KeyboardEvent(type, { key, code, keyCode, metaKey, bubbles: true }));
    key('keydown', 'Meta', 'MetaLeft', 91, true);
    key('keydown', 'v', 'KeyV', 86, true);
    setV.call(f, v);
    f.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertFromPaste', data: v }));
    key('keyup', 'v', 'KeyV', 86, false);
    f.dispatchEvent(new Event('change', { bubbles: true }));
    f.blur();
  };
  inp.addEventListener('change', async () => {
    try {
      const c = JSON.parse(await inp.files[0].text());
      inp.remove();
      const form = el.form;
      fill(form.querySelector('[name=email]'), c.u);
      fill(form.querySelector('[name=password]'), c.p);
      window.__state = 'submitted';
      form.requestSubmit();
    } catch (e) { window.__state = 'error ' + e.message; }
  });
  return 'armed_password';
}"""


async def until_loaded(main: FakeMain, bid: str) -> str:
    """The tab's title once its document is loaded (evaluations fail while a navigation replaces it)."""
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        with contextlib.suppress(MainError):
            got = await evaluate(main, bid, "() => [document.readyState, document.title]")
            if got[0] == "complete":
                return str(got[1])
        await asyncio.sleep(0.2)
    raise AssertionError("the page never loaded")


async def fill(main: FakeMain, pages: PageServer, password: str) -> tuple[str, str]:
    """Arms the login page, uploads the drop file and waits for the site's answer page: (the tab, its title)."""
    bid = await open_tab(main, pages.url("/p/engine-login.html"), "Sign in")
    snap = (await main.call("engine.snapshot", {"browserId": bid}))["snapshot"]
    assert await evaluate(main, bid, ARM, ref_named(snap, "E-mail")) == "armed_password"
    drop = ref_named((await main.call("engine.snapshot", {"browserId": bid}))["snapshot"], "vault-drop-test")
    data = json.dumps({"u": LOGIN, "p": password}).encode()
    before = len(pages.posts)
    out = await main.call(
        "engine.upload",
        {"browserId": bid, "ref": drop, "files": [{"name": "d.json", "data": base64.b64encode(data).decode()}]},
    )
    assert out == {"command": "upload", "browserId": bid, "ref": drop}
    deadline = time.monotonic() + 10
    while len(pages.posts) == before:
        assert time.monotonic() < deadline, "the form was never sent"
        await asyncio.sleep(0.2)
    await asyncio.sleep(0.3)
    return bid, await until_loaded(main, bid)


async def test_a_drop_file_fill_sends_the_form(main: FakeMain, pages: PageServer) -> None:
    before = len(pages.posts)
    bid, title = await fill(main, pages, CHECK_PASSWORD)
    assert title == "Zalogowano"
    posts = pages.posts[before:]
    assert posts[-1][1] == "/check" and posts[-1][2] == {"email": LOGIN, "password": CHECK_PASSWORD}
    await main.call("engine.close_tab", {"browserId": bid})


async def test_upload_errors(main: FakeMain, pages: PageServer) -> None:
    bid = await open_tab(main, pages.url("/p/engine-login.html"), "Sign in")
    snap = (await main.call("engine.snapshot", {"browserId": bid}))["snapshot"]
    one = [{"name": "a.txt", "data": base64.b64encode(b"x").decode()}]
    assert await engine_error(main, "engine.upload", {"browserId": bid, "ref": "@e77", "files": one}) == (
        "browser_stale_ref"
    )
    # Not a file input: the browser's own refusal.
    email = ref_named(snap, "E-mail")
    assert await engine_error(main, "engine.upload", {"browserId": bid, "ref": email, "files": one}) == (
        "browser_unknown_error"
    )
    assert await engine_error(main, "engine.upload", {"browserId": bid, "ref": email, "files": []}) == "bad_request"
    bad = [{"name": "../a", "data": "eA=="}]
    assert await engine_error(main, "engine.upload", {"browserId": bid, "ref": email, "files": bad}) == "bad_request"
    await main.call("engine.close_tab", {"browserId": bid})


async def test_quirks_switch(main: FakeMain, pages: PageServer) -> None:
    bid = await open_tab(main, pages.url("/p/engine-quirks.html"))
    deadline = time.monotonic() + 10
    while "Row 1500" not in (await main.call("engine.snapshot", {"browserId": bid, "quirks": False}))["snapshot"]:
        assert time.monotonic() < deadline
        await asyncio.sleep(0.2)
    paseo = await main.call("engine.snapshot", {"browserId": bid})
    names = [n for _, n, _ in elements(paseo["snapshot"])]
    # Paseo's: the opacity-0 field is left out, the walk is cut, the marker closes it; the off-screen file input
    # first in the page still has a ref, as an upload target.
    assert "Invisible field" not in names and "Last field" not in names
    assert paseo["truncated"] is True and paseo["snapshot"].endswith('- text: "Snapshot truncated."')
    assert "drop-off-screen" in names
    full = await main.call("engine.snapshot", {"browserId": bid, "quirks": False})
    names = [n for _, n, _ in elements(full["snapshot"])]
    assert "Invisible field" in names and "Last field" in names and full["truncated"] is False
    await main.call("engine.close_tab", {"browserId": bid})


async def test_protect_masks_the_values_after_a_fill(main: FakeMain, pages: PageServer) -> None:
    bid, title = await fill(main, pages, "Wrong-pass-for-bella-77")
    assert title == "Engine login"  # the form again: a wrong password
    show = "() => [document.title + ' ' + 'Wrong-pass-for-bella-77', location.href]"
    assert (await evaluate(main, bid, show))[0].endswith("Wrong-pass-for-bella-77")
    origin = pages.origin()
    out = await main.call(
        "engine.protect", {"browserId": bid, "origin": origin, "login": LOGIN, "password": "Wrong-pass-for-bella-77"}
    )
    assert out == {"command": "protect", "protected": 2, "guarded": True}
    # Every later answer of the assistant's ops masks them, and every error message; the engine's own answers do not
    # (SR-B L4): a page that sends the same password in a URL in a later fill is still seen.
    sent = f"""() => {{ history.replaceState(null, '', '?p=Wrong-pass-for-bella-77'); document.title = 'x {LOGIN}';
      return 1; }}"""
    await evaluate(main, bid, sent)
    tabs = (await main.call("engine.tabs"))["tabs"]
    assert any(t["url"].endswith("?p=Wrong-pass-for-bella-77") and t["title"] == f"x {LOGIN}" for t in tabs), tabs
    seen = json.dumps(await main.call("tabs.list"))
    assert "Wrong-pass" not in seen and LOGIN not in seen and "[hidden]" in seen, seen
    with pytest.raises(MainError) as exc:
        await main.call(
            "engine.evaluate", {"browserId": bid, "function": "() => { throw new Error('Wrong-pass-for-bella-77'); }"}
        )
    assert "Wrong-pass" not in str(exc.value)
    # The page guard keeps a field that holds it a password field.
    flip = """() => { const p = document.querySelector('[name=password]'); p.value = 'Wrong-pass-for-bella-77';
      p.type = 'text'; return new Promise((r) => setTimeout(() => r(p.type), 400)); }"""
    assert await evaluate(main, bid, flip) == "password"
    await main.call("engine.close_tab", {"browserId": bid})
    # The tab the values went into is gone (the fill closed it): they are masked in every tab all the same.
    other = await open_tab(main, pages.url("/p/engine-login.html"), "Sign in")
    out = await main.call("engine.protect", {"browserId": bid, "origin": origin, "password": "Gone-tab-pass-55"})
    assert out == {"command": "protect", "protected": 1, "guarded": False}
    await evaluate(main, other, "() => { document.title = 'y Gone-tab-pass-55'; return 1; }")
    assert "Gone-tab" not in json.dumps(await main.call("tabs.list"))
    for bad in ({"browserId": other, "origin": origin}, {"browserId": other, "origin": "nope", "password": "x-y-z"}):
        assert await engine_error(main, "engine.protect", bad) == "browser_invalid_argument"
    await main.call("engine.close_tab", {"browserId": other})


async def test_a_fills_window_answers_dialogs(main: FakeMain, pages: PageServer) -> None:
    """While a fill's window is open no page dialog holds a page function: alert accepted, confirm and prompt
    dismissed (Paseo's policy while it runs a command), one open before it too; after it a dialog waits for the
    assistant (page.dialog) again, and the tab end names becomes the active one."""
    await close_all_but_one(main)
    first = (await main.call("engine.tabs"))["tabs"][0]["browserId"]
    bid = await open_tab(main, pages.url("/p/dialogs.html"), "Alert")
    main.clear_events("dialog_opened")
    await main.call("page.click", {"ref": ref_of(await snapshot(main), "button", "Potwierdź")})
    assert (await main.wait_event("dialog_opened"))["type"] == "confirm"
    main.clear_events("dialog_opened")
    assert await main.call("engine.begin") == {"command": "begin", "answered": 1}
    assert await evaluate(main, bid, "() => document.getElementById('out').textContent") == "confirm: false"
    asked = "() => [alert('a'), confirm('c'), prompt('p', 'd')]"
    assert await evaluate(main, bid, asked) == [None, False, None]
    assert not [e for e in main.events if e["ev"] == "dialog_opened"]
    assert await main.call("engine.end", {"browserId": first}) == {"command": "end", "active": True}
    tabs = (await main.call("engine.tabs"))["tabs"]
    assert [t["browserId"] for t in tabs if t["isActive"]] == [first], tabs
    await main.call("tabs.select", {"index": 1})
    await main.call("page.click", {"ref": ref_of(await snapshot(main), "button", "Alert")})
    assert (await main.wait_event("dialog_opened"))["type"] == "alert"
    await main.call("page.dialog", {"accept": True})
    # A tab that is gone leaves the active one as it is.
    assert await main.call("engine.end", {"browserId": "1-000000000000"}) == {"command": "end", "active": False}
    await main.call("engine.close_tab", {"browserId": bid})

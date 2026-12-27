"""browser_fill and browser_type on a heavy forum editor (pages/editor.html): a long text lands whole at once, the
answer says how much the field holds after, and a field that keeps only part of it is never reported as filled."""

from __future__ import annotations

import asyncio
import json
import re
import time
from typing import Any

import pytest
from conftest import ref_of, snapshot, wait_tree
from fakemain import FakeMain, MainError
from pageserver import PageServer

pytestmark = pytest.mark.browser

LINE = "[b]Привет всем[/b], это длинный пост: [quote]цитата из темы[/quote] и [i]курсив[/i], ещё немного текста."


def post_text(n: int = 3000) -> str:
    """A long forum post: Cyrillic, BBCode and line breaks, exactly n characters."""
    s = ""
    while len(s) < n:
        s += LINE + "\n"
    return s[:n]


async def page_value(m: FakeMain, expr: str) -> Any:
    """An expression read in the active tab (the page's own world, as vault's page functions run)."""
    tabs = (await m.call("engine.tabs"))["tabs"]
    bid = next(t["browserId"] for t in tabs if t["isActive"])
    out = await m.call("engine.evaluate", {"browserId": bid, "function": f"() => {expr}"})
    return json.loads(out["resultJson"])


async def open_editor(m: FakeMain, pages: PageServer) -> str:
    await m.call("page.navigate", {"url": pages.url("/p/editor.html")})
    return await snapshot(m)


def any_ref(tree: str, name: str) -> str:
    """The ref of the first node whose accessible name is name, whatever its role."""
    for line in tree.split("\n"):
        m = re.search(r"\[ref=([^\]]+)\]", line)
        if m and f'"{name}' in line:
            return m.group(1)
    raise AssertionError(f"no {name!r} in snapshot:\n{tree}")


async def timed(m: FakeMain, op: str, args: dict[str, Any]) -> tuple[dict[str, Any], float]:
    started = time.monotonic()
    out = await m.call(op, args)
    return out, time.monotonic() - started


async def test_fill_puts_a_long_post_into_the_bbcode_editor_at_once(main: FakeMain, pages: PageServer) -> None:
    """The live case (4pda, 27.12): 3000 characters into a forum editor that keeps its own copy of the text. The whole
    post lands in under a second, the editor's hidden field (what the form posts) holds it too, and the answer says
    so per field."""
    tree = await open_editor(main, pages)
    text = post_text()
    ref = ref_of(tree, "textbox", "Treść posta")
    out, took = await timed(main, "page.fill", {"fields": [{"ref": ref, "value": text}]})
    shown = await page_value(main, "[...document.getElementById('bb').value].length")
    posted = await page_value(main, "document.getElementById('post').value")
    print(f"\n[input] fill 3000 into the BBCode editor: {took * 1000:.0f} ms, field {shown}, posted {len(posted)}")
    assert shown == 3000 and posted == text
    assert out["fields"] == [{"ref": ref, "length": 3000, "expected": 3000, "complete": True}]
    assert took < 1.0
    await main.call("page.click", {"ref": ref_of(tree, "button", "Wyślij post")})
    await wait_tree(main, "wysłano 3000 znaków")


async def test_type_is_one_insert_by_default(main: FakeMain, pages: PageServer) -> None:
    """browser_type of 3000 characters into the slow textarea (every key costs the page ~75 ms: key by key that is
    minutes) and of the live case's 290: each lands whole in under a second, and the answer carries the length."""
    tree = await open_editor(main, pages)
    ref = ref_of(tree, "textbox", "Szybka odpowiedź")
    for n in (290, 3000):
        text = post_text(n)
        out, took = await timed(main, "page.type", {"ref": ref, "text": text})
        got = await page_value(main, "document.getElementById('slow').value")
        print(f"\n[input] type {n} into the slow textarea: {took * 1000:.0f} ms, field {len(got)}")
        assert got == text
        assert (out["length"], out["expected"], out["complete"]) == (n, n, True)
        assert took < 1.0


async def test_a_refused_paste_never_types_for_minutes(main: FakeMain, pages: PageServer) -> None:
    """The 4pda case: an editor that refuses the paste. Camoufox then types the text key by key at a person's rate
    (minutes for 3000 characters, so an op ran out of time with a part typed). Now that typing is stopped at once
    and the text goes in whole through the fallback; no key lands after the answer."""
    tree = await open_editor(main, pages)
    ref = ref_of(tree, "textbox", "Odpowiedź bez wklejania")
    text = post_text()
    out, took = await timed(main, "page.fill", {"fields": [{"ref": ref, "value": text}]})
    got = await page_value(main, "document.getElementById('nopaste').value")
    print(f"\n[input] fill 3000 into a paste-refusing editor: {took * 1000:.0f} ms, field {len(got)}, {out}")
    assert got == text
    assert out["fields"] == [{"ref": ref, "length": 3000, "expected": 3000, "complete": True}]
    assert took < 5.0
    await asyncio.sleep(1.5)
    assert await page_value(main, "document.getElementById('nopaste').value") == text, "keys came after the answer"


async def test_partial_fields_are_reported_never_filled(main: FakeMain, pages: PageServer) -> None:
    """A field that keeps only part of the text (a script cutting it at 150, a maxlength of 40) answers how much it
    holds and complete false, for main to turn into an error; the other fields of the call are filled all the same.
    The maxlength stands: the fallback never sets a value the field refuses."""
    tree = await open_editor(main, pages)
    short, title, slow = (ref_of(tree, "textbox", n) for n in ("Krótki opis", "Tytuł", "Szybka odpowiedź"))
    text = post_text()
    out = await main.call(
        "page.fill",
        {"fields": [{"ref": short, "value": text}, {"ref": title, "value": text[:100]}, {"ref": slow, "value": text}]},
    )
    print(f"\n[input] partial fields: {out['fields']}")
    assert out["fields"] == [
        {"ref": short, "length": 150, "expected": 3000, "complete": False},
        {"ref": title, "length": 40, "expected": 100 - text[:100].count("\n"), "complete": False},
        {"ref": slow, "length": 3000, "expected": 3000, "complete": True},
    ]
    assert await page_value(main, "document.getElementById('title').value.length") == 40


async def test_contenteditable_gets_one_insert(main: FakeMain, pages: PageServer) -> None:
    tree = await open_editor(main, pages)
    ref = ref_of(tree, "textbox", "Edytor wizualny")
    text = post_text()
    out, took = await timed(main, "page.fill", {"fields": [{"ref": ref, "value": text}]})
    got = await page_value(main, "document.getElementById('ce').innerText")
    print(f"\n[input] fill 3000 into contenteditable: {took * 1000:.0f} ms, innerText {len(got)}, {out['fields']}")
    assert got.replace(" ", " ").rstrip("\n") == text.rstrip("\n")
    assert out["fields"][0]["complete"] is True and out["fields"][0]["expected"] == len(text.rstrip("\n"))
    assert took < 1.0
    # Again: the new text replaces the old one.
    out = await main.call("page.type", {"ref": ref, "text": "Krótko."})
    assert await page_value(main, "document.getElementById('ce').innerText.trim()") == "Krótko."
    assert out["complete"] is True and out["length"] == 7


async def test_human_typing_is_key_by_key_and_bounded(main: FakeMain, pages: PageServer) -> None:
    """human: true types key by key (each key reaches the page's key handlers), and submits only a complete text. A
    text that does not fit the action's time is typed as far as it fits: typed N of M, complete false, no Enter."""
    tree = await open_editor(main, pages)
    ref = ref_of(tree, "textbox", "Szybka odpowiedź")
    await page_value(
        main, "(window.keys = 0, document.getElementById('slow').addEventListener('keydown', () => window.keys++), 0)"
    )
    out = await main.call("page.type", {"ref": ref, "text": "Dzien dobry, forum!", "human": True})
    assert (out["length"], out["expected"], out["complete"]) == (19, 19, True)
    assert await page_value(main, "window.keys") >= 19
    started = time.monotonic()
    out = await main.call("page.type", {"ref": ref, "text": post_text(1000), "human": True, "submit": True})
    took = time.monotonic() - started
    got = await page_value(main, "document.getElementById('slow').value")
    print(f"\n[input] human type of 1000 into the slow textarea: {took:.1f} s, {out}")
    assert out["complete"] is False and out["stopped"] == "time" and out["expected"] == 1000
    assert 0 < out["typed"] < 1000 and out["length"] == len(got) == out["typed"]
    assert not out.get("submitted")
    assert took < 25


# ---------------------------------------------------------------- the review of v1.4.0


async def test_a_refused_paste_reaches_an_editor_that_syncs_on_keyup(main: FakeMain, pages: PageServer) -> None:
    """A paste-refusing editor that posts a hidden copy taken on keyup: the fallback's value is followed by a trusted
    key, so the copy the form posts holds the whole text, not the few characters typed before the stop."""
    tree = await open_editor(main, pages)
    text = post_text()
    out = await main.call(
        "page.fill", {"fields": [{"ref": ref_of(tree, "textbox", "Post bez wklejania"), "value": text}]}
    )
    hidden = await page_value(main, "document.getElementById('nopastepost').value")
    print(f"\n[input] refused paste, keyup-synced copy: {len(hidden)} of 3000, {out['fields']}")
    assert out["fields"][0]["complete"] is True and hidden == text


async def test_reformatted_fields_are_complete_and_kept(main: FakeMain, pages: PageServer) -> None:
    """Fields the page reformats hold the requested content: complete, reformatted, and the page's form kept (no
    fallback over a mask). A single-line input takes a line break as a space."""
    tree = await open_editor(main, pages)
    refs = {
        n: ref_of(tree, role, n) if role else any_ref(tree, n)
        for role, n in (
            ("textbox", "Kod pocztowy"),
            ("textbox", "Miasto wielkimi"),
            ("textbox", "Zwykłe pole"),
            ("", "Głośność"),
        )
    }
    values = {"Kod pocztowy": "50001", "Miasto wielkimi": "wrocław", "Zwykłe pole": "a\nb", "Głośność": "37"}
    out = await main.call("page.fill", {"fields": [{"ref": refs[n], "value": v} for n, v in values.items()]})
    print(f"\n[input] reformatted: {out['fields']}")
    by = {f["ref"]: f for f in out["fields"]}
    assert by[refs["Kod pocztowy"]] == {
        "ref": refs["Kod pocztowy"],
        "length": 6,
        "expected": 5,
        "complete": True,
        "reformatted": True,
    }
    assert by[refs["Miasto wielkimi"]]["complete"] is True and by[refs["Miasto wielkimi"]]["reformatted"] is True
    plain = by[refs["Zwykłe pole"]]
    assert plain["complete"] is True and "reformatted" not in plain and plain["length"] == plain["expected"]
    assert by[refs["Głośność"]]["complete"] is True
    got = await page_value(main, "['zip', 'upper', 'plain', 'range'].map((i) => document.getElementById(i).value)")
    assert got[:2] == ["50-001", "WROCŁAW"] and got[2] == "a b" and got[3] == "35"
    # A colour the browser keeps in lower case is the requested one.
    out = await main.call("page.fill", {"fields": [{"ref": any_ref(tree, "Kolor"), "value": "#FF0000"}]})
    assert out["fields"][0]["complete"] is True
    assert await page_value(main, "document.getElementById('colour').value") == "#ff0000"


async def test_contenteditable_must_hold_exactly_the_text(main: FakeMain, pages: PageServer) -> None:
    """A contenteditable that holds more than the text (here its own added line) is not complete."""
    tree = await open_editor(main, pages)
    out = await main.call(
        "page.fill", {"fields": [{"ref": ref_of(tree, "textbox", "Edytor z dopiskiem"), "value": "Krótka odpowiedź."}]}
    )
    print(f"\n[input] contenteditable with an added line: {out['fields']}")
    assert out["fields"][0]["complete"] is False and out["fields"][0]["length"] > out["fields"][0]["expected"]
    assert (await page_value(main, "document.getElementById('sig').innerText")).count("Krótka odpowiedź.") == 1


async def test_a_refused_paste_in_a_shadow_root_stops(main: FakeMain, pages: PageServer) -> None:
    """In a shadow root the document's active element is the host: the stop blurs the field itself, so the typing
    ends, the text goes in once, and nothing comes after the answer."""
    tree = await open_editor(main, pages)
    text = post_text()
    out, took = await timed(
        main, "page.fill", {"fields": [{"ref": ref_of(tree, "textbox", "Odpowiedź w cieniu"), "value": text}]}
    )
    deep = "document.getElementById('shadowhost').shadowRoot.getElementById('deep').value"
    print(f"\n[input] refused paste in a shadow root: {took * 1000:.0f} ms, {out['fields']}")
    assert out["fields"][0]["complete"] is True and await page_value(main, deep) == text
    await asyncio.sleep(1.5)
    assert await page_value(main, deep) == text, "keys came after the answer"


async def test_no_enter_after_a_dialog_cut_the_type_short(main: FakeMain, pages: PageServer) -> None:
    """A dialog the input opened answers the op at once, without a check: once the dialog is answered, the rest of
    the op sends nothing more to the page (no fallback, no Enter)."""
    tree = await open_editor(main, pages)
    out = await main.call(
        "page.type", {"ref": ref_of(tree, "textbox", "Pole z alertem"), "text": "abc", "submit": True}
    )
    assert out.get("dialog", {}).get("type") == "alert" and "complete" not in out, out
    await main.call("page.dialog", {"accept": True})
    await asyncio.sleep(2.5)
    assert await page_value(main, "document.getElementById('alarmsent').textContent") == "alarm nie wysłany"


async def test_maxlength_counts_a_line_break_once(main: FakeMain, pages: PageServer) -> None:
    """A field keeps \\r\\n as one character: the fallback measures the value against maxlength as the field will."""
    tree = await open_editor(main, pages)
    out = await main.call(
        "page.fill", {"fields": [{"ref": ref_of(tree, "textbox", "Krótki kod"), "value": "abcde\r\nfghi"}]}
    )
    print(f"\n[input] maxlength 10, a 10-character value with \\r\\n: {out['fields']}")
    assert out["fields"][0]["complete"] is True
    assert await page_value(main, "document.getElementById('nopaste10').value") == "abcde\nfghi"


async def test_type_into_a_widget_points_to_human(main: FakeMain, pages: PageServer) -> None:
    tree = await open_editor(main, pages)
    with pytest.raises(MainError) as exc:
        await main.call("page.type", {"ref": ref_of(tree, "checkbox", "Zgoda"), "text": "x"})
    assert exc.value.code == "bad_request" and "human: true" in exc.value.message


# ---------------------------------------------------------------- the live view: the person's paste, the agent's taps

PART_BYTES = 6000  # LivePastePartBytes: main passes the viewer's parts on as they are


def parts_of(text: str, size: int = PART_BYTES) -> list[str]:
    """text in parts of at most size UTF-8 bytes, split on character boundaries, as a viewer splits a paste."""
    out, cur = [], ""
    for ch in text:
        if len((cur + ch).encode()) > size:
            out.append(cur)
            cur = ""
        cur += ch
    return [*out, cur] if cur else out


async def test_live_paste_goes_in_at_the_caret_part_by_part(main: FakeMain, pages: PageServer) -> None:
    """The person's «Вставить»: a 9000-character Cyrillic paste in 6000-byte parts (as the hub's 8 KiB cap makes the
    viewer send it) goes in at the caret of the focused field, each part at once, after the text already there."""
    tree = await open_editor(main, pages)
    ref = ref_of(tree, "textbox", "Szybka odpowiedź")
    await main.call("page.type", {"ref": ref, "text": "Начало: "})
    text = post_text(9000)
    parts = parts_of(text)
    assert len(parts) >= 3 and all(len(p.encode()) <= PART_BYTES for p in parts)
    for part in parts:
        out, took = await timed(main, "input.paste", {"text": part})
        print(f"\n[input] live paste part of {len(part)}: {took * 1000:.0f} ms, {out}")
        assert out == {"focused": True, "inserted": len(part), "sent": len(part)}
        assert took < 1.5
    assert await page_value(main, "document.getElementById('slow').value") == "Начало: " + text


async def test_live_paste_into_a_refusing_editor_and_nowhere(main: FakeMain, pages: PageServer) -> None:
    """A paste the page refuses still goes in whole at the caret, with no key after the answer; with no field
    focused nothing goes in and the answer says so."""
    tree = await open_editor(main, pages)
    await main.call("page.click", {"ref": ref_of(tree, "textbox", "Odpowiedź bez wklejania")})
    text = post_text(2000)
    out, took = await timed(main, "input.paste", {"text": text})
    print(f"\n[input] live paste into a paste-refusing editor: {took * 1000:.0f} ms, {out}")
    assert out == {"focused": True, "inserted": 2000, "sent": 2000} and took < 5
    await asyncio.sleep(1.5)
    assert await page_value(main, "document.getElementById('nopaste').value") == text
    await page_value(main, "(document.activeElement.blur(), 0)")
    assert await main.call("input.paste", {"text": "nic"}) == {"focused": False, "inserted": 0, "sent": 3}


async def test_agent_clicks_go_to_the_live_view_as_taps(main: FakeMain, pages: PageServer) -> None:
    """While the live stream runs, every click of the agent is an event tap: fractions of the page's area (the live
    frame), for the viewer's ripple; with no stream, none."""
    tree = await open_editor(main, pages)
    button = ref_of(tree, "button", "Wyślij post")
    main.clear_events("tap")
    await main.call("page.click", {"ref": button})
    await asyncio.sleep(0.5)
    assert not [e for e in main.events if e["ev"] == "tap"], "a tap with no live stream"
    await main.call("live.start", {"fps": 5, "quality": 50})
    try:
        box = await page_value(
            main,
            "(() => { const r = document.querySelector('#reply button[type=submit]').getBoundingClientRect();"
            " return [(r.left + r.width / 2) / innerWidth, (r.top + r.height / 2) / innerHeight]; })()",
        )
        await main.call("page.click", {"ref": button})
        tap = await main.wait_event("tap", timeout=5)
        print(f"\n[input] tap {tap}, the button's centre {box}")
        assert set(tap) == {"ev", "x", "y"} and 0 <= tap["x"] <= 1 and 0 <= tap["y"] <= 1
        assert abs(tap["x"] - box[0]) < 0.02 and abs(tap["y"] - box[1]) < 0.02
    finally:
        await main.call("live.stop")


async def test_live_paste_into_a_field_that_reformats_is_not_repeated(main: FakeMain, pages: PageServer) -> None:
    """A field that reformats a paste holds less than was sent: that is its form, not an interrupted insert. Nothing
    more goes in (the tail is never inserted twice); the answer says what the field gained."""
    tree = await open_editor(main, pages)
    await main.call("page.click", {"ref": ref_of(tree, "textbox", "Telefon")})
    out = await main.call("input.paste", {"text": "+48 600 100 200"})
    got = await page_value(main, "document.getElementById('phone').value")
    print(f"\n[input] live paste into a phone mask: {got!r}, {out}")
    assert got == "+48600100200" and out == {"focused": True, "inserted": 12, "sent": 15}
    # A contenteditable shows no trailing line break: the next paste follows it, once.
    await main.call("page.click", {"ref": ref_of(tree, "textbox", "Edytor wizualny")})
    await main.call("input.paste", {"text": "abc\n"})
    await main.call("input.paste", {"text": "def"})
    text = await page_value(main, "document.getElementById('ce').innerText")
    print(f"\n[input] live paste of a trailing line break, then more: {text!r}")
    assert text.rstrip("\n") == "abc\ndef"

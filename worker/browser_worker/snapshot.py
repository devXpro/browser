"""ARIA snapshots as Playwright MCP renders them (`page.aria_snapshot(mode="ai")`, refs like [ref=e12] or
[ref=f1e3] inside frames), with password values hidden, an interactive-only view, search and truncation."""

from __future__ import annotations

import asyncio
import json
import re
from collections.abc import Awaitable, Callable, Iterable
from dataclasses import dataclass

HIDDEN = "[hidden]"
REF_RE = re.compile(r"^(?:f\d+)?e\d+$")
_LINE = re.compile(
    r"^(?P<indent>\s*)- (?P<role>[a-z][a-z0-9-]*)"
    r'(?P<name> "(?:[^"\\]|\\.)*")?'
    r"(?P<attrs>(?: \[[^\]]*\])*)(?P<rest>:.*)?$"
)
_REF_ATTR = re.compile(r"\[ref=([^\]]+)\]")
# Roles whose line carries a field's value (a CVV in an <input type=number> is a spinbutton).
VALUE_ROLES = frozenset({"textbox", "spinbutton", "searchbox", "combobox"})
INTERACTIVE_ROLES = frozenset(
    {
        "button",
        "link",
        "textbox",
        "searchbox",
        "checkbox",
        "radio",
        "combobox",
        "listbox",
        "option",
        "menuitem",
        "menuitemcheckbox",
        "menuitemradio",
        "tab",
        "switch",
        "slider",
        "spinbutton",
        "treeitem",
    }
)


@dataclass(frozen=True, slots=True)
class Line:
    indent: int
    role: str
    ref: str | None
    value: str | None  # the text after ": " when the node is a leaf with a value
    raw: str


def parse_line(raw: str) -> Line | None:
    """A node line. Its ref comes only from the node's own attribute group, never from the name or text the page
    controls, and only when it has the snapshot's ref form."""
    m = _LINE.match(raw)
    if not m:
        return None
    ref = None
    for token in _REF_ATTR.findall(m.group("attrs") or ""):
        if REF_RE.match(token):
            ref = token
            break
    rest = m.group("rest")
    value = rest[2:] if rest and rest.startswith(": ") else None
    return Line(indent=len(m.group("indent")), role=m.group("role"), ref=ref, value=value, raw=raw)


NEUTRAL_REF = "[ref_="


def neutralise(text: str) -> str:
    """Turns every `[ref=` that a page wrote into a name, a text or a URL into `[ref_=`, so the page cannot show a
    ref of its own next to a decoy. The nodes' own `[ref=…]` attributes stay."""
    if "[ref=" not in text:
        return text
    out = []
    for raw in text.split("\n"):
        m = _LINE.match(raw)
        if m is None:
            out.append(raw.replace("[ref=", NEUTRAL_REF))
            continue
        name = (m.group("name") or "").replace("[ref=", NEUTRAL_REF)
        rest = (m.group("rest") or "").replace("[ref=", NEUTRAL_REF)
        out.append(f"{m.group('indent')}- {m.group('role')}{name}{m.group('attrs') or ''}{rest}")
    return "\n".join(out)


def _unquote(value: str) -> str:
    v = value.strip()
    if len(v) >= 2 and v[0] == '"' and v[-1] == '"':
        try:
            out = json.loads(v)
            return out if isinstance(out, str) else v
        except ValueError:
            return v[1:-1]
    if len(v) >= 2 and v[0] == "'" and v[-1] == "'":
        return v[1:-1].replace("''", "'")
    return v


def _redact_everywhere(text: str, secrets: Iterable[str]) -> str:
    for s in sorted({s for s in secrets if len(s) >= 4}, key=len, reverse=True):
        text = text.replace(s, HIDDEN)
        escaped = json.dumps(s, ensure_ascii=False)[1:-1]
        if escaped != s:
            text = text.replace(escaped, HIDDEN)
    return text


async def mask_passwords(
    text: str,
    is_password_ref: Callable[[str], Awaitable[bool]],
    password_values: Iterable[str],
) -> str:
    """Hides the value of every textbox that is a password field, plus any password value found elsewhere.

    Fails closed: a textbox value is hidden when its ref cannot be checked or it has no ref.
    """
    values = {v for v in password_values if v}
    lines = text.split("\n")
    candidates: list[tuple[int, Line]] = []
    for i, raw in enumerate(lines):
        ln = parse_line(raw)
        if ln and ln.role in VALUE_ROLES and ln.value not in (None, "", '""', "''"):
            candidates.append((i, ln))

    async def check(ln: Line) -> bool:
        if ln.value is not None and _unquote(ln.value) in values:
            return True
        if ln.ref is None:
            return True
        try:
            return await is_password_ref(ln.ref)
        except Exception:
            return True

    hidden = await asyncio.gather(*(check(ln) for _, ln in candidates))
    for (i, ln), hide in zip(candidates, hidden, strict=True):
        if hide and ln.value is not None:
            lines[i] = ln.raw[: len(ln.raw) - len(ln.value)] + HIDDEN
    return _redact_everywhere("\n".join(lines), values)


def interactive_only(text: str) -> str:
    out: list[str] = []
    link_indent: int | None = None
    for raw in text.split("\n"):
        if (
            link_indent is not None
            and raw.lstrip().startswith("- /url:")
            and len(raw) - len(raw.lstrip()) > link_indent
        ):
            out.append("  " + raw.strip())
            continue
        link_indent = None
        ln = parse_line(raw)
        if ln is None:
            continue
        if ln.role in INTERACTIVE_ROLES and ln.ref:
            out.append(raw.strip())
            if ln.role == "link":
                link_indent = ln.indent
    return "\n".join(out)


def find(text: str, needle: str, limit: int = 30) -> tuple[list[dict[str, str]], int]:
    """Snapshot lines containing needle (case-insensitive), with their refs."""
    n = " ".join(needle.split()).casefold()
    matches: list[dict[str, str]] = []
    count = 0
    for raw in text.split("\n"):
        if n not in " ".join(raw.split()).casefold():
            continue
        count += 1
        if len(matches) >= limit:
            continue
        item = {"line": raw.strip()[:300]}
        ln = parse_line(raw)
        if ln is not None and ln.ref is not None:
            item["ref"] = ln.ref
        matches.append(item)
    return matches, count


def truncate(text: str, max_chars: int) -> tuple[str, bool]:
    if len(text) <= max_chars:
        return text, False
    cut = text.rfind("\n", 0, max_chars)
    return text[: cut if cut > 0 else max_chars], True


__all__ = [
    "HIDDEN",
    "NEUTRAL_REF",
    "REF_RE",
    "find",
    "interactive_only",
    "mask_passwords",
    "neutralise",
    "parse_line",
    "truncate",
]

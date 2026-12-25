"""What keeps a login from Vault from ever showing: a type guard in the page and redaction of everything returned.

After a Vault fill (engine.protect, once the fill engine is done), the filled values are remembered for the life of
the browser:
- in the page, a guard (installed through the engine's isolated world, invisible to the page's own scripts) keeps
  any input holding a filled password rendered as a password field: a "show password" toggle (by the page, or by an
  assistant talked into clicking it) is turned back before the next paint;
- in the worker, every string it returns (answers, events, errors) has each filled value replaced by a fixed mask.
"""

from __future__ import annotations

import html
import json
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import quote, quote_plus

MASK = "[hidden]"
_MIN_SUBSTRING = 3  # shorter values are hidden only where they are a whole string

# Runs in the isolated world with (element or null, password or ""). Idempotent per document.
GUARD_JS = """([el, secret]) => {
  const K = '__fhPwGuard';
  let g = globalThis[K];
  if (!g) g = globalThis[K] = { secrets: new Set(), els: new WeakSet(), on: false };
  if (secret) g.secrets.add(secret);
  const bad = (i) => i instanceof HTMLInputElement && i.type !== 'password' && i.value !== ''
    && (g.els.has(i) || g.secrets.has(i.value));
  const fix = (list) => { for (const i of list) if (bad(i)) i.type = 'password'; };
  const shallow = () => { try { fix(document.querySelectorAll('input')); } catch (e) {} };
  const deep = () => {
    try {
      const walk = (root) => {
        fix(root.querySelectorAll('input'));
        for (const n of root.querySelectorAll('*')) if (n.shadowRoot) walk(n.shadowRoot);
      };
      walk(document);
    } catch (e) {}
  };
  if (el && !g.els.has(el)) {
    g.els.add(el);
    new MutationObserver(() => { if (bad(el)) el.type = 'password'; })
      .observe(el, { attributes: true, attributeFilter: ['type'] });
  }
  if (!g.on) {
    g.on = true;
    new MutationObserver(shallow)
      .observe(document, { subtree: true, childList: true, attributes: true, attributeFilter: ['type'] });
    const tick = () => { shallow(); requestAnimationFrame(tick); };
    requestAnimationFrame(tick);
    setInterval(deep, 250);
  }
  deep();
  return true;
}"""


GUARD_ON_DOCUMENT = f"(secret) => ({GUARD_JS})([null, secret])"


def _variants(value: str) -> list[str]:
    forms = {value, quote(value, safe=""), quote_plus(value), json.dumps(value, ensure_ascii=False)[1:-1]}
    forms.add(json.dumps(value)[1:-1])
    forms.add(html.escape(value))
    return sorted((f for f in forms if f), key=len, reverse=True)


@dataclass
class Secret:
    value: str
    origin: str
    password: bool
    vault: bool = True  # a Vault value masks every tab's text; a value a page showed masks only that tab's
    min_len: int = _MIN_SUBSTRING
    variants: list[str] = field(default_factory=list)


MAX_SEEN_PER_TAB = 32
_KEPT = "kept across a restart"


class Redactor:
    """Values to mask: those filled from Vault (in every tab's text, until the browser closes; across its restarts)
    and those the worker saw in a tab's password, card and code fields (in that tab's text only, at most
    MAX_SEEN_PER_TAB)."""

    def __init__(self) -> None:
        self._by_page: dict[Any, list[Secret]] = {}

    def add(
        self, page: Any, value: str, origin: str, password: bool, min_len: int = _MIN_SUBSTRING, vault: bool = True
    ) -> None:
        """Remembers a value for the tab. Inside a longer text it is masked from min_len characters up (shorter
        values only where they are a whole string)."""
        if not value:
            return
        secrets = self._by_page.setdefault(page, [])
        for s in secrets:
            if s.value == value:
                if vault and not s.vault:  # seen first, then filled from Vault: global and guarded from now on
                    s.vault, s.origin, s.min_len = True, origin, min(s.min_len, min_len)
                s.password = s.password or password
                return
        if not vault and sum(1 for s in secrets if not s.vault) >= MAX_SEEN_PER_TAB:
            return
        secrets.append(
            Secret(
                value=value, origin=origin, password=password, vault=vault, min_len=min_len, variants=_variants(value)
            )
        )

    def keep_vault(self) -> None:
        """Across a restart of the browser: the Vault values stay (on no tab: they mask every tab's text); what
        pages showed goes with the pages."""
        kept = [s for secrets in self._by_page.values() for s in secrets if s.vault]
        self._by_page = {_KEPT: kept} if kept else {}

    def drop_page(self, page: Any) -> None:
        """A tab that closed: what it showed goes; its Vault values stay, masking every tab until the browser closes
        (a browser that dies closes its tabs first)."""
        kept = [s for s in self._by_page.pop(page, []) if s.vault]
        if kept:
            self._by_page.setdefault(_KEPT, []).extend(kept)

    def clear(self) -> None:
        self._by_page.clear()

    def passwords(self, page: Any) -> list[Secret]:
        """Vault passwords filled in this tab (the page guard keeps them masked)."""
        return [s for s in self._by_page.get(page, []) if s.password and s.vault]

    def _for(self, page: Any, vault: bool = True) -> list[Secret]:
        out = [s for ss in self._by_page.values() for s in ss if s.vault] if vault else []
        if page is not None:
            out += [s for s in self._by_page.get(page, []) if not s.vault]
        return out

    def values(self, page: Any = None) -> set[str]:
        """Vault values of every tab, plus the values seen in `page`."""
        return {s.value for s in self._for(page)}

    def _redact_str(self, text: str, secrets: list[Secret]) -> str:
        for s in secrets:
            for form in s.variants:
                if len(form) >= s.min_len:
                    text = text.replace(form, MASK)
                elif text == form:
                    return MASK
        return text

    def redact(self, obj: Any, page: Any = None, vault: bool = True) -> Any:
        """A copy of a JSON-like value with the Vault values (and, with `page`, that tab's seen values) masked; the
        value itself when nothing applies. vault=False masks only the tab's seen values (the fill engine's own
        snapshot, which must see the page as it is)."""
        secrets = self._for(page, vault)
        if not secrets:
            return obj
        secrets.sort(key=lambda s: len(s.value), reverse=True)

        def walk(o: Any) -> Any:
            if isinstance(o, str):
                return self._redact_str(o, secrets)
            if isinstance(o, dict):
                return {k: walk(v) for k, v in o.items()}
            if isinstance(o, list | tuple):
                return [walk(v) for v in o]
            return o

        return walk(obj)

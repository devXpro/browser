"""vault.fill: put a login from Vault into the page, only on the exact origin it was released for.

The fill runs alone in the session (BrowserSession holds its gate exclusively, clearing included), and:
- the active tab's top-level origin, the target frame's origin, and the field's document (a nonce set at detection
  in the engine's isolated world) are checked again before each value goes in and before the submit; leaving the
  origin while the fill runs aborts it;
- each value is set as vaultd sets it, in the isolated world, never through the page's focus: the prototype's native
  setter between key events that carry no character, then `input` and `change`; the field must still have the
  focus and the whole value afterwards, else the fill stops;
- like vaultd: the form must send to the login's exact origin (`formaction`, else `action`, read through the
  prototypes' getters) by POST: a form that says GET is refused before any value goes in, and a native submission
  of a form that says nothing is stopped by a submit listener unless the page takes it over itself (an SPA); a page
  script that sends the form by GET anyway is caught by the password in the URL, as vaultd does. Sign-up and
  password-change forms are refused, and only the login and the current password are filled, never a search field;
- the submit listener and the clearing of the fields when their document is hidden (a back-forward cache keeps it
  with its values) are armed at detection, before any value; the listener looks only at the login form and goes
  once it has seen that form sent, or when the fill ends;
- filled fields and every password field are cleared after the submit or a failure.
A form refused by those rules answers vaultd's own outcome, `{"outcome", "detail"}`, which main reports as is.
No value is ever returned, logged or put into an error message.
"""

from __future__ import annotations

import asyncio
import contextlib
import secrets
import time
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any
from urllib.parse import unquote, unquote_plus

from .protocol import ErrorCode, OpError
from .sites import origin_of

if TYPE_CHECKING:
    from playwright.async_api import ElementHandle, Frame, Page

_SUBMIT_WAIT_S = 5.0
_ENTER_GRACE_S = 1.0
_TWO_STEP_WAIT_S = 10.0

# In the isolated world. Marks the fields a fill may use with the nonce (expandos the page cannot see) and says what
# the form looks like. Rules ported from vaultd (vault docs/PROTOCOL.md §9.6, THREATS "Where the form goes").
_DETECT_JS = r"""([nonce, wantPassword]) => {
  const desc = (proto, name) => Object.getOwnPropertyDescriptor(proto, name).get;
  const formOf = desc(HTMLInputElement.prototype, 'form');
  const shown = (e) => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
  const usable = (e) => shown(e) && !e.disabled && !e.readOnly;
  const typeOf = (e) => (e.getAttribute('type') || 'text').toLowerCase();
  const ac = (e) => (e.getAttribute('autocomplete') || '').toLowerCase().split(/\s+/);
  const words = (e) => [e.name, e.id, e.getAttribute('placeholder'), e.getAttribute('aria-label'),
    ...(e.labels ? Array.from(e.labels).map((l) => l.textContent || '') : [])].join(' ').toLowerCase();
  const isSearch = (e) => typeOf(e) === 'search' || !!e.closest('[role=search]')
    || /search|szukaj|wyszukaj|query|\bq\b/.test(words(e));
  const textlike = (e) => ['text', 'email', 'tel', 'url', ''].includes(typeOf(e));
  const inputs = Array.from(document.querySelectorAll('input'));
  const pw = wantPassword ? inputs.find((e) => typeOf(e) === 'password' && usable(e)) : undefined;
  const out = { pw: false, user: false };
  const all = inputs.filter((e) => usable(e) && textlike(e) && !isSearch(e));
  let user;
  if (pw) {
    // The login belongs to the password's form (the document when it has none), never to another form.
    const form = formOf.call(pw);
    const candidates = all.filter((e) => formOf.call(e) === form);
    user = candidates.find((e) => ac(e).includes('username')) || candidates.find((e) => typeOf(e) === 'email')
      || candidates.filter((e) => e.compareDocumentPosition(pw) & Node.DOCUMENT_POSITION_FOLLOWING).pop();
  } else {
    const candidates = all;
    user = candidates.find((e) => ac(e).includes('username') && formOf.call(e))
      || candidates.find((e) => typeOf(e) === 'email' && formOf.call(e));
  }
  if (!user && !pw) {
    const candidates = all;
    const loginish = /user|login|e-?mail|konto|nik|identyfikator|account|pesel/;
    user = candidates.find((e) => loginish.test(words(e)) && formOf.call(e))
      || (() => { const inForms = candidates.filter((e) => formOf.call(e));
                  return inForms.length === 1 ? inForms[0] : undefined; })();
  }
  document.__fhVaultDoc = nonce;
  if (pw) { pw.__fhVault = nonce; pw.__fhVaultRole = 'password'; out.pw = true; }
  if (user) { user.__fhVault = nonce; user.__fhVaultRole = 'username'; out.user = true; }
  return out;
}"""
# What the anchor field's form looks like: a sign-up or change form, where it sends and how (the default button's
# formaction and formmethod when it sets them, else the form's own), and whether the page said how.
_FORM_INFO_JS = r"""(el) => {
  const desc = (proto, name) => Object.getOwnPropertyDescriptor(proto, name).get;
  const formOf = desc(HTMLInputElement.prototype, 'form');
  const elementsOf = desc(HTMLFormElement.prototype, 'elements');
  const shown = (e) => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
  const typeOf = (e) => (e.getAttribute('type') || 'text').toLowerCase();
  const ac = (e) => (e.getAttribute('autocomplete') || '').toLowerCase().split(/\s+/);
  const form = formOf.call(el);
  // The form's own fields, those tied to it by a form= attribute included; the document's without a form.
  const fields = Array.from(form ? elementsOf.call(form) : el.ownerDocument.querySelectorAll('input'))
    .filter((e) => e instanceof HTMLInputElement);
  const pws = fields.filter((e) => typeOf(e) === 'password' && shown(e));
  const names = fields.some((e) => ac(e).some((t) => ['given-name', 'family-name', 'name'].includes(t)));
  const newPw = pws.some((e) => ac(e).includes('new-password'));
  let action = '', method = '', said = false;
  if (form) {
    const buttonType = desc(HTMLButtonElement.prototype, 'type');
    const isDefault = (e) => (e instanceof HTMLButtonElement && buttonType.call(e) === 'submit')
      || (e instanceof HTMLInputElement && ['submit', 'image'].includes(typeOf(e)));
    const button = Array.from(elementsOf.call(form)).find(isDefault);
    const own = button instanceof HTMLButtonElement ? HTMLButtonElement.prototype : HTMLInputElement.prototype;
    action = button && button.hasAttribute('formaction')
      ? desc(own, 'formAction').call(button)
      : desc(HTMLFormElement.prototype, 'action').call(form);
    const byButton = !!button && button.hasAttribute('formmethod');
    method = byButton ? desc(own, 'formMethod').call(button) : desc(HTMLFormElement.prototype, 'method').call(form);
    said = byButton || form.hasAttribute('method');
  }
  return { signup: pws.length > 1 || (newPw && names), form: !!form, action, method, said };
}"""
_MARKED_JS = """([nonce, role]) => Array.from(document.querySelectorAll('input'))
  .find((e) => e.__fhVault === nonce && e.__fhVaultRole === role) || null"""
_MARK_REF_JS = r"""(el, [nonce, role]) => {
  if (!(el instanceof HTMLInputElement)) return 'not_input';
  const t = (el.getAttribute('type') || 'text').toLowerCase();
  if (role === 'password' && t !== 'password') return 'not_password';
  if (role === 'username' && !['text', 'email', 'tel', 'url', ''].includes(t)) return 'not_text';
  el.__fhVault = nonce; el.__fhVaultRole = role; el.ownerDocument.__fhVaultDoc = nonce;
  return 'ok';
}"""
# The field is still the one found at detection, in the same document; and what the submit listener saw so far.
_VERIFY_JS = """(el, nonce) => el.isConnected && el.__fhVault === nonce && el.ownerDocument.__fhVaultDoc === nonce
  ? (globalThis.__fhVaultVerdict || 'armed') : 'stale'"""
# Armed in the field's document at detection, before any value goes in. The submit listener runs after the page's
# own handlers (a window listener in the bubble phase) and looks only at the login form. It stops a submission that
# would go elsewhere or by GET and stays (a refusal is remembered: the fill stops before its next value); it goes once
# the login form was sent, and when the fill ends. The pagehide clearing stays: a login document that is left may
# live on in the back-forward cache, and it goes there without the values.
_ARM_JS = r"""(el, origin) => {
  const g = globalThis;
  const desc = (proto, name) => Object.getOwnPropertyDescriptor(proto, name).get;
  const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
  const actionOf = desc(HTMLFormElement.prototype, 'action');
  const methodOf = desc(HTMLFormElement.prototype, 'method');
  const getters = (proto) => ({ action: desc(proto, 'formAction'), method: desc(proto, 'formMethod') });
  const button = getters(HTMLButtonElement.prototype);
  const input = getters(HTMLInputElement.prototype);
  const originOf = (u) => { try { return new URL(u).origin; } catch (e) { return ''; } };
  const form = desc(HTMLInputElement.prototype, 'form').call(el);
  if (g.__fhVaultDisarm) g.__fhVaultDisarm();
  g.__fhVaultVerdict = 'armed';
  const onSubmit = (ev) => {
    if (ev.target !== form) return;
    if (ev.defaultPrevented) {
      if (g.__fhVaultVerdict === 'armed') g.__fhVaultVerdict = 'page_handled';
      return;
    }
    const sub = ev.submitter;
    const own = sub instanceof HTMLButtonElement ? button : (sub instanceof HTMLInputElement ? input : null);
    const action = own && sub.hasAttribute('formaction') ? own.action.call(sub) : actionOf.call(form);
    const method = own && sub.hasAttribute('formmethod') ? own.method.call(sub) : methodOf.call(form);
    if (originOf(action) !== origin) { ev.preventDefault(); g.__fhVaultVerdict = 'form_action'; return; }
    if (String(method).toLowerCase() !== 'post') { ev.preventDefault(); g.__fhVaultVerdict = 'form_method'; return; }
    if (g.__fhVaultVerdict === 'form_action' || g.__fhVaultVerdict === 'form_method') {
      ev.preventDefault();  // refused once: nothing of this fill is sent any more
      return;
    }
    g.__fhVaultVerdict = 'sent';
    disarm();
  };
  // Whether the fill's Enter reached the page at all (a lost one is made up for by a click on the default button).
  g.__fhVaultEnter = false;
  const onKey = (ev) => { if (ev.isTrusted && ev.key === 'Enter') g.__fhVaultEnter = true; };
  const disarm = () => {
    window.removeEventListener('submit', onSubmit);
    window.removeEventListener('keydown', onKey, true);
    g.__fhVaultDisarm = null;
  };
  if (form) {
    window.addEventListener('submit', onSubmit);
    window.addEventListener('keydown', onKey, true);
    g.__fhVaultDisarm = disarm;
  }
  if (!g.__fhVaultPagehide) {
    g.__fhVaultPagehide = true;
    window.addEventListener('pagehide', () => {
      document.querySelectorAll('input').forEach((e) => { if (e.__fhVault) setValue.call(e, ''); });
    });
  }
  return true;
}"""
_DISARM_JS = "() => { if (globalThis.__fhVaultDisarm) globalThis.__fhVaultDisarm(); }"
# When an Enter got lost on its way (no submit event at all), the form's default button is clicked, as vaultd clicks
# the submit control; the listener checks that submission too.
_CLICK_SUBMIT_JS = r"""(el) => {
  const desc = (proto, name) => Object.getOwnPropertyDescriptor(proto, name).get;
  const form = desc(HTMLInputElement.prototype, 'form').call(el);
  if (!form) return false;
  const buttonType = desc(HTMLButtonElement.prototype, 'type');
  const button = Array.from(desc(HTMLFormElement.prototype, 'elements').call(form)).find((e) =>
    (e instanceof HTMLButtonElement && buttonType.call(e) === 'submit')
    || (e instanceof HTMLInputElement && ['submit', 'image'].includes((e.getAttribute('type') || '').toLowerCase())));
  if (!button || button.disabled) return false;
  button.click();
  return true;
}"""
# One value into one field, as vaultd and the password managers do for an autofill: focus, key events without a
# character, the whole value through the prototype's native setter, `input` and `change`. The field must have the
# focus before and after, and the whole value afterwards; else nothing more goes in.
_SET_JS = r"""(el, [value, nonce]) => {
  if (!el.isConnected || el.__fhVault !== nonce || el.ownerDocument.__fhVaultDoc !== nonce) return 'stale';
  const { get, set } = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
  const doc = el.ownerDocument;
  el.focus();
  if (doc.activeElement !== el) return 'focus_moved';
  // keydown and keyup only: a synthetic keypress crashes Camoufox's content process.
  const keys = () => {
    for (const t of ['keydown', 'keyup']) {
      el.dispatchEvent(new KeyboardEvent(t, { bubbles: true, cancelable: true }));
    }
  };
  keys();
  set.call(el, value);
  keys();
  if (get.call(el) !== value) set.call(el, value);
  el.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertReplacementText' }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
  if (doc.activeElement !== el) return 'focus_moved';
  return get.call(el).length === value.length ? 'ok' : 'value_reset';
}"""
_EMPTY_JS = r"""(el) => {
  if (!el.isConnected) return;
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(el, '');
  el.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'deleteContent' }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
}"""


def carries(url: str, value: str) -> bool:
    """Whether a URL holds the value: as is, or percent-decoded with or without '+' read as a space (vaultd's URL
    check). Values under 4 characters are not looked for."""
    return len(value) >= 4 and any(value in u for u in (url, unquote(url), unquote_plus(url)))


class Refused(Exception):
    """A form the login must not go into, with vaultd's outcome and detail (vault docs/PROTOCOL.md §9.7)."""

    def __init__(self, outcome: str, detail: str) -> None:
        super().__init__(f"{outcome}: {detail}")
        self.outcome = outcome
        self.detail = detail


@dataclass
class _Field:
    frame: Frame
    handle: ElementHandle
    role: str


class VaultFiller:
    def __init__(
        self,
        page: Page,
        origin: str,
        ref_handle: Callable[[str], Awaitable[ElementHandle | None]],
        protect: Callable[[Any, str, bool], Awaitable[None]],
    ) -> None:
        self._page = page
        self._origin = origin
        self._ref_handle = ref_handle
        self._protect = protect
        self._nonce = secrets.token_hex(16)
        self._filled: list[ElementHandle] = []
        self._watched: set[Frame] = set()
        self._navigated = False
        self._filled_roles: list[str] = []
        self._submitted = False
        self._armed: set[Frame] = set()

    # ------------------------------------------------------------ checks

    def _check_top(self) -> None:
        if origin_of(self._page.url) != self._origin:
            raise OpError(ErrorCode.ORIGIN_MISMATCH, "the page is not on the origin the login was released for")

    def _on_navigated(self, frame: Frame) -> None:
        # Leaving the origin stops the fill. A new document on the origin has lost the nonce, which _verify sees;
        # a same-document change of the URL (an SPA's router) moves nothing.
        if (frame in self._watched or frame == self._page.main_frame) and origin_of(frame.url) != self._origin:
            self._navigated = True

    async def _verify(self, field: _Field) -> None:
        """Right before a value goes in, or the submit: same top origin, same frame and origin, same document."""
        if self._navigated:
            raise OpError(ErrorCode.ORIGIN_MISMATCH, "the page navigated while the login was being filled")
        self._check_top()
        if field.frame.is_detached() or origin_of(field.frame.url) != self._origin:
            raise OpError(ErrorCode.FRAME_ORIGIN_MISMATCH, "the field's frame is not on the login's origin")
        try:
            seen = await field.handle.evaluate(_VERIFY_JS, self._nonce)
        except Exception:
            seen = "stale"
        if seen == "stale":
            raise OpError(ErrorCode.STALE_REF, "the login form is gone")
        if seen == "form_action":
            raise Refused("wrong_site", "form_action")  # the page tried to send the form elsewhere
        if seen == "form_method":
            raise Refused("no_login_form", "form_method")

    def _check_form(self, info: dict[str, Any]) -> None:
        """At detection and right before Enter."""
        if info.get("signup"):
            raise Refused("no_login_form", "signup")  # a sign-up or password-change form
        if not info.get("form"):
            return  # nothing the browser could send by itself: the page's own script does it
        if origin_of(str(info.get("action") or "")) != self._origin:
            raise Refused("wrong_site", "form_action")
        if info.get("said") and str(info.get("method") or "").lower() != "post":
            raise Refused("no_login_form", "form_method")  # a GET would put the login in the URL

    async def _arm(self, field: _Field) -> None:
        """The submit listener and the pagehide clearing, in the field's document, before any value goes in."""
        await field.handle.evaluate(_ARM_JS, self._origin)
        self._armed.add(field.frame)

    # ------------------------------------------------------------ fields

    def _frames(self) -> list[Frame]:
        main = self._page.main_frame
        others = [f for f in self._page.frames if f is not main and origin_of(f.url) == self._origin]
        return [main, *others]

    async def _marked(self, frame: Frame, role: str) -> ElementHandle | None:
        handle = await frame.evaluate_handle(_MARKED_JS, [self._nonce, role])
        element = handle.as_element()
        if element is None:
            with contextlib.suppress(Exception):
                await handle.dispose()
        return element

    async def _detect(self, want_password: bool) -> tuple[_Field | None, _Field | None, dict[str, Any]]:
        for frame in self._frames():
            try:
                info: dict[str, Any] = await frame.evaluate(_DETECT_JS, [self._nonce, want_password])
            except Exception:
                info = {}  # a frame that goes away while it is read has no fields to offer
            if not (info.get("pw") or info.get("user")):
                continue
            pw = await self._marked(frame, "password") if info.get("pw") else None
            user = await self._marked(frame, "username") if info.get("user") else None
            self._watched.add(frame)
            pw_f = _Field(frame, pw, "password") if pw else None
            user_f = _Field(frame, user, "username") if user else None
            anchor = pw_f or user_f
            form = await anchor.handle.evaluate(_FORM_INFO_JS) if anchor else {}
            return pw_f, user_f, form
        return None, None, {}

    async def _by_ref(self, ref: str, role: str) -> _Field:
        handle = await self._ref_handle(ref)
        if handle is None:
            raise OpError(ErrorCode.STALE_REF, "ref not found; take a new snapshot")
        verdict = await handle.evaluate(_MARK_REF_JS, [self._nonce, role])
        if verdict != "ok":
            raise OpError(ErrorCode.NO_FIELDS, f"{role}_ref is not a {role} field")
        frame = await handle.owner_frame()
        if frame is None or origin_of(frame.url) != self._origin:
            raise OpError(ErrorCode.FRAME_ORIGIN_MISMATCH, "the field is in a frame of another origin")
        self._watched.add(frame)
        return _Field(frame, handle, role)

    async def _put(self, field: _Field, value: str) -> None:
        await self._verify(field)
        self._filled.append(field.handle)
        # Remembered (and a password guarded) before the value goes in; then the whole value at once.
        await self._protect(field.handle, value, field.role == "password")
        verdict = await field.handle.evaluate(_SET_JS, [value, self._nonce])
        if verdict == "stale":
            raise OpError(ErrorCode.STALE_REF, "the login form is gone")
        if verdict != "ok":
            raise Refused("not_accepted", str(verdict))  # focus_moved, value_reset

    async def _submit(self, field: _Field, password: str) -> None:
        await self._verify(field)
        # Where the form goes is read again right before it is sent (the page may have changed it while the values
        # went in), and once more by the listener when it is sent.
        self._check_form(await field.handle.evaluate(_FORM_INFO_JS))
        before = self._page.url
        self._navigated = False
        self._page.remove_listener("framenavigated", self._on_navigated)  # the submission navigates on purpose
        await field.handle.press("Enter", timeout=5000)
        pressed = time.monotonic()
        deadline = pressed + _SUBMIT_WAIT_S
        verdict: Any = "gone"
        clicked = False
        while time.monotonic() < deadline:
            await asyncio.sleep(0.1)
            try:
                verdict, enter = await field.handle.evaluate(
                    "() => [globalThis.__fhVaultVerdict, !!globalThis.__fhVaultEnter]"
                )
            except Exception:
                verdict = "gone"  # the document was replaced: a native submission went through
                break
            if verdict in ("form_action", "form_method") or self._page.url != before:
                break
            if not await field.handle.evaluate("el => el.isConnected"):
                break
            if verdict == "armed" and not enter and not clicked and time.monotonic() - pressed > _ENTER_GRACE_S:
                clicked = True
                with contextlib.suppress(Exception):
                    await field.handle.evaluate(_CLICK_SUBMIT_JS)
        if verdict == "form_action":
            raise Refused("wrong_site", "form_action")
        if verdict == "form_method":
            raise Refused("no_login_form", "form_method")  # a GET would put the login in the URL
        self._submitted = True
        with contextlib.suppress(Exception):
            await self._page.wait_for_load_state("domcontentloaded", timeout=3000)
        if password and carries(self._page.url, password):
            # The page's own script sent the form by GET (form.submit() skips the listener): the tab leaves the
            # address that carries the password, as vaultd closes its tab.
            with contextlib.suppress(Exception):
                await self._page.goto("about:blank", wait_until="commit", timeout=5000)
            raise Refused("no_login_form", "form_method")

    async def clear(self) -> None:
        with contextlib.suppress(Exception):
            self._page.remove_listener("framenavigated", self._on_navigated)
        # Emptied while the listener still watches: a page that sends its form on `change` sends nothing of ours.
        for handle in self._filled:
            with contextlib.suppress(Exception):
                await handle.evaluate(_EMPTY_JS)
        self._filled.clear()
        for frame in self._armed:
            with contextlib.suppress(Exception):
                await frame.evaluate(_DISARM_JS)
        self._armed.clear()
        for frame in self._page.frames:
            with contextlib.suppress(Exception):
                await frame.locator("input[type=password]").evaluate_all("els => els.forEach(e => { e.value = '' })")

    # ------------------------------------------------------------ the fill

    async def run(
        self, username: str, password: str, username_ref: str | None, password_ref: str | None
    ) -> dict[str, Any]:
        try:
            return await self._run(username, password, username_ref, password_ref)
        except Refused as r:
            return {
                "outcome": r.outcome,
                "detail": r.detail,
                "filled": self._filled_roles,
                "submitted": self._submitted,
            }
        except OpError:
            raise
        except Exception as exc:
            # An engine error in the middle of a fill is most often a document that went away: say so when the
            # page left the origin.
            for _ in range(10):
                if self._navigated or origin_of(self._page.url) != self._origin:
                    raise OpError(ErrorCode.ORIGIN_MISMATCH, "the page left while the login was being filled") from exc
                await asyncio.sleep(0.1)
            raise

    async def _run(
        self, username: str, password: str, username_ref: str | None, password_ref: str | None
    ) -> dict[str, Any]:
        self._check_top()
        self._page.on("framenavigated", self._on_navigated)
        filled = self._filled_roles
        info: dict[str, Any] = {}
        if password_ref or username_ref:
            pw = await self._by_ref(password_ref, "password") if password_ref else None
            user = await self._by_ref(username_ref, "username") if username_ref else None
            anchor = pw or user
            if anchor is not None:
                info = await anchor.handle.evaluate(_FORM_INFO_JS)
        else:
            pw, user, info = await self._detect(want_password=True)
        anchor = pw or user
        if anchor is None:
            raise OpError(ErrorCode.NO_FIELDS, "no login fields on the page")
        self._check_form(info)
        await self._arm(anchor)
        if user is not None and username:
            await self._put(user, username)
            filled.append("username")
        if pw is not None and password:
            await self._put(pw, password)
            filled.append("password")
        submit_on = pw if pw is not None and password else user
        if submit_on is None:
            raise OpError(ErrorCode.NO_FIELDS, "nothing to fill on the page")
        await self._submit(submit_on, password if "password" in filled else "")
        result: dict[str, Any] = {"filled": filled, "submitted": True}
        if "password" not in filled and password:
            # Two-step login: the password field comes on the next screen, on the same origin.
            self._page.on("framenavigated", self._on_navigated)
            self._navigated = False
            deadline = time.monotonic() + _TWO_STEP_WAIT_S
            pw = None
            while time.monotonic() < deadline:
                await asyncio.sleep(0.25)
                if origin_of(self._page.url) != self._origin:
                    result["second_step"] = "origin_changed"
                    break
                self._nonce = secrets.token_hex(16)
                self._navigated = False
                pw, _, info = await self._detect(want_password=True)
                if pw is not None:
                    break
            if pw is not None:
                self._check_form(info)
                await self._arm(pw)
                await self._put(pw, password)
                filled.append("password")
                await self._submit(pw, password)
            elif "second_step" not in result:
                result["second_step"] = "no_password_field"
        return result

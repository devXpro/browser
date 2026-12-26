(el) => {
  // vaultd's fill function (docs/PROTOCOL.md §9.6 steps 4 and 6). vaultd writes CFG for one round: the allowed
  // origins (o), a one-time AES-256-GCM key (k, base64), the round (r), the name of the result slot (s), the label of
  // the drop input (l), the attribute that marks every field it fills (m) and the word lists of js/words.json (w),
  // which the field rule below shares with vaultd's login opener (open.js). No login value is in this text: the page
  // reads them from the file vaultd uploads into the drop input, encrypted under k.
  //
  // The round's deadline (v1.4, EF4): t, in ms from the arm (none without it; vaultd always passes it). vaultd waits
  // for the slot until it has passed; its clear (clear.js) sets the cancel mark, the property <m>-c of the top window,
  // when it stops waiting earlier. Before it decrypts, before it fills each field (and again right before the value
  // goes in) and right before it sends, the change handler checks both by the clock taken below (Date.now, else
  // performance.now, EF5); when either has passed it empties what it filled, records "late" (detail deadline or
  // cancelled) and stops: a page whose busy thread held it past vaultd's wait never gets a value or a submission after
  // vaultd reported the round.
  //
  // It runs in the page's main world: a login in a tab vaultd opened itself (no agent script ever ran in it), a sign-up
  // in the agent's own tab (below; docs/THREATS.md 4.20). The builtins it
  // needs are taken here, before the values exist, judged by the toString of a fresh about:blank frame (the pristine
  // realm). One a script of the page replaced (with its own code, a Proxy, a bound function) is taken from the
  // pristine realm instead, the value path's too (v1.4, EF1), so that the fill never calls page code with a value;
  // without a pristine realm such a replacement refuses the fill. A page script that ran first could still fake the
  // realm (docs/THREATS.md 4.2).
  // They are called through the Reflect.apply taken here (the pristine realm's when the page's is no twin of it, EF5),
  // never through a method looked up later, so a replacement made after this point (Function.prototype.call,
  // TextDecoder.prototype.decode, the value setter) is never used.
  // The page's global Promise and its then are never used (v1.4, EF1b): the awaits run on this function realm's own
  // promises (below), so a page that replaced them (zone.js, which Angular loads) is filled like any other.
  //
  // The round type is decided here: "armed_password" when a fillable password field is visible (the round fills the
  // password, and the login too in round 1 or when the login field is empty), "armed" for a login-only round, which
  // never fills a password field (one that appears meanwhile is left alone); its drop file carries no password.
  //
  // The form document is el's; without el, the top document when the field rule finds a field there, else the first
  // same-origin frame (depth <= 3) where it does. The drop input always goes first in the top document's body (Paseo's
  // snapshot shows nothing inside a frame); the builtins and the checks below come from the form document's window.
  //
  // Each field is filled by imitating a Cmd+V paste the way a password manager pastes a value: pointer MouseEvents into
  // the field, focus, the Meta/v key chord, the whole value through the native setter, a paste ClipboardEvent and an
  // "insertFromPaste" input event, change, blur, with short random pauses between (a real bank bounced the old inline
  // shape back to the login step). A page whose controlled inputs compute their state from such events takes the value.
  // No key event carries a character of a value (only the Meta and v keys of the paste chord); the value reaches the
  // page through the native setter and the paste/input events, as any real paste does (docs/THREATS.md 4.2).
  //
  // Sign-up mode (CFG.v "signup", docs/PROTOCOL.md §9.6 "Sign-up mode"; docs/THREATS.md 4.20): it runs in the agent's
  // own tab, without an element, on the first document (the top one, then same-origin frames, depth <= 3) that shows a
  // password field. It fills only a sign-up form (the sign-up rule below): the login into the form's login field when
  // that is empty (a field that already holds the login is left alone, another value is login_mismatch), the password
  // into the new-password field and its repeat, nothing else, after checking the value against their minlength,
  // maxlength and pattern (password_rules). It answers objects {a, d, r}: "armed_signup", or a refusal with a detail.
  // With CFG.x it is the pre-check: no value exists, nothing is added to the page, and it answers "ok" with the
  // password fields' rules (r) or the refusal; CFG.h is then a hash of the request's login (loginHash below, the
  // same in Go), CFG.e whether the login has an "@", so that no login travels in this text.
  'use strict';
  const CFG = __VAULTD_CFG__;
  const SIGNUP = CFG.v === 'signup';
  const CHECK = SIGNUP && CFG.x === true;
  let doc = el && el.ownerDocument ? el.ownerDocument : document;
  let win = doc.defaultView;
  // ---- BEGIN shared field rule (identical in arm.js and open.js; docs/PROTOCOL.md §9.6) ----
  // The word lists (CFG.w, js/words.json) are regex sources compiled with flags "iu"; a missing one never matches.
  // Field texts are compared as words: camelCase split, lower case, every run of non-letters/digits one space.
  // A search field (type=search, role=search, inside role=search or a form whose own attributes read as search, or
  // whose name/id/placeholder/aria-label reads as search) is never a login field and never filled.
  // findLogin(pw), among visible, enabled, writable, text-like fields that are not search fields:
  //   1. autocomplete "username", then type=email;
  //   2. with a visible password field pw: the last such field before it in pw's form;
  //   3. without one: a field whose name/id/placeholder/aria-label/label text reads as a login (loginField), or whose
  //      autocomplete names email/tel, or type=tel;
  //   4. without one and none of the above: the only such field of a form with a visible submit control; else none.
  const RX = {};
  ['triggerText', 'triggerAttr', 'stop', 'loginField', 'searchField'].forEach((k) => {
    const src = CFG.w && typeof CFG.w[k] === 'string' ? CFG.w[k] : '(?!)';
    RX[k] = new RegExp(src, 'iu');
  });
  const getA = (e, n) => win.Element.prototype.getAttribute.call(e, n);
  const qsa = (e, s) => Array.from(win.Element.prototype.querySelectorAll.call(e, s));
  const words = (s) => String(s || '').replace(/([\p{Ll}\p{N}])(\p{Lu})/gu, '$1 $2').toLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, ' ').trim();
  const reads = (rx, list) => list.some((s) => s !== '' && rx.test(s));
  // Shown on the page (a control that is disabled for now counts: the fill waits for it). An ancestor below the body
  // whose overflow is not visible and whose box has no width or height clips it to nothing (a step not opened yet).
  const shown = (f) => {
    if (!f) return false;
    const st = win.getComputedStyle(f);
    if (st.visibility === 'hidden' || st.display === 'none') return false;
    if (f.getClientRects().length === 0) return false;
    for (let a = f.parentElement; a && a !== doc.body; a = a.parentElement) {
      const s = win.getComputedStyle(a);
      if (s.overflowX === 'visible' && s.overflowY === 'visible') continue;
      const r = a.getBoundingClientRect();
      if (r.width < 1 || r.height < 1) return false;
    }
    return true;
  };
  const visible = (f) => !!f && !f.disabled && !f.readOnly && shown(f);
  const textLike = (f) => {
    const t = (getA(f, 'type') || 'text').toLowerCase();
    return t === 'text' || t === 'email' || t === 'tel' || t === '';
  };
  const ownWords = (f) => ['name', 'id', 'placeholder', 'aria-label'].map((n) => words(getA(f, n)));
  const formWords = (form) => {
    const out = ['id', 'class', 'name', 'role', 'action'].map((n) => words(getA(form, n)));
    (win.Element.prototype.getAttributeNames.call(form) || []).forEach((n) => {
      if (n.startsWith('data-')) out.push(words(getA(form, n)));
    });
    return out;
  };
  const isSearch = (f) => {
    if ((getA(f, 'type') || '').toLowerCase() === 'search') return true;
    if ((getA(f, 'role') || '').toLowerCase() === 'search' || f.closest('[role="search"]')) return true;
    if (f.form && reads(RX.searchField, formWords(f.form))) return true;
    return reads(RX.searchField, ownWords(f));
  };
  const labelWords = (f) => {
    const out = ownWords(f);
    Array.from(f.labels || []).forEach((l) => out.push(words(l.textContent)));
    (getA(f, 'aria-labelledby') || '').split(/\s+/).forEach((id) => {
      const l = id ? doc.getElementById(id) : null;
      if (l) out.push(words(l.textContent));
    });
    return out;
  };
  const tokens = (f) => (getA(f, 'autocomplete') || '').toLowerCase().split(/\s+/);
  const hasSubmit = (form) => qsa(form,
    'button[type="submit"], input[type="submit"], input[type="image"], button:not([type])').some(shown);
  const findPassword = () =>
    Array.from(doc.querySelectorAll('input[type="password"]')).find(visible) || null;
  const findLogin = (pw) => {
    const all = Array.from(doc.querySelectorAll('input')).filter((f) => visible(f) && textLike(f) && !isSearch(f));
    const byAuto = all.find((f) => tokens(f).includes('username'));
    if (byAuto) return byAuto;
    const byType = all.find((f) => (getA(f, 'type') || '').toLowerCase() === 'email');
    if (byType) return byType;
    if (pw) {
      const before = all.filter((f) => f.form === pw.form &&
        (f.compareDocumentPosition(pw) & Node.DOCUMENT_POSITION_FOLLOWING));
      return before.length ? before[before.length - 1] : null;
    }
    const byWords = all.find((f) => (getA(f, 'type') || '').toLowerCase() === 'tel' ||
      tokens(f).some((t) => t === 'email' || t.startsWith('tel')) || reads(RX.loginField, labelWords(f)));
    if (byWords) return byWords;
    const sole = all.filter((f) => f.form && all.filter((g) => g.form === f.form).length === 1 && hasSubmit(f.form));
    return sole.length === 1 ? sole[0] : null;
  };
  // The form document: the top one when the rule finds a field there, else the first same-origin frame in tree order
  // (depth <= 3; an unreadable frame and the frames inside it skipped) where it finds one, else the top one. The rule
  // reads doc and win: this points them at the form document and its window.
  const toFormDoc = (root) => {
    const seek = (w, depth) => {
      let d = null;
      try { d = w.document; } catch (e) { d = null; }
      if (!d) return false; // another origin: neither it nor the frames inside it are searched
      doc = d;
      win = w;
      if (findPassword() || findLogin(null)) return true;
      for (let i = 0; depth < 3 && i < w.frames.length; i++) if (seek(w.frames[i], depth + 1)) return true;
      return false;
    };
    if (!seek(root, 0)) {
      doc = root.document;
      win = root;
    }
  };
  // ---- END shared field rule ----
  // The sign-up rule's word lists (js/words.json), compiled as the shared ones.
  ['signup', 'signupPath', 'signupStop', 'currentPassword', 'changePassword', 'mailField', 'userField',
    'forgotPassword'].forEach((k) => {
    const src = CFG.w && typeof CFG.w[k] === 'string' ? CFG.w[k] : '(?!)';
    RX[k] = new RegExp(src, 'iu');
  });
  const shownPasswords = () => Array.from(doc.querySelectorAll('input[type="password"]')).filter(shown);
  // Sign-up mode without an element: the top document when it shows a password field, else the first same-origin
  // frame in tree order (depth <= 3) that does, else the top document.
  const toSignupDoc = (root) => {
    const seek = (w, depth) => {
      let d = null;
      try { d = w.document; } catch (e) { d = null; }
      if (!d) return false;
      doc = d;
      win = w;
      if (shownPasswords().length > 0) return true;
      for (let i = 0; depth < 3 && i < w.frames.length; i++) if (seek(w.frames[i], depth + 1)) return true;
      return false;
    };
    if (!seek(root, 0)) {
      doc = root.document;
      win = root;
    }
  };
  if (!el) {
    if (SIGNUP) toSignupDoc(window);
    else toFormDoc(window);
  }
  // Every call (A) and descriptor lookup (gopd) goes through these two: the page's own, else, once the pristine realm
  // below stands and the page's are no twins of its own (a Proxy, a bound function: EF5, R1 R-b), the frame's.
  let A = win.Reflect.apply;
  let gopd = win.Object.getOwnPropertyDescriptor;
  // Native code reads "function name() { [native code] }", as the given Function.prototype.toString (judge) prints it,
  // called through ap (A by default). Compared character by character (whitespace aside), so that no page builtin (a
  // RegExp or String method) decides it.
  const HEAD = 'function';
  const TAIL = '(){[nativecode]}';
  const nativeBy = (judge, f, ap = A) => {
    try {
      if (typeof f !== 'function') return false;
      const s = ap(judge, f, []);
      if (typeof s !== 'string') return false;
      let t = '';
      for (let i = 0; i < s.length; i++) {
        const ch = s[i];
        if (ch !== ' ' && ch !== '\n' && ch !== '\t' && ch !== '\r') t += ch;
      }
      if (t.length < HEAD.length + TAIL.length) return false;
      for (let i = 0; i < HEAD.length; i++) if (t[i] !== HEAD[i]) return false;
      const end = t.length - TAIL.length;
      for (let i = 0; i < TAIL.length; i++) if (t[end + i] !== TAIL[i]) return false;
      for (let i = HEAD.length; i < end; i++) if (t[i] === '(') return false;
      return true;
    } catch (e) {
      return false;
    }
  };
  // The pristine realm (docs/THREATS.md "Page builtins"): a hidden about:blank frame made here, in this task, so that
  // no page script runs between its creation and the reads below (but what the creating builtins and the frame's own
  // load event run). Its Function.prototype.toString judges every builtin: the page's own one may be a wrapper that
  // prints other wrappers as native code (an error-monitoring SDK does).
  // The frame is proven off its own window (EF5, R1 R-b): that window is the one new child of win at an index below
  // win's real number of children (an index there is the child's WindowProxy, which no script can redefine), read
  // until the first value that is not a window (SR-C M1: past the real children win[i] is an ordinary lookup through
  // win's prototype chain, which the page controls: an element named "1", a getter on Object.prototype; that last read
  // may run such a getter, the only page code the proof can meet); the page's contentWindow getter, which a consent
  // manager wraps to patch every new frame's realm, is never called. Its frameElement is the element made here, its
  // parent win, its Function not win's, its document an empty about:blank without frames, all read off that window.
  // Its own Reflect.apply then makes every call of the judgement. A page that knows this code can still fake the realm
  // (docs/THREATS.md 4.2: a capturing load listener, or a documentElement getter that keeps the frame out of the
  // document beside an index getter that hands out a forged window). The page's
  // builtins that made it (createElement and appendChild, or insertAdjacentHTML and the lastElementChild getter, or
  // createElement and the range's; and Reflect.apply and getOwnPropertyDescriptor) must be native by its judge, as in
  // v1.4.0: a function of the page there is refused, a Proxy or a bound function (which print native code without a
  // name) is not (EF4 asked for twins; that refused harmless hooks and stopped no page that knows this code, which can
  // tamper with the new realm from a capturing load listener as well). When the page's Reflect.apply or
  // getOwnPropertyDescriptor is no twin of the frame's, every later call and lookup goes through the frame's (A, gopd
  // above), so that no page function is ever called with a value. The frame is made with createElement and
  // appendChild, else (EF4, bench F19: a consent manager that blocks scripts and frames until consent wraps those two,
  // and the other ways to make or add an element it knows of) parsed into place with insertAdjacentHTML, else (EF5:
  // one that wraps every way to add a node it knows of, the parser's too) a range collapsed at the end of the root
  // surrounds it; a frame that does not count is removed before the next way. Else (realm null) the check runs as
  // before v1.1.8, judged by the page's toString. Only then is the frame marked, with its own setAttribute (the page's
  // is no part of the realm and may be wrapped, EF1 F7): <mark>-p, which clear.js removes, aria-hidden and hidden.
  const PRISTINE = CFG.m + '-p';
  const realm = (() => {
    // win's children at their indices, in a table without a prototype (n: how many), up to the first value that is
    // not a window (its own "window" is itself only on a WindowProxy, where it is unforgeable).
    const children = () => {
      const out = { __proto__: null, n: 0 };
      for (let i = 0; i < 1000; i++) {
        const w = win[i];
        if (w === undefined || w === null || w.window !== w) break;
        out[i] = w;
        out.n = i + 1;
      }
      return out;
    };
    // One way: make() adds the frame and returns it with the page's builtins it called (used).
    const attempt = (make) => {
      let frame = null;
      try {
        const old = children();
        const m = make();
        frame = m.frame;
        const now = children();
        let iw = null;
        let added = 0;
        for (let i = 0; i < now.n; i++) {
          let had = false;
          for (let j = 0; j < old.n && !had; j++) had = old[j] === now[i];
          if (!had) {
            iw = now[i];
            added++;
          }
        }
        // Exactly one new child (none: the frame got no window; two: something else was added meanwhile).
        if (added === 1) {
          const iA = iw.Reflect.apply;
          const iGopd = iw.Object.getOwnPropertyDescriptor;
          const T = iw.Function.prototype.toString;
          const d = iw.document;
          const fresh = iw !== win && iw.Function !== win.Function && iw.parent === win && iw.frameElement === frame &&
            iw.location.href === 'about:blank' && !!d.body && d.body.firstChild === null && iw.frames.length === 0;
          const ok = (f) => nativeBy(T, f, iA);
          const used = m.used;
          let made = true;
          for (let i = 0; i < used.length; i++) made = made && ok(used[i]);
          if (fresh && ok(T) && ok(iA) && ok(iGopd) && ok(A) && ok(gopd) && made) {
            const mark = iw.Element.prototype.setAttribute;
            iA(mark, frame, [PRISTINE, '']);
            iA(mark, frame, ['aria-hidden', 'true']);
            iA(mark, frame, ['hidden', '']);
            const twin = (f, g) => iA(T, f, []) === iA(T, g, []);
            return { iw, T, frame, iA, iGopd, own: twin(A, iA) && twin(gopd, iGopd) };
          }
        }
      } catch (e) { /* this way gives no pristine realm */ }
      try { if (frame) frame.remove(); } catch (e) { /* ignore */ }
      return null;
    };
    return attempt(() => {
      const make = win.Document.prototype.createElement;
      const add = win.Node.prototype.appendChild;
      const frame = A(make, doc, ['iframe']);
      frame.style.cssText = 'display:none !important'; // CSSOM: a CSP without unsafe-inline blocks only the attribute
      A(add, doc.documentElement, [frame]);
      return { frame, used: [make, add] };
    }) || attempt(() => {
      // Parsed as the root's last child (the body's context, as browsers parse for the root); hidden by its attribute
      // when a CSP blocks the style attribute. A page that enforces Trusted Types refuses the string: no realm.
      const put = win.Element.prototype.insertAdjacentHTML;
      const last = (A(gopd, null, [win.Element.prototype, 'lastElementChild']) || {}).get;
      A(put, doc.documentElement, ['beforeend', '<iframe hidden style="display:none !important"></iframe>']);
      const frame = A(last, doc.documentElement, []);
      return { frame, used: [put, last] };
    }) || attempt(() => {
      // A range collapsed at the end of the root (the place appendChild gives) surrounds the frame: the DOM inserts it
      // there itself, through no insertion method of the page.
      const make = win.Document.prototype.createElement;
      const range = win.Document.prototype.createRange;
      const select = win.Range.prototype.selectNodeContents;
      const collapse = win.Range.prototype.collapse;
      const surround = win.Range.prototype.surroundContents;
      const frame = A(make, doc, ['iframe']);
      frame.style.cssText = 'display:none !important';
      const r = A(range, doc, []);
      A(select, r, [doc.documentElement]);
      A(collapse, r, [false]);
      A(surround, r, [frame]);
      return { frame, used: [make, range, select, collapse, surround] };
    });
  })();
  // The page's Reflect.apply or getOwnPropertyDescriptor is no twin of the frame's: the frame's serve from here on, and
  // the frame stays until clear.js removes it.
  if (realm && !realm.own) {
    A = realm.iA;
    gopd = realm.iGopd;
  }
  const fnText = realm ? realm.T : win.Function.prototype.toString;
  const native = (f) => nativeBy(fnText, f);
  const desc = (proto, name) => A(gopd, null, [proto, name]) || {};
  // The crypto of this function's realm (the document vaultd runs it in, also when the form is in a frame): its promises
  // are this realm's, so the awaits of the key and the plain text look up no "then" (the awaits, below).
  const subtle = window.crypto && window.crypto.subtle;
  // The builtins of window w. A table without a prototype: nothing a page adds to Object.prototype shows in it, and
  // it is never handed to page code.
  const take = (w) => ({
    __proto__: null,
    apply: w.Reflect.apply,
    gopd: w.Object.getOwnPropertyDescriptor,
    proto: w.Object.getPrototypeOf,
    hasOwn: w.Object.prototype.hasOwnProperty,
    importKey: w.crypto && w.crypto.subtle && w.crypto.subtle.importKey,
    decrypt: w.crypto && w.crypto.subtle && w.crypto.subtle.decrypt,
    parse: w.JSON.parse,
    TextDecoder: w.TextDecoder,
    decode: w.TextDecoder.prototype.decode,
    atob: w.atob,
    charCodeAt: w.String.prototype.charCodeAt,
    Uint8Array: w.Uint8Array,
    URL: w.URL,
    urlOrigin: desc(w.URL.prototype, 'origin').get,
    Event: w.Event,
    KeyboardEvent: w.KeyboardEvent,
    InputEvent: w.InputEvent,
    FocusEvent: w.FocusEvent,
    MouseEvent: w.MouseEvent,
    ClipboardEvent: w.ClipboardEvent, // optional: a paste imitation, guarded at use (an old browser lacks it)
    DataTransfer: w.DataTransfer, // optional, as ClipboardEvent
    setData: w.DataTransfer && w.DataTransfer.prototype.setData, // optional, as ClipboardEvent: it receives a value
    target: desc(w.Event.prototype, 'target').get,
    prevented: desc(w.Event.prototype, 'defaultPrevented').get,
    preventDefault: w.Event.prototype.preventDefault,
    submitter: w.SubmitEvent ? desc(w.SubmitEvent.prototype, 'submitter').get : undefined,
    setTimeout: w.setTimeout,
    dispatch: w.EventTarget.prototype.dispatchEvent,
    listen: w.EventTarget.prototype.addEventListener,
    unlisten: w.EventTarget.prototype.removeEventListener,
    setValue: desc(w.HTMLInputElement.prototype, 'value').set,
    getValue: desc(w.HTMLInputElement.prototype, 'value').get,
    setAttr: w.Element.prototype.setAttribute,
    hasAttr: w.Element.prototype.hasAttribute,
    removeAttr: w.Element.prototype.removeAttribute,
    attrNames: w.Element.prototype.getAttributeNames,
    Button: w.HTMLButtonElement,
    formAction: desc(w.HTMLFormElement.prototype, 'action').get,
    formMethod: desc(w.HTMLFormElement.prototype, 'method').get,
    btnForm: desc(w.HTMLButtonElement.prototype, 'form').get,
    btnAction: desc(w.HTMLButtonElement.prototype, 'formAction').get,
    btnMethod: desc(w.HTMLButtonElement.prototype, 'formMethod').get,
    inpForm: desc(w.HTMLInputElement.prototype, 'form').get,
    inpAction: desc(w.HTMLInputElement.prototype, 'formAction').get,
    inpMethod: desc(w.HTMLInputElement.prototype, 'formMethod').get,
    checkValidity: w.HTMLFormElement.prototype.checkValidity,
    requestSubmit: w.HTMLFormElement.prototype.requestSubmit,
    click: w.HTMLElement.prototype.click,
    focus: w.HTMLElement.prototype.focus,
    blur: w.HTMLElement.prototype.blur,
    getRect: w.HTMLElement.prototype.getBoundingClientRect,
    getRandomValues: w.crypto && w.crypto.getRandomValues, // optional: random pauses, fixed fallback when absent
    now: w.Date.now, // the round's deadline (EF4)
    RegExp: w.RegExp, // sign-up mode only: the pattern check runs the password through exec
    exec: desc(w.RegExp.prototype, 'exec').value,
  });
  const B = take(win);
  const P = realm ? take(realm.iw) : null;
  // Which of them the fill calls (EF1 F1): the page's own when it is native and, with a pristine realm, prints the same
  // text as its pristine counterpart; else the pristine realm's, called on the page's objects (a method, getter or
  // setter of the browser checks its receiver's interface, not its realm), so that a page's wrapper, a Proxy or a bound
  // function is never called, with a value or without. That holds for the value path too: the builtins that receive
  // the key, the drop file's bytes or text, or a value (Reflect.apply and the descriptor and prototype lookups,
  // crypto.subtle's importKey and decrypt, JSON.parse, TextDecoder and decode, atob, charCodeAt, Uint8Array, InputEvent,
  // dispatchEvent, the value setter and getter, the paste's DataTransfer and setData, and in sign-up mode RegExp and
  // exec). Only the page's own can serve for OWN: HTMLButtonElement (an instanceof test answers only with the page's
  // own constructor); Reflect.apply and getOwnPropertyDescriptor, through which the frame was made (with a realm, the
  // frame's serve once the page's are no twins, above). One of those that is not native refuses the fill (tampered),
  // and so does any other one when there is no pristine realm (judged by the
  // page's toString, as before v1.1.8). The optional ones (the paste's ClipboardEvent, DataTransfer and setData,
  // getRandomValues) are taken from the realm the same way, and without one are checked where they are used (the paste
  // event is left out, a fixed pause), never a refusal. The page's Promise and then are not taken at all (EF1b: the
  // awaits below).
  const OWN = { __proto__: null, apply: 1, gopd: 1, Button: 1 };
  const OPTIONAL = { __proto__: null, ClipboardEvent: 1, DataTransfer: 1, setData: 1, getRandomValues: 1 };
  const same = (a, b) => {
    try { return A(fnText, a, []) === A(fnText, b, []); } catch (e) { return false; }
  };
  let pristineUsed = !!realm && !realm.own; // the frame's Reflect.apply and getOwnPropertyDescriptor serve
  let clock = null; // the receiver of the round's clock (B.now): none for Date.now, the page's performance for its now
  let intact = native(fnText);
  for (const k in B) {
    if ((k === 'requestSubmit' || k === 'submitter') && !B[k]) continue; // older browsers: optional
    if ((k === 'RegExp' || k === 'exec') && !SIGNUP) continue; // a login never runs a value through them
    if (native(B[k]) && (!P || OWN[k] === 1 || same(B[k], P[k]))) continue;
    if (P && OWN[k] !== 1 && native(P[k])) {
      B[k] = P[k];
      pristineUsed = true;
      continue;
    }
    if (k === 'now') {
      // No pristine realm and a replaced Date.now (EF5, R1 R-a: a consent manager that blocks the frame, beside a
      // timing library): the page's performance.now, judged as every builtin here, is the round's clock (one clock for
      // its deadline and every check of it); with neither native the fill is refused as before.
      let pn = null;
      try { pn = desc(win.Performance.prototype, 'now').value; } catch (e) { pn = null; }
      if (native(pn)) {
        B.now = pn;
        clock = win.performance;
        continue;
      }
    }
    if (OPTIONAL[k] !== 1) intact = false;
  }
  // The awaits (v1.4, EF1b; docs/THREATS.md 4.2). An await of a promise of this function's realm whose prototype's
  // "constructor" is that realm's own (intrinsic) Promise reads that one property and goes on inside the engine: it
  // never looks up "then" and never calls the global Promise. So the page's global Promise and its promises' then may
  // be anything (zone.js, which Angular loads, replaces the one and patches the other; it also wraps the timers and
  // listeners, which the table above then takes from the pristine realm). The fill's own promises (the pauses) are made
  // with the intrinsic Promise; the key and the plain text come as promises of this realm (subtle, above); and right
  // before either is awaited, quiet checks the promise in hand: no own "constructor" or "then", and of this realm with
  // its prototype's "constructor" still the intrinsic as a data property, or of another realm (a page that swapped the
  // crypto object, a browser that makes it elsewhere) with that realm's native "constructor" and "then" as data
  // properties (the await then calls that "then"). The intrinsic is IP's "constructor" at the arm: native, owning IP as
  // its prototype and, with a pristine realm, printing the pristine Promise's text (a Proxy or a bound function prints
  // no name); without one, IP's "then" must be native too (judged by the page's toString, as before v1.1.8). The
  // prototypes are read with the lookups chosen above.
  const dataIs = (o, name, v) => {
    const d = A(gopd, null, [o, name]);
    return !!d && d.get === undefined && d.set === undefined && d.value === v;
  };
  const IP = A(B.proto, null, [(async () => {})()]);
  const codeCtor = desc(IP, 'constructor').value;
  const codeThen = desc(IP, 'then').value;
  // The pristine realm's Promise and then, read now: the frame may be gone when a promise is checked.
  const pPromise = realm ? realm.iw.Promise : null;
  const pThen = realm ? desc(realm.iw.Promise.prototype, 'then').value : null;
  const thenFree = () => !!realm || dataIs(IP, 'then', codeThen);
  const intrinsic = native(codeCtor) && !!codeCtor && codeCtor.prototype === IP && dataIs(IP, 'constructor', codeCtor) &&
    (realm ? same(codeCtor, pPromise) : native(codeThen) && thenFree());
  intact = intact && intrinsic;
  // An await of p runs no page code (above); checked right before it, in the same task.
  const quiet = (p) => {
    try {
      if (A(B.hasOwn, p, ['constructor']) || A(B.hasOwn, p, ['then'])) return false;
      const pp = A(B.proto, null, [p]);
      if (pp === IP) return dataIs(IP, 'constructor', codeCtor) && thenFree();
      const c = desc(pp, 'constructor').value;
      const t = desc(pp, 'then').value;
      return native(c) && native(t) && dataIs(pp, 'constructor', c) && dataIs(pp, 'then', t) && c.prototype === pp &&
        (!realm || same(c, pPromise) && same(t, pThen));
    } catch (e) {
      return false;
    }
  };
  // URL and its origin getter go together: an object of one realm, the getter of the same.
  if (P && (B.URL === P.URL) !== (B.urlOrigin === P.urlOrigin)) {
    B.URL = P.URL;
    B.urlOrigin = P.urlOrigin;
    if (!native(B.URL) || !native(B.urlOrigin)) intact = false;
  }
  // Every timer runs on the form window, a pristine one too (SR-C L3: a removed frame's window never fires its timers,
  // so a page that removes the frame would hold a pause for ever; the frame's setTimeout called on the form window
  // fires, the frame there or not, in Chromium and Firefox). The frame stays while anything of it serves (until
  // clear.js removes it); when nothing was taken from it, it goes at once and the page is as before.
  const timerWin = win;
  // The frame realm's own isConnected getter, read while the frame is in the page (a removed frame's window gives
  // nothing): onTime's check that the page did not remove a frame the fill still takes builtins from (SR-C L3).
  const connected = realm && pristineUsed ? desc(realm.iw.Node.prototype, 'isConnected').get : null;
  const dropRealm = () => {
    try { if (realm) realm.frame.remove(); } catch (e) { /* ignore */ }
  };
  if (realm && !pristineUsed) dropRealm();
  const listed = (o) => {
    for (let i = 0; i < CFG.o.length; i++) if (CFG.o[i] === o) return true;
    return false;
  };
  const allowed = () => {
    try {
      return listed(win.location.origin) && listed(win.top.location.origin);
    } catch (e) {
      return false; // the top page is cross-origin: unreadable, refuse
    }
  };
  const put = (state, extra) => {
    const v = Object.assign({ s: state }, extra || {});
    try { win.top[CFG.s] = v; } catch (e) { /* ignore */ }
    try { win.top.sessionStorage.setItem(CFG.s, JSON.stringify(v)); } catch (e) { /* ignore */ }
  };
  // Right before it submits: the address of the top page, as a property of the top window named by the mark. The
  // probe reports "mv" when it is missing (a new document) or differs (a navigation, an SPA route change).
  //
  // EF6 (bench F27, F25): with it, what the probe needs to tell a send that drew no answer from one the site answered,
  // and the site's login step shown again, in three more properties of the top window, page structure only (never a
  // value): <mark>-n, how many fields this round filled; <mark>-f, the filled login field's id, name, type and
  // autocomplete (kept from the round that filled it); <mark>-q, false until a request of the page completes after the
  // send, then true. The requests are counted
  // by a PerformanceObserver of the form window and of the top window (resource entries, which a full timeline buffer
  // does not hold back): any entry that arrives counts, also one of a request that began before the send. When the
  // page's PerformanceObserver is not native, or observing fails, <mark>-q is true at once: no observer means "a
  // request may have gone out", never "none". A native submission sets it too.
  //
  // EF7 (bench F34): and what tells a challenge that came up after the send: <mark>-j, how many frames of a challenge
  // provider the documents held at the send (by their address only); <mark>-k, false until a request to a challenge
  // provider completes after the send (the same observers), then true.
  const PROVIDER = new RegExp('^https://(?:(?:www\\.google\\.com|www\\.recaptcha\\.net|recaptcha\\.google\\.com)' +
    '/recaptcha/|(?:[a-z0-9-]+\\.)?hcaptcha\\.com/|challenges\\.cloudflare\\.com/|' +
    '(?:[a-z0-9-]+\\.)?(?:arkoselabs|funcaptcha)\\.com/)', 'i');
  const providerFrames = () => {
    let n = 0;
    const walk = (w, depth) => {
      let d = null;
      try { d = w.document; } catch (e) { d = null; }
      if (!d) return;
      Array.from(d.querySelectorAll('iframe')).forEach((f) => {
        try { if (PROVIDER.test(new URL(f.getAttribute('src') || '', d.baseURI).href)) n++; } catch (e) { /* none */ }
      });
      for (let i = 0; depth < 3 && i < w.frames.length; i++) walk(w.frames[i], depth + 1);
    };
    walk(win.top, 0);
    return n;
  };
  const seen = () => { try { win.top[CFG.m + '-q'] = true; } catch (e) { /* ignore */ } };
  const stamp = (n, login) => {
    try { win.top[CFG.m] = win.top.location.href; } catch (e) { /* ignore */ }
    try {
      // The frames are counted first: when that throws, <mark>-q is never set to false and so never claims "no request"
      // (EF7, SR-D I1).
      const frames = providerFrames();
      win.top[CFG.m + '-n'] = n;
      if (login) {
        win.top[CFG.m + '-f'] = ['id', 'name', 'type', 'autocomplete'].map((a) => getA(login, a) || '').join('\n');
      }
      win.top[CFG.m + '-j'] = frames;
      win.top[CFG.m + '-k'] = false;
      win.top[CFG.m + '-q'] = false;
    } catch (e) { seen(); return; }
    const wins = win === win.top ? [win] : [win, win.top];
    for (let i = 0; i < wins.length; i++) {
      try {
        const PO = wins[i].PerformanceObserver;
        if (!native(PO)) { seen(); continue; }
        const o = new PO((list) => {
          try {
            const es = list.getEntries();
            if (es.length > 0) seen();
            for (let j = 0; j < es.length; j++) {
              if (PROVIDER.test(String(es[j].name))) {
                win.top[CFG.m + '-k'] = true;
                o.disconnect();
                return;
              }
            }
          } catch (e) { seen(); }
        });
        o.observe({ __proto__: null, type: 'resource' });
      } catch (e) {
        seen();
      }
    }
  };
  // A pause: a promise of the intrinsic Promise (the awaits above), resolved by the timer chosen above.
  const wait = (ms) => new codeCtor((res) => { A(B.setTimeout, timerWin, [res, ms]); });
  // A random integer in [lo, hi] from the page's crypto.getRandomValues (never Math.random). When it is not native or
  // not available, a fixed mid value, so a fill never blocks on a missing or replaced builtin.
  const rnd = (lo, hi) => {
    try {
      if (native(B.getRandomValues)) {
        const a = new B.Uint8Array(1);
        A(B.getRandomValues, win.crypto, [a]);
        return lo + (a[0] % (hi - lo + 1));
      }
    } catch (e) { /* ignore */ }
    return (lo + hi) >> 1;
  };
  // The round's deadline and the cancel mark (EF4, the header). end is set when the round is armed. late() names the
  // one that has passed ("deadline", "cancelled"), "" while neither; a clock that fails or gives no number counts as
  // passed. onTime() throws LATE when one has: the change handler then empties what it filled and records "late".
  // SR-C L3: it throws GONE when the pristine frame serves and the page removed it (an iframe blocker): a stop on the
  // safe side (SR-D I4: in Chromium a removed frame's builtins mostly still work), so that the fill never goes on with
  // a detached realm; the change handler then empties what it filled and records error/page_builtins, nothing sent.
  // Its connected state is read with the frame realm's own isConnected getter (connected, above): the element, not
  // the realm (a frame removed and put back reads connected again).
  let end = Infinity;
  const LATE = { __proto__: null };
  const GONE = { __proto__: null };
  let lateWhy = '';
  const frameGone = () => {
    if (!connected) return false;
    try { return A(connected, realm.frame, []) !== true; } catch (e) { return true; }
  };
  const late = () => {
    try {
      if (!(A(B.now, clock, []) <= end)) return 'deadline';
      return dataIs(win.top, CFG.m + '-c', true) ? 'cancelled' : '';
    } catch (e) {
      return 'deadline';
    }
  };
  const onTime = () => {
    lateWhy = late();
    if (lateWhy) throw LATE;
    if (frameGone()) throw GONE;
  };
  const getV = (f) => A(B.getValue, f, []);
  const setV = (f, v) => A(B.setValue, f, [v]);
  const attr = (f, name) => A(B.hasAttr, f, [name]);
  const enabled = (b) => !b.disabled && (b.getAttribute('aria-disabled') || '').toLowerCase() !== 'true';
  const isPassword = (f) => (f.getAttribute('type') || '').toLowerCase() === 'password';
  // A control that belongs to a filled field rather than to the form, so that clicking it sends nothing (a
  // show-password or clear button): inside the field's own wrapper (its parent element, when that is not the form or
  // the body and holds no other shown input) or inside a label holding the field, a toggle (aria-pressed), or one whose
  // aria-controls names the field.
  const adornment = (b, fields) => {
    if (b.hasAttribute('aria-pressed')) return true;
    const controls = (b.getAttribute('aria-controls') || '').split(/\s+/);
    return fields.some((f) => {
      if (f.id && controls.includes(f.id)) return true;
      const label = f.closest('label');
      if (label && label.contains(b)) return true;
      const w = f.parentElement;
      if (!w || w === f.form || w.tagName === 'FORM' || w === doc.body || !w.contains(b)) return false;
      return !Array.from(w.querySelectorAll('input')).some((i) =>
        i !== f && (i.getAttribute('type') || '').toLowerCase() !== 'hidden' && shown(i));
    });
  };
  // The control a person would press to send field f (the filled fields are given), by preference an enabled one:
  //   1. in f's form, a shown submit control (one that is not a field's adornment preferred);
  //   2. a form without one: its only shown button (type=button, role=button) that is not a field's adornment (a
  //      reset button does not count);
  //      a form with no candidate of its own for 1 or 2: the same among the controls its form attribute ties to it from
  //      outside (EF4, bench F20: a forum's "Log In" type=button beside its form, whose script logs in; requestSubmit
  //      sent the form natively to an address that only redirects, so the site never took the login);
  //   3. a form with neither: no control (the form is sent with requestSubmit);
  //   4. no form: within the nearest 5 ancestors, the nearest shown submit control; else the nearest ancestor with
  //      exactly one shown button; adornments never count.
  // In 2 and 4's second search, a button whose own label (text, aria-label) reads as a stop word (sign up, passkey...)
  // never counts, nor one whose label (text, aria-label, title, value) reads as signupStop (show, hide, back, cancel...:
  // a show-password button the page put beside its field's wrapper, EF3 F16, whose count made a form with a type=button
  // "Log in" go out by requestSubmit, a GET the page never handles). Sign-up mode (su, by default the round's mode; the login mode's sign-up check asks for it too): a
  // control whose label (text, aria-label, title, value) reads as a log-in (triggerText) or as signupStop (social and
  // passkey sign-ups, back, cancel, show...) never counts, in 1 too; sign-up words do. And in the sign-up mode's round
  // (not the login mode's check), for a password field that says it is a new one (its id or name reads as a sign-up,
  // or "new-password"), a form with neither (3) is sent by the one control outside it, in the nearest of its 5
  // ancestors that holds one, that belongs to no other form and reads as a sign-up (kind 5: a forum's "Sign Up" below
  // its form, EF2 F12; a submit control its form attribute ties to the form is kind 1); none when there are several,
  // or when a control tied to the form reads as a log-in (a control beside the form that reads as nothing is never
  // taken: SR-D M1, it may close the panel or pay). In 1, a submit control inside a label (a consent box's "More..."
  // button, which has no type) counts only when no other one does (EF6).
  const pick = (list) => list.find((b) => shown(b) && enabled(b)) || list.find(shown) || null;
  const ctlWords = (b) => {
    const out = [words(b.textContent), words(b.getAttribute('aria-label')), words(b.getAttribute('title'))];
    if (b.tagName === 'INPUT') out.push(words(b.getAttribute('value')));
    return out;
  };
  const SUBMITS = 'button[type="submit"], input[type="submit"], input[type="image"], button:not([type])';
  const submitter = (f, fields, su = SIGNUP) => {
    const ok = (b) => !adornment(b, fields);
    const go = su ? (b) => ok(b) && !reads(RX.triggerText, ctlWords(b)) && !reads(RX.signupStop, ctlWords(b)) :
      (b) => ok(b) && !reads(RX.stop, [words(b.textContent), words(b.getAttribute('aria-label'))]) &&
        !reads(RX.signupStop, ctlWords(b));
    if (f.form) {
      // 1 and 2 among the form's own controls, else among those tied to it from outside (EF4).
      const BTNS = 'button:not([type="reset"]), input[type="button"], [role="button"]';
      // A submit control inside a label (a "More..." button in a consent box's text, which the browser takes for a
      // submit control without a type) is the form's own only when no other one is (EF6, bench F27).
      const free = (x) => ok(x) && !x.closest('label');
      const among = (list) => {
        const subs = su ? list(SUBMITS).filter(go) : list(SUBMITS);
        return { b: pick(subs.filter(free)) || pick(subs.filter(ok)) || pick(subs),
          btns: list(BTNS).filter((x) => shown(x) && go(x)) };
      };
      let c = among((sel) => Array.from(f.form.querySelectorAll(sel)));
      if (!c.b && c.btns.length === 0) {
        c = among((sel) => Array.from(doc.querySelectorAll(sel)).filter((x) => x.form === f.form &&
          !f.form.contains(x)));
      }
      const { b, btns } = c;
      if (b) return { form: f.form, button: b, kind: 1 };
      if (btns.length === 1) return { form: f.form, button: btns[0], kind: 2 };
      if (su && SIGNUP && btns.length === 0 && isPassword(f) && (codeSignup(f) || tokens(f).includes('new-password'))) {
        let n = f.form.parentElement;
        for (let i = 0; n && i < 5; i++, n = n.parentElement) {
          const near = Array.from(n.querySelectorAll('button:not([type="reset"]), input[type="button"], ' +
            'input[type="submit"], [role="button"]')).filter((x) => !f.form.contains(x) && shown(x));
          // A log-in control of this form (its form attribute names it) says it is a login form.
          if (near.some((x) => x.form === f.form && reads(RX.triggerText, ctlWords(x)))) break;
          const out = near.filter((x) => (!x.form || x.form === f.form) && go(x) && reads(RX.signup, ctlWords(x)));
          if (out.length === 1) {
            return { form: f.form, button: out[0], kind: out[0].form === f.form && out[0].matches(SUBMITS) ? 1 : 5 };
          }
          if (out.length > 1) break;
        }
      }
      return { form: f.form, button: null, kind: 3 };
    }
    let n = f.parentElement;
    for (let i = 0; n && i < 5; i++, n = n.parentElement) {
      const sub = pick(Array.from(n.querySelectorAll('button[type="submit"], input[type="submit"]'))
        .filter(su ? go : ok));
      if (sub) return { form: null, button: sub, kind: 4 };
    }
    n = f.parentElement;
    for (let i = 0; n && i < 5; i++, n = n.parentElement) {
      const btns = Array.from(n.querySelectorAll('button')).filter((b) => shown(b) && go(b));
      if (btns.length === 1) return { form: null, button: btns[0], kind: 4 };
      if (btns.length > 1) break;
    }
    return { form: null, button: null, kind: 0 };
  };
  // Where a form submission goes: the submitter's formaction/formmethod when it sets them, else the form's. Read
  // through the prototypes' getters, so that a field named "action" or "method" cannot stand in for them.
  const destination = (form, btn) => {
    let action = A(B.formAction, form, []);
    let method = A(B.formMethod, form, []);
    if (btn) {
      const isBtn = btn instanceof B.Button;
      if (A(isBtn ? B.btnForm : B.inpForm, btn, []) === form) {
        if (attr(btn, 'formaction')) action = A(isBtn ? B.btnAction : B.inpAction, btn, []);
        if (attr(btn, 'formmethod')) method = A(isBtn ? B.btnMethod : B.inpMethod, btn, []);
      }
    }
    let o = 'null';
    try { o = A(B.urlOrigin, new B.URL(action, doc.baseURI), []); } catch (e) { o = 'null'; }
    return { ok: listed(o), get: method !== 'post' }; // the getters give the method in lower case
  };
  // Paseo's snapshot names an input without an aria-label, label, title or placeholder by its value: give every
  // field vaultd fills an aria-label first, so that no snapshot can show what was filled. The mark lets vaultd's
  // clear function find every field it filled (and the copies a page makes with cloneNode) after the fill.
  const named = (f, label) => {
    if (!(f.getAttribute('aria-label') || '').trim()) A(B.setAttr, f, ['aria-label', label]);
    A(B.setAttr, f, [CFG.m, '']);
  };
  const fire = (f, e) => A(B.dispatch, f, [e]);
  // Every init dictionary below (and the decryption's parameters) has no prototype (SR-C I1): the browser reads each
  // member of the dictionary's type, inherited ones too, so a getter the page put on Object.prototype under the name
  // of a member left out (isComposing, composed...) would run with the dictionary, and so the value, in hand.
  // Pointer events on a control, at the centre of its box: a real mouse press. clientX/clientY from the rect, rounded.
  const mouse = (f, types) => {
    const r = A(B.getRect, f, []);
    const x = Math.round(r.left + r.width / 2);
    const y = Math.round(r.top + r.height / 2);
    for (let i = 0; i < types.length; i++) {
      fire(f, new B.MouseEvent(types[i], { __proto__: null, bubbles: true, cancelable: true, button: 0, view: win, clientX: x, clientY: y }));
    }
  };
  // Imitates a Cmd+V paste into f: a pointer into the field, the Meta/v key chord (no character of the value), the
  // whole value through the native setter, a paste ClipboardEvent + insertFromPaste input, change, blur. The value
  // reaches the page through the setter and the paste/input events, as any real paste does (never through a key event).
  // It checks the deadline first and right before the setter (EF4): a late round puts no value in.
  const fill = async (f, v) => {
    onTime();
    mouse(f, ['mousedown', 'mouseup', 'click']);
    A(B.focus, f, []);
    const synthetic = doc.activeElement !== f; // a background document: focus() did not move the focus
    if (synthetic) {
      fire(f, new B.FocusEvent('focus'));
      fire(f, new B.FocusEvent('focusin', { __proto__: null, bubbles: true }));
    }
    await wait(rnd(40, 120));
    fire(f, new B.KeyboardEvent('keydown', { __proto__: null, key: 'Meta', code: 'MetaLeft', keyCode: 91, metaKey: true, bubbles: true, cancelable: true }));
    await wait(rnd(20, 60));
    fire(f, new B.KeyboardEvent('keydown', { __proto__: null, key: 'v', code: 'KeyV', keyCode: 86, metaKey: true, bubbles: true, cancelable: true }));
    onTime(); // the pauses above may have outlived the deadline: the value goes in only on time
    setV(f, v);
    if (native(B.ClipboardEvent) && native(B.DataTransfer) && native(B.setData)) {
      const dt = new B.DataTransfer();
      A(B.setData, dt, ['text/plain', v]);
      fire(f, new B.ClipboardEvent('paste', { __proto__: null, bubbles: true, cancelable: true, clipboardData: dt }));
    }
    fire(f, new B.InputEvent('beforeinput', { __proto__: null, bubbles: true, cancelable: true, inputType: 'insertFromPaste', data: v }));
    fire(f, new B.InputEvent('input', { __proto__: null, bubbles: true, inputType: 'insertFromPaste', data: v }));
    if (getV(f) !== v) setV(f, v);
    await wait(rnd(20, 60));
    fire(f, new B.KeyboardEvent('keyup', { __proto__: null, key: 'v', code: 'KeyV', keyCode: 86, bubbles: true }));
    fire(f, new B.KeyboardEvent('keyup', { __proto__: null, key: 'Meta', code: 'MetaLeft', keyCode: 91, bubbles: true }));
    fire(f, new B.Event('change', { __proto__: null, bubbles: true }));
    A(B.blur, f, []);
    if (synthetic) {
      fire(f, new B.FocusEvent('blur'));
      fire(f, new B.FocusEvent('focusout', { __proto__: null, bubbles: true }));
    }
  };
  // Removes the copies a page keeps in attributes: the value attribute (React mirrors a controlled input's value
  // there) and every data-* attribute but the mark (input-mask helpers keep the previous value there).
  const strip = (f) => {
    A(B.attrNames, f, []).forEach((n) => {
      if (n === 'value' || (n.startsWith('data-') && n !== CFG.m)) A(B.removeAttr, f, [n]);
    });
  };
  // Empties a field (the page hears it: input, change); when the page puts a value back (a framework restoring its
  // state), empties it once more without events. Then strips the copies, also when the field was already empty.
  // quiet: no events at all (after a native POST, below: the page must not take the emptied fields for the person's).
  const empty = (f, quiet) => {
    if (getV(f) !== '') {
      setV(f, '');
      if (!quiet) {
        fire(f, new B.Event('input', { __proto__: null, bubbles: true }));
        fire(f, new B.Event('change', { __proto__: null, bubbles: true }));
        if (getV(f) !== '') setV(f, '');
      }
    }
    strip(f);
  };
  // Base64 to bytes with the natives taken above only.
  const b64 = (s) => {
    const bin = A(B.atob, win, [s]);
    const out = new B.Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = A(B.charCodeAt, bin, [i]);
    return out;
  };
  // A value of the drop file: an own, non-empty string, else null (never read through the prototype chain).
  const field = (c, name) => (A(B.hasOwn, c, [name]) && typeof c[name] === 'string' && c[name] !== '' ? c[name] : null);

  // ---- sign-up rule (sign-up mode only; docs/PROTOCOL.md §9.6 "Sign-up mode") ----
  // Groups: the shown password fields of one form, or, without a form, of one container (the nearest of a field's 5
  // ancestors that holds a shown control that is not a field's adornment). Each group is judged; exactly one that
  // passes is the sign-up form (none: the first group's refusal, or no_password when every group was refused as a
  // login form and a registration form without a password field shows, EF2 F13; several: many_forms). A group is
  // refused for 3 or more password fields (many_passwords), a current-password one (autocomplete, or its words:
  // current_password; a field marked "new-password" only by the words a person reads, never its id or name, EF1 F5; one
  // marked "current-password" whose id or name reads as a sign-up likewise, EF2 F12; a lone one marked so by its
  // autocomplete only on a form that is plainly a sign-up is not, in sign-up mode, EF5 F23), one that already holds a
  // value (password_filled), change-password words on a heading or the submit control (change_password), a form whose
  // action leaves the allowed origins (form_action). It passes as a new/repeat pair (two password fields); it is refused
  // as a login form (login_form) when every submit control of the group reads as a log-in; it passes when its submit
  // control reads as a sign-up and no control of the group reads as a log-in; else when a heading reads as a sign-up,
  // or the page's path does, or a password field is "new-password" (for the login mode's check, not beside a log-in
  // heading or a forgotten-password link: loginSigns); else no_evidence. The method is checked only when the browser
  // sends the form (a single-page app's form is GET by default and its script sends it).
  const CTLS = 'button, input[type="submit"], input[type="button"], input[type="image"], [role="button"]';
  const container = (f) => {
    let n = f.parentElement;
    for (let i = 0; n && i < 5; i++, n = n.parentElement) {
      if (qsa(n, CTLS).some((b) => shown(b) && !adornment(b, [f]))) return n;
    }
    return f.parentElement || doc.body;
  };
  const headings = (scope) => {
    const own = qsa(scope, 'h1, h2, h3, h4, legend, [role="heading"]').filter(shown).map((h) => words(h.textContent));
    if (own.length) return own;
    const before = Array.from(doc.querySelectorAll('h1, h2, h3, h4, [role="heading"]')).filter((h) => shown(h) &&
      (h.compareDocumentPosition(scope) & Node.DOCUMENT_POSITION_FOLLOWING));
    return before.length ? [words(before[before.length - 1].textContent)] : [];
  };
  const signupPath = () => {
    try {
      let p = win.top.location.pathname + ' ' + win.top.location.hash;
      try { p = decodeURIComponent(p); } catch (e) { /* as it is */ }
      return reads(RX.signupPath, [words(p)]);
    } catch (e) {
      return false;
    }
  };
  const loginLike = (b) => reads(RX.triggerText, ctlWords(b)) && !reads(RX.signup, ctlWords(b)) &&
    !reads(RX.signupStop, ctlWords(b));
  // A login form may mark its password field "new-password" to keep the browser's autofill away (FX-V's risk of SR-A
  // L6): when that is a group's only sign-up evidence, a heading that reads as a log-in or a shown link or control of
  // the group that reads as a forgotten password (forgotPassword) tells a login form, which a registration form does
  // not carry. Read by the login mode's check only.
  const loginSigns = (scope, heads) => reads(RX.triggerText, heads) ||
    qsa(scope, 'a, ' + CTLS).some((b) => shown(b) && reads(RX.forgotPassword, ctlWords(b)));
  // What a group's controls, headings and path say: 'login' when every submit control (without one, every control)
  // reads as a log-in and none as a sign-up; 'signup' when the submit control reads as a sign-up and no control reads
  // as a log-in, or a heading or the page's path reads as a sign-up, or a password field is "new-password" (forLogin:
  // without loginSigns, and only in a login's first round: EF5, R1 R-c, a password step that follows a login step the
  // site took, a bank's "new-password" field beside a "Next" button, is no sign-up for that alone); else 'login'
  // when a control reads as a log-in, '' when nothing does.
  const evidence = (scope, pws, sub, heads, forLogin) => {
    const ctls = qsa(scope, CTLS).filter((b) => shown(b) && !adornment(b, pws));
    const subs = qsa(scope, SUBMITS).filter((b) => shown(b) && !adornment(b, pws));
    const sends = subs.length ? subs : ctls;
    if (sends.length && sends.every((b) => reads(RX.triggerText, ctlWords(b)) && !reads(RX.signup, ctlWords(b)))) {
      return 'login';
    }
    const anyLogin = ctls.some(loginLike);
    if (sub.button && reads(RX.signup, ctlWords(sub.button)) && !anyLogin) return 'signup';
    if (reads(RX.signup, heads) || signupPath()) return 'signup';
    if (pws.some((p) => tokens(p).includes('new-password')) && !(forLogin && (CFG.r > 1 || loginSigns(scope, heads)))) {
      return 'signup';
    }
    return anyLogin ? 'login' : '';
  };
  // The words a person reads for a field: its labels, aria-label and placeholder; not its id or name, which only the
  // site's code reads.
  const readWords = (f) => {
    const out = [words(getA(f, 'placeholder')), words(getA(f, 'aria-label'))];
    Array.from(f.labels || []).forEach((l) => out.push(words(l.textContent)));
    (getA(f, 'aria-labelledby') || '').split(/\s+/).forEach((id) => {
      const l = id ? doc.getElementById(id) : null;
      if (l) out.push(words(l.textContent));
    });
    return out;
  };
  // A current-password field: autocomplete "current-password", or its words reading so; for a field the page marks
  // "new-password", only the words a person reads (a site may name its sign-up field "current-password", EF1 F5). A
  // field marked "current-password" whose own id or name reads as a sign-up ("new-account-password": a forum's sign-up
  // form, EF2 F12) is current only by the words a person reads; its group still needs the sign-up rule's evidence.
  const codeSignup = (p) => reads(RX.signup, [words(getA(p, 'id')), words(getA(p, 'name'))]);
  const currentField = (p) => {
    const t = tokens(p);
    if (t.includes('current-password') && !codeSignup(p)) return true;
    return reads(RX.currentPassword, t.includes('new-password') || t.includes('current-password') ? readWords(p) :
      labelWords(p));
  };
  // The top page's title (the form may be in a frame, as for its path), in words; '' when unreadable.
  const titleWords = () => {
    try { return words(win.top.document.title); } catch (e) { return ''; }
  };
  // A lone password field of a sign-up mode's group that is "current-password" by its autocomplete only (no word of it,
  // its id and name included, reads as a current password) on a form that is plainly a sign-up (EF5, bench F23: a site
  // that marks its sign-up's only password field so): the control a person would press to send it reads as a sign-up
  // and no control of the group as a log-in; the top page's path or title reads as a sign-up and its title not only as
  // a log-in; no heading of the group reads as a log-in and no link or control of the page as a forgotten password.
  // The login mode's check never asks: there such a field stays the current password.
  const plainSignup = (scope, pws) => {
    const p = pws[0];
    if (pws.length !== 1 || !tokens(p).includes('current-password') || reads(RX.currentPassword, labelWords(p))) {
      return false;
    }
    const sub = submitter(p, pws, true);
    if (!sub.button || !reads(RX.signup, ctlWords(sub.button))) return false;
    if (qsa(scope, CTLS).some((b) => shown(b) && !adornment(b, pws) && loginLike(b))) return false;
    const title = titleWords();
    if (!signupPath() && !reads(RX.signup, [title])) return false;
    if (reads(RX.triggerText, [title]) && !reads(RX.signup, [title])) return false;
    if (reads(RX.triggerText, headings(scope))) return false;
    return !Array.from(doc.querySelectorAll('a, ' + CTLS)).some((b) => shown(b) &&
      reads(RX.forgotPassword, ctlWords(b)));
  };
  // ev: the group passed on positive evidence, not only as a new/repeat pair (the login mode refuses it, SR-A L6);
  // forLogin: the login mode's check asks.
  const judge = (scope, pws, forLogin) => {
    const no = (d) => ({ a: 'no_signup_form', d });
    if (pws.length >= 3) return no('many_passwords');
    if (pws.some(currentField) && (forLogin || !plainSignup(scope, pws))) return no('current_password');
    if (pws.some((p) => getV(p) !== '')) return no('password_filled');
    const sub = submitter(pws[0], pws, true);
    const heads = headings(scope);
    if (reads(RX.changePassword, heads) || (sub.button && reads(RX.changePassword, ctlWords(sub.button)))) {
      return no('change_password');
    }
    if (sub.form && !destination(sub.form, sub.kind === 1 ? sub.button : null).ok) return no('form_action');
    const e = evidence(scope, pws, sub, heads, forLogin);
    const ok = { a: 'ok', d: '', scope, pws, ev: e === 'signup' };
    if (pws.length === 2 || e === 'signup') return ok;
    return no(e === 'login' ? 'login_form' : 'no_evidence');
  };
  // A shown form with no shown password field that reads as a registration: a text-like field that is no search
  // field, a submit control that reads as a sign-up (not as signupStop) and no heading that reads as signupStop (a
  // newsletter). The site makes the password itself (an e-mail-only registration beside a login form, EF2 F13).
  const passwordless = () => Array.from(doc.querySelectorAll('form')).some((form) => shown(form) &&
    !qsa(form, 'input[type="password"]').some(shown) &&
    qsa(form, 'input').some((f) => shown(f) && textLike(f) && !isSearch(f)) &&
    !reads(RX.signupStop, headings(form)) &&
    qsa(form, SUBMITS).some((b) => shown(b) && reads(RX.signup, ctlWords(b)) && !reads(RX.signupStop, ctlWords(b))));
  const signupForm = () => {
    const groups = new Map();
    shownPasswords().forEach((f) => {
      const k = f.form || container(f);
      if (!groups.has(k)) groups.set(k, []);
      groups.get(k).push(f);
    });
    if (groups.size === 0) return { a: 'no_signup_form', d: 'no_password' };
    const passed = [];
    let first = null;
    let logins = true; // every group was refused as a login form
    groups.forEach((pws, scope) => {
      const j = judge(scope, pws);
      if (j.a === 'ok') passed.push(j);
      else {
        if (!first) first = j;
        if (j.d !== 'current_password' && j.d !== 'login_form') logins = false;
      }
    });
    if (passed.length > 1) return { a: 'no_signup_form', d: 'many_forms' };
    if (passed.length) return passed[0];
    // Only login forms ask for a password, and a registration form beside them asks for none (the site makes the
    // password): no_password, as on a page with no password field.
    return logins && passwordless() ? { a: 'no_signup_form', d: 'no_password' } : first;
  };
  // Logins are compared with only the builtins taken above: surrounding whitespace aside, ASCII letters in either case.
  const isWs = (c) => c === 32 || c === 9 || c === 10 || c === 12 || c === 13 || c === 160;
  const span = (s) => {
    let i = 0;
    let j = s.length;
    while (i < j && isWs(A(B.charCodeAt, s, [i]))) i++;
    while (j > i && isWs(A(B.charCodeAt, s, [j - 1]))) j--;
    return [i, j];
  };
  const fold = (c) => (c >= 65 && c <= 90 ? c + 32 : c);
  const sameLogin = (a, b) => {
    const [i, j] = span(a);
    const [k, l] = span(b);
    if (j - i !== l - k) return false;
    for (let n = 0; n < j - i; n++) {
      if (fold(A(B.charCodeAt, a, [i + n])) !== fold(A(B.charCodeAt, b, [k + n]))) return false;
    }
    return true;
  };
  // The pre-check's login hash: 32-bit FNV-1a over the same folded UTF-16 code units (Go: paseo.loginHash).
  const loginHash = (s) => {
    const [i, j] = span(s);
    let h = 0x811c9dc5;
    for (let n = i; n < j; n++) {
      h = (h ^ fold(A(B.charCodeAt, s, [n]))) >>> 0;
      h = (h + (h << 1) + (h << 4) + (h << 7) + (h << 8) + (h << 24)) >>> 0;
    }
    return h;
  };
  const hasAt = (s) => {
    for (let i = 0; i < s.length; i++) if (A(B.charCodeAt, s, [i]) === 64) return true;
    return false;
  };
  // The login field of the sign-up form for a login (eq tells a field's value is the login; mail: it has an "@"),
  // among shown, text-like fields of the scope that are no search and no name, address or birthday field: one that
  // already holds the login; else autocomplete "username"; else, for an e-mail, an e-mail field (type=email,
  // autocomplete email, mailField words), for a username a field whose words read as a username (userField) that is
  // no e-mail field; else none (nothing to fill). {f, fill} or {mismatch}: the field holds another value.
  const personal = /^(?:given-name|family-name|name|additional-name|honorific-|nickname|organization|street-address|address-|postal-code|country|bday|sex|cc-)/;
  const mailish = (f) => (getA(f, 'type') || '').toLowerCase() === 'email' || tokens(f).includes('email') ||
    reads(RX.mailField, labelWords(f));
  const loginFor = (scope, eq, mail) => {
    const all = qsa(scope, 'input').filter((f) => shown(f) && textLike(f) && !isSearch(f) &&
      !tokens(f).some((t) => personal.test(t)));
    const held = all.find((f) => getV(f) !== '' && eq(getV(f)));
    if (held) return { f: held, fill: false };
    const f = all.find((g) => tokens(g).includes('username')) ||
      (mail ? all.find(mailish) : all.find((g) => !mailish(g) && reads(RX.userField, labelWords(g))));
    if (!f) return { f: null, fill: false };
    if (getV(f) !== '') return { mismatch: true };
    return visible(f) ? { f, fill: true } : { f: null, fill: false };
  };
  // The password against a field's constraints, as the browser would judge them: "" when it fits, else the detail.
  const fits = (f, v) => {
    if (f.minLength > 0 && v.length < f.minLength) return 'min_length';
    if (f.maxLength >= 0 && v.length > f.maxLength) return 'max_length';
    const src = getA(f, 'pattern');
    if (src) {
      let re = null;
      try { re = new B.RegExp('^(?:' + src + ')$', 'v'); } catch (e) {
        try { re = new B.RegExp('^(?:' + src + ')$', 'u'); } catch (e2) { re = null; } // invalid: ignored, as browsers do
      }
      if (re && A(B.exec, re, [v]) === null) return 'pattern';
    }
    return '';
  };
  // The rules of the password fields for the generator: the largest minlength, the smallest maxlength, the first
  // pattern and passwordrules attribute.
  const rulesOf = (pws) => {
    const r = { min: 0, max: 0, pattern: '', rules: '' };
    pws.forEach((f) => {
      if (f.minLength > r.min) r.min = f.minLength;
      if (f.maxLength > 0 && (r.max === 0 || f.maxLength < r.max)) r.max = f.maxLength;
      if (!r.pattern) r.pattern = getA(f, 'pattern') || '';
      if (!r.rules) r.rules = getA(f, 'passwordrules') || '';
    });
    return r;
  };
  // ---- END sign-up rule ----

  let pwRound = true;
  if (SIGNUP) {
    const answer = (a, d, r) => {
      dropRealm();
      return r ? { a, d: d || '', r } : { a, d: d || '' };
    };
    if (!allowed()) {
      if (!CHECK) put('wrong_site');
      return answer('wrong_site');
    }
    if (!intact) {
      if (!CHECK) put('error', { d: 'page_builtins' });
      return answer('tampered');
    }
    const g = signupForm();
    if (g.a !== 'ok') return answer(g.a, g.d);
    if (!visible(g.pws[0])) return answer('no_signup_form', 'no_fields');
    if (CHECK) {
      if (typeof CFG.h === 'number' && loginFor(g.scope, (v) => loginHash(v) === CFG.h, CFG.e === true).mismatch) {
        return answer('login_mismatch');
      }
      return answer('ok', '', rulesOf(g.pws));
    }
  } else {
    if (!allowed()) { dropRealm(); put('wrong_site'); return 'wrong_site'; }
    if (!intact) { dropRealm(); put('error', { d: 'page_builtins' }); return 'tampered'; }
  }
  // A sign-up or password-change form is never filled by a login (v1.1.8): a visible password field for a new password
  // (autocomplete "new-password") whose form (without one, the document) also shows a name field (autocomplete
  // given-name, family-name, name) or another password field. "new-password" alone does not count: some login forms
  // carry it to keep the browser's autofill away. An unknown login sent in round 1 can bring such a form up.
  // v1.4 (SR-A L6): nor the group of the password field the login would fill when the sign-up rule takes it on
  // positive evidence (a sign-up submit control and no log-in control, or, unless every submit control reads as a
  // log-in, a sign-up heading or path, or, in round 1 only, "new-password" with no log-in heading and no
  // forgotten-password link beside it): a one-field registration form. A login form that carries "new-password" and a
  // log-in button, heading or forgotten-password link still fills, and so does a password step in round 2 that has
  // nothing but "new-password" (EF5, R1 R-c).
  const signup = () => {
    const pwsShown = Array.from(doc.querySelectorAll('input[type="password"]')).filter(visible);
    if (pwsShown.some((p) => {
      if (!tokens(p).includes('new-password')) return false;
      const near = (p.form ? qsa(p.form, 'input') : Array.from(doc.querySelectorAll('input'))).filter((f) => f !== p && visible(f));
      return near.some((f) => (getA(f, 'type') || '').toLowerCase() === 'password' ||
        tokens(f).some((t) => t === 'given-name' || t === 'family-name' || t === 'name'));
    })) return true;
    const p = findPassword();
    if (!p) return false;
    const scope = p.form || container(p);
    const j = judge(scope, shownPasswords().filter((f) => (f.form || container(f)) === scope), true);
    return j.a === 'ok' && j.ev;
  };
  if (!SIGNUP) {
    if (signup()) { dropRealm(); return 'signup'; }
    const pw0 = findPassword();
    const login0 = findLogin(pw0);
    if (!pw0 && !login0) { dropRealm(); return 'no_fields'; }
    pwRound = !!pw0;
  }
  // The round's deadline (EF4): CFG.t ms from here, by the clock taken above (a clock that fails: already passed).
  if (typeof CFG.t === 'number' && CFG.t >= 0) {
    try { end = A(B.now, clock, []) + CFG.t; } catch (e) { end = -Infinity; }
  }

  const topDoc = win.top.document; // readable: allowed() required a same-origin top
  const inp = topDoc.createElement('input');
  inp.type = 'file';
  A(B.setAttr, inp, ['aria-label', CFG.l]);
  inp.tabIndex = -1;
  // Off-screen but with a box and no opacity 0: Paseo's snapshot gives refs only to such elements.
  inp.style.cssText = 'position:fixed;left:-10000px;top:0;width:2px;height:2px;';
  // First in the body: Paseo's snapshot is cut after ~1500 nodes, so an element at the end of a long page gets no ref.
  const host = topDoc.body || topDoc.documentElement;
  host.insertBefore(inp, host.firstChild);
  A(B.listen, inp, ['change', async () => {
    const file = inp.files && inp.files[0];
    inp.remove();
    if (!file) { put('error'); return; }
    let raw;
    try { raw = A(B.parse, win.JSON, [await file.text()]); } catch (e) { put('error'); return; }
    put('received');
    const set = [];
    // What was filled and every marked field (copies a page made with cloneNode carry the mark). References to the
    // fields are kept for that, never the values.
    const touched = () => new Set([...set, ...doc.querySelectorAll('[' + CFG.m + ']')]);
    const wipe = () => touched().forEach((f) => { try { empty(f); } catch (e2) { /* ignore */ } });
    let l = false; // the login was filled
    let p = false; // a password was filled
    let clicked = false; // the submit control was clicked (or requestSubmit called)
    try {
      if (!allowed()) { put('wrong_site'); return; }
      onTime(); // a drop file read after the round's deadline (a page busy past it) is never decrypted
      // The key and the plain text pass only through awaits that run no page code (quiet).
      const kp = A(B.importKey, subtle, ['raw', b64(CFG.k), 'AES-GCM', false, ['decrypt']]);
      if (!quiet(kp)) { put('error', { d: 'page_builtins' }); return; }
      const key = await kp;
      const dp = A(B.decrypt, subtle, [{ __proto__: null, name: 'AES-GCM', iv: b64(raw.iv) }, key, b64(raw.ct)]);
      if (!quiet(dp)) { put('error', { d: 'page_builtins' }); return; }
      const pt = await dp;
      raw = null;
      const dec = new B.TextDecoder();
      let c = A(B.parse, win.JSON, [A(B.decode, dec, [pt])]);
      if (!allowed()) { c = null; put('wrong_site'); return; }
      const u = field(c, 'u');
      const pv = pwRound ? field(c, 'p') : null;
      c = null;
      if (pwRound && pv === null) { put('error'); return; } // a password round's drop file always has one
      let pw = null;
      let login = null;
      let pws = []; // the password fields filled
      // What each field was filled with, for the one refill below (EF6), by its index in set: a table without a
      // prototype, never a Map, whose methods are the page's (SR-D L2); overwritten in the finally.
      const given = { __proto__: null };
      if (SIGNUP) {
        // The sign-up rule once more, now that the values exist: the page may have changed since the arm.
        const g = signupForm();
        if (g.a !== 'ok') { put(g.a, { d: g.d }); return; }
        const us = u === null ? null : A(B.decode, dec, [b64(u)]);
        const lf = us === null ? { f: null, fill: false } : loginFor(g.scope, (v) => sameLogin(v, us), hasAt(us));
        if (lf.mismatch) { put('login_mismatch'); return; }
        const pvs = A(B.decode, dec, [b64(pv)]);
        for (let i = 0; i < g.pws.length; i++) {
          const d = fits(g.pws[i], pvs);
          if (d) { put('password_rules', { d }); return; }
        }
        if (lf.fill) {
          named(lf.f, 'Login');
          await fill(lf.f, us);
          given[set.length] = us;
          set.push(lf.f);
          l = true;
          login = lf.f;
        }
        // The new password, then its repeat (a repeat field the page enables only after the first: up to 1 s).
        for (let i = 0; i < g.pws.length; i++) {
          const f = g.pws[i];
          for (let t = 0; t < 10 && !visible(f); t++) await wait(100);
          if (!visible(f)) { wipe(); put('not_accepted', { d: 'field_disabled', l, p }); return; }
          named(f, i === 0 ? 'Password' : 'Repeat password');
          await fill(f, pvs);
          given[set.length] = pvs;
          set.push(f);
          pws.push(f);
          p = true;
        }
        pw = g.pws[0];
      } else {
        if (signup()) { put('no_submit', { d: 'signup' }); return; } // the page turned into a sign-up form meanwhile
        const pwSeen = findPassword();
        pw = pwRound ? pwSeen : null; // a login-only round leaves a password field that appeared alone
        if (pwRound && !pw) { put('no_fields'); return; }
        login = findLogin(pwSeen);
        if (login && u !== null && (CFG.r === 1 || !getV(login))) {
          named(login, 'Login');
          const lv = A(B.decode, dec, [b64(u)]);
          await fill(login, lv);
          given[set.length] = lv;
          set.push(login);
          l = true;
        }
        if (pw) {
          named(pw, 'Password');
          const v = A(B.decode, dec, [b64(pv)]);
          await fill(pw, v);
          given[set.length] = v;
          set.push(pw);
          pws = [pw];
          p = true;
        }
      }
      if (!l && !p) { put('no_fields'); return; }
      // A classic login leaves this document for the site's next page, and the browser may keep it in its
      // back-forward cache with the values in the fields: an agent going back in the tab vaultd hands over would find
      // them. When the document is hidden (the form's data went out with the submission before that), empty what was
      // filled.
      const filled = set.slice();
      A(B.listen, win, ['pagehide', () => {
        new Set([...filled, ...doc.querySelectorAll('[' + CFG.m + ']')]).forEach((f) => {
          try { empty(f); } catch (e2) { /* ignore */ }
        });
        filled.length = 0;
      }, { once: true }]);
      // The page re-renders: a field it did not take is empty again (a value it reformatted counts), or gone; a
      // password field that holds a value of another length than the one filled (a script that cut or changed it:
      // the site would keep another password than the record) did not take it either (EF6). Lengths and emptiness
      // only: no value is read out of a field.
      const held = (i) => {
        const f = set[i];
        if (!f.isConnected) return false;
        const now = getV(f);
        return now !== '' && (!isPassword(f) || now.length === given[i].length);
      };
      const took = () => {
        for (let i = 0; i < set.length; i++) if (!held(i)) return false;
        return true;
      };
      // EF6 (bench F27): a framework that reset a field (a late mount, a re-render from its own state) gets the value
      // once more, the same paste imitation, into each field still in the page that lost it, and the gap again. The
      // one refill of the round: a field still empty or changed after it is not_accepted/value_reset, nothing sent.
      let refilled = false;
      const keep = async () => {
        if (took()) return true;
        if (refilled || !set.every((f) => f.isConnected && visible(f))) return false;
        refilled = true;
        for (let i = 0; i < set.length; i++) if (!held(i)) await fill(set[i], given[i]);
        await wait(rnd(600, 900));
        return took();
      };
      await wait(rnd(600, 900)); // the gap the real login had before "Dalej", randomised (never fixed)
      if (!await keep()) { wipe(); put('not_accepted', { d: 'value_reset', l, p }); return; }
      const target = pw || login;
      let sub = submitter(target, set);
      if (sub.button) {
        // A control that is replaced meanwhile (a re-render) is found again.
        for (let i = 0; i < 20; i++) {
          if (!sub.button.isConnected) sub = submitter(target, set);
          if (!sub.button || enabled(sub.button)) break;
          await wait(100);
        }
        if (sub.button && !sub.button.isConnected) sub = submitter(target, set);
        if (sub.button && !enabled(sub.button)) { wipe(); put('not_accepted', { d: 'button_disabled', l, p }); return; }
        if (!await keep()) { wipe(); put('not_accepted', { d: 'value_reset', l, p }); return; }
        if (sub.button && !sub.button.isConnected) sub = submitter(target, set);
        if (sub.button && !enabled(sub.button)) { wipe(); put('not_accepted', { d: 'button_disabled', l, p }); return; }
      }
      // The last check of the deadline (EF4): from here to the click nothing awaits.
      onTime();
      if (!allowed()) { wipe(); put('wrong_site', { l, p }); return; }
      let natively = false; // a native POST to an allowed origin went through: the browser built its entry list
      if (sub.form) {
        if (sub.kind === 3 && !B.requestSubmit) { wipe(); put('no_submit', { l, p }); return; }
        const btn = sub.kind === 1 ? sub.button : null;
        const dest = destination(sub.form, btn);
        if (!dest.ok) { wipe(); put('wrong_site', { d: 'form_action', l, p }); return; }
        // The browser would refuse an invalid form (a required field left empty) without sending anything: say so
        // instead of "submitted". Only where the browser validates: a submit control's click and requestSubmit.
        const validates = sub.kind === 3 || (sub.kind === 1 && !attr(sub.button, 'formnovalidate'));
        if (validates && !attr(sub.form, 'novalidate') && !A(B.checkValidity, sub.form, [])) {
          wipe();
          put('not_accepted', { d: 'form_invalid', l, p });
          return;
        }
        // The last word before the browser sends: a listener on the window runs after the page's own submit
        // handlers. A submission the page does not take over itself must still go to an allowed origin, by POST.
        const last = (e) => {
          if (A(B.target, e, []) !== sub.form) return; // another form of the page: keep listening for ours
          A(B.unlisten, win, ['submit', last]);
          if (A(B.prevented, e, [])) return;
          const now = destination(sub.form, (B.submitter ? A(B.submitter, e, []) : null) || btn);
          if (now.ok && !now.get) { natively = true; seen(); return; }
          A(B.preventDefault, e, []);
          wipe();
          // SR-D L3: the page's own submit handlers ran before this listener and may have sent the form (a fetch that
          // never prevents the default): a sign-up says so (submitted, with the detail), never "nothing sent".
          const d = now.ok ? 'form_method' : 'form_action';
          put(SIGNUP ? 'submitted' : now.ok ? 'no_submit' : 'wrong_site', { d, l, p });
        };
        A(B.listen, win, ['submit', last]);
        stamp(set.length, l ? login : null);
        put('submitted', { l, p });
        clicked = true;
        if (sub.button) { mouse(sub.button, ['mousedown', 'mouseup']); A(B.click, sub.button, []); }
        else A(B.requestSubmit, sub.form, []);
      } else if (sub.button) {
        // No form to check: the page's own script decides where the values go.
        stamp(set.length, l ? login : null);
        put('submitted', { l, p });
        clicked = true;
        mouse(sub.button, ['mousedown', 'mouseup']);
        A(B.click, sub.button, []);
      } else {
        wipe();
        put('no_submit', { l, p });
        return;
      }
      // Right after the click. The copies in attributes are never submitted: strip them now. After a native POST the
      // filled fields are no longer needed either (the browser built the entry list during the click): they are
      // emptied without events (EF2, bench F8/F9). The page stays until the next one commits, and its validators, armed
      // by the submit, would read an input event on an emptied field as the person's and mark it invalid; a receiver
      // whose probe reads that waiting document (Camoufox evaluates there, Paseo waits for the commit) would take the
      // mark for the site's answer (field_error, rejected) to a form the site took.
      touched().forEach((f) => { try { strip(f); } catch (e2) { /* ignore */ } });
      if (natively) touched().forEach((f) => { try { empty(f, true); } catch (e2) { /* ignore */ } });
      // Still in the same task (vaultd cannot read the slot in between), after the microtasks the click queued (a
      // framework's state update): a submission never changes a password field's type, a visibility toggle does.
      await null;
      await null;
      if (p && !natively && pws.some((f) => !isPassword(f))) {
        wipe();
        // A sign-up's control was clicked and the page's handlers ran (a wizard that sent the form and reuses the
        // field for its next step): submitted, with the detail, never "nothing sent" (SR-D L3).
        put(SIGNUP ? 'submitted' : 'not_accepted', { d: 'wrong_control', l, p });
      }
    } catch (e) {
      wipe();
      // A late round (EF4) stopped before it sent: the fields it filled are emptied. A sign-up whose control was
      // clicked may have gone out: say so, never "nothing sent".
      if (e === LATE) put('late', { d: lateWhy, l, p });
      else if (e === GONE) put('error', { d: 'page_builtins', l, p });
      else if (SIGNUP && clicked) put('submitted', { l, p, d: 'page_error' });
      else put('error');
    } finally {
      for (let i = 0; i < set.length; i++) given[i] = '';
      set.length = 0;
    }
  }, { once: true }]);
  put('armed');
  if (SIGNUP) return { a: 'armed_signup', d: '' };
  return pwRound ? 'armed_password' : 'armed';
}

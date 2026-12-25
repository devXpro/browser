() => {
  // vaultd's login opener (docs/PROTOCOL.md §9.6, the step before round 1). vaultd writes CFG: the allowed origins (o),
  // the word lists of js/words.json (w) and whether it may click (c). It never sees or handles a login value: it runs
  // before vaultd uploads anything, reads no field's value and writes none. It answers one word:
  //   wrong_site  the top page is not on an allowed origin;
  //   ready       a visible fillable password field, or a login field by the field rule below (shared with arm.js),
  //               in the top document or else in a same-origin frame (depth <= 3);
  //   closed      not ready, and c is false;
  //   clicked     not ready, c is true, and exactly one login control was found and clicked (a pop-up login);
  //   none / many not ready, c is true, and no login control / more than one was found (nothing clicked).
  // A login control is a visible a, button, [role=button], [role=link], input[type=button|submit], div, span or li
  // whose own label (text, aria-label, title, value; lower case, whitespace collapsed, at most 40 characters) reads
  // as a log-in (triggerText) or whose code attributes do (triggerAttr: id, class, name, data-*, aria-controls, an
  // a[href]'s path, search and hash, as words), and whose label and attributes match no stop word (stop: log out, sign
  // up, forgot password, social providers, passkeys...). Never a candidate: a div/span/li with a longer text (a page
  // wrapper), anything inside or holding a link to another origin or a submit control of a form that posts to another
  // origin, an element that holds two separate candidate controls (a menu around two login links), an element that
  // holds an iframe (the wrapper of an embedded login widget). Controls are looked for in the top document only.
  // Candidates that hold one another are one control; the innermost element is clicked with pointer events, as arm.js
  // clicks a button.
  'use strict';
  const CFG = __VAULTD_CFG__;
  let doc = document;
  let win = doc.defaultView;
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

  toFormDoc(window);
  if (!allowed()) return 'wrong_site';
  if (findPassword() || findLogin(null)) return 'ready';
  if (CFG.c !== true) return 'closed';

  const MAX = 40;
  const label = (s) => String(s || '').toLowerCase().replace(/\s+/g, ' ').trim();
  // An URL's origin is allowed (a same-page "#..." resolves to the page itself); a javascript: URL runs in the page.
  const okURL = (u) => {
    try {
      const url = new win.URL(u, doc.baseURI);
      return url.protocol === 'javascript:' || listed(url.origin);
    } catch (e) {
      return false;
    }
  };
  const attrWords = (e) => {
    const out = ['id', 'class', 'name', 'aria-controls'].map((n) => words(getA(e, n)));
    (win.Element.prototype.getAttributeNames.call(e) || []).forEach((n) => {
      if (n.startsWith('data-')) out.push(words(getA(e, n)));
    });
    if (e.tagName === 'A' && getA(e, 'href') !== null) {
      try {
        const url = new win.URL(getA(e, 'href'), doc.baseURI);
        out.push(words(url.pathname + ' ' + url.search + ' ' + url.hash));
      } catch (err) { /* no URL: no words */ }
    }
    return out;
  };
  // A link to another origin, or a submit control of a form that posts to another origin: a click would leave.
  const leaves = (e) => {
    if (e.tagName === 'A' && getA(e, 'href') !== null && !okURL(getA(e, 'href'))) return true;
    const t = (getA(e, 'type') || '').toLowerCase();
    const submits = (e.tagName === 'BUTTON' && (t === '' || t === 'submit')) ||
      (e.tagName === 'INPUT' && (t === 'submit' || t === 'image'));
    if (submits && e.form) {
      const action = getA(e, 'formaction') || getA(e.form, 'action') || doc.baseURI;
      if (!okURL(action)) return true;
    }
    return false;
  };
  const CONTROL = 'a, button, [role="button"], [role="link"], input[type="button"], input[type="submit"]';
  const GENERIC = { DIV: true, SPAN: true, LI: true };
  const candidate = (e) => {
    const text = label(e.textContent);
    if (GENERIC[e.tagName] && text.length > MAX) return false;
    const labels = [text, label(getA(e, 'aria-label')), label(getA(e, 'title'))];
    if (e.tagName === 'INPUT') labels.push(label(getA(e, 'value')));
    const attrs = attrWords(e);
    const byText = labels.some((s) => s !== '' && s.length <= MAX && RX.triggerText.test(s));
    if (!byText && !reads(RX.triggerAttr, attrs)) return false;
    if (reads(RX.stop, labels) || reads(RX.stop, attrs)) return false;
    if (leaves(e) || qsa(e, 'a[href], button, input').some(leaves)) return false;
    if (qsa(e, 'iframe').length > 0) return false;
    let n = e.parentElement;
    for (; n; n = n.parentElement) if (leaves(n)) return false;
    return shown(e);
  };
  let cands = qsa(doc.body || doc.documentElement, CONTROL + ', div, span, li').filter(candidate);
  // An element holding two candidate controls that do not hold each other is a container (a menu), not a control.
  cands = cands.filter((e) => {
    const inner = cands.filter((d) => d !== e && e.contains(d) && d.matches(CONTROL));
    return !inner.some((x) => inner.some((y) => x !== y && !x.contains(y) && !y.contains(x)));
  });
  // Candidates that hold one another are one control: grouped by their outermost candidate.
  const groups = new Map();
  cands.forEach((e) => {
    let top = e;
    cands.forEach((d) => { if (d !== top && d.contains(top)) top = d; });
    if (!groups.has(top)) groups.set(top, []);
    groups.get(top).push(e);
  });
  if (groups.size === 0) return 'none';
  if (groups.size > 1) return 'many';
  const members = [...groups.values()][0];
  const target = members.find((e) => !members.some((d) => d !== e && e.contains(d)));
  const r = target.getBoundingClientRect();
  const x = Math.round(r.left + r.width / 2);
  const y = Math.round(r.top + r.height / 2);
  ['mousedown', 'mouseup'].forEach((type) => {
    target.dispatchEvent(new win.MouseEvent(type, { bubbles: true, cancelable: true, button: 0, view: win, clientX: x, clientY: y }));
  });
  target.click();
  return 'clicked';
}

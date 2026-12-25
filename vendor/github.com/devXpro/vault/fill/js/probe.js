() => {
  // Classifies the page after a fill, in the page and its same-origin frames. Booleans only:
  //   o    the top page is on an allowed origin;
  //   pw   a password field is visible;
  //   otp  a one-time-code field is visible (a field vaultd filled never counts: a numeric login looks like one),
  //        or a row of 4-8 digit boxes (a code entered box by box);
  //   lg   a field vaultd filled (the mark CFG.m) that is not a password field is still visible;
  //   err  a field vaultd filled is visible and marked invalid (aria-invalid="true");
  //   kept a field vaultd filled is still in a document, visible or not;
  //   rs   the top document has finished loading (readyState "complete");
  //   mv   the top page moved since the fill function submitted: the address it stored right before (a property of
  //        the top window named by the mark) is missing (a new document) or differs (a navigation, an SPA route
  //        change); false without CFG.m.
  const CFG = __VAULTD_CFG__;
  const out = { o: false, pw: false, otp: false, lg: false, err: false, kept: false, rs: false, mv: false };
  try { out.o = CFG.o.includes(window.location.origin); } catch (e) { out.o = false; }
  try { out.rs = window.document.readyState === 'complete'; } catch (e) { out.rs = false; }
  if (CFG.m) {
    try {
      const at = window[CFG.m];
      out.mv = typeof at !== 'string' || at !== window.location.href;
    } catch (e) { out.mv = false; }
  }
  // As the field rule's shown(): an ancestor below the body whose overflow is not visible and whose box has no width or
  // height clips the field to nothing (a step not opened yet).
  const visible = (w, f) => {
    if (!f || f.disabled) return false;
    const st = w.getComputedStyle(f);
    if (st.visibility === 'hidden' || st.display === 'none') return false;
    if (f.getClientRects().length === 0) return false;
    for (let a = f.parentElement; a && a !== w.document.body; a = a.parentElement) {
      const s = w.getComputedStyle(a);
      if (s.overflowX === 'visible' && s.overflowY === 'visible') continue;
      const r = a.getBoundingClientRect();
      if (r.width < 1 || r.height < 1) return false;
    }
    return true;
  };
  const scan = (w, depth) => {
    let doc;
    try { doc = w.document; } catch (e) { return; }
    if (!doc) return;
    const inputs = Array.from(doc.querySelectorAll('input')).filter((f) => visible(w, f));
    if (inputs.some((f) => (f.getAttribute('type') || '').toLowerCase() === 'password')) out.pw = true;
    const otp = inputs.filter((f) => {
      if (CFG.m && f.hasAttribute(CFG.m)) return false;
      const ac = (f.getAttribute('autocomplete') || '').toLowerCase();
      if (ac.split(/\s+/).includes('one-time-code')) return true;
      const t = (f.getAttribute('type') || 'text').toLowerCase();
      const im = (f.getAttribute('inputmode') || '').toLowerCase();
      const ml = parseInt(f.getAttribute('maxlength') || '0', 10);
      return (t === 'text' || t === 'tel' || t === 'number') && (im === 'numeric' || t === 'number' || t === 'tel') &&
        ml > 0 && ml <= 8;
    });
    if (otp.length > 0) out.otp = true;
    // A code entered box by box: an element (a box's parent or grandparent) whose visible inputs are 4 to 8 unmarked
    // digit boxes (type tel or number, inputmode numeric, or maxlength 1), even without maxlength or autocomplete.
    const box = (f) => {
      if (CFG.m && f.hasAttribute(CFG.m)) return false;
      const t = (f.getAttribute('type') || 'text').toLowerCase();
      const im = (f.getAttribute('inputmode') || '').toLowerCase();
      return t === 'tel' || t === 'number' || ((t === 'text' || t === '') &&
        (im === 'numeric' || f.getAttribute('maxlength') === '1'));
    };
    inputs.filter(box).forEach((f) => {
      for (let a = f.parentElement, i = 0; a && i < 2 && !out.otp; a = a.parentElement, i++) {
        const own = inputs.filter((g) => a.contains(g));
        if (own.length >= 4 && own.length <= 8 && own.every(box)) out.otp = true;
      }
    });
    if (CFG.m) {
      const marked = Array.from(doc.querySelectorAll('input[' + CFG.m + ']'));
      if (marked.length > 0) out.kept = true;
      const shown = marked.filter((f) => visible(w, f));
      if (shown.some((f) => (f.getAttribute('type') || '').toLowerCase() !== 'password')) out.lg = true;
      if (shown.some((f) => (f.getAttribute('aria-invalid') || '').toLowerCase() === 'true')) out.err = true;
    }
    if (depth < 3) {
      for (let i = 0; i < w.frames.length; i++) scan(w.frames[i], depth + 1);
    }
  };
  scan(window, 0);
  return out;
}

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
  //        change); false without CFG.m;
  //   cap  a challenge shows (a captcha: the site wants a person before it goes on, v1.4): a visible frame of a
  //        challenge provider (reCAPTCHA, hCaptcha, Turnstile, Arkose; never the invisible reCAPTCHA's badge); a
  //        visible, empty box of a widget's size around a challenge's response field (a provider that draws its frame
  //        in a closed shadow root); or a shown busy region (aria-busy) holding a challenge's frame or response field,
  //        shown or not ("verifying your request"). Page structure only: frame addresses, aria-busy, the providers'
  //        response fields.
  const CFG = __VAULTD_CFG__;
  const out = { o: false, pw: false, otp: false, lg: false, err: false, kept: false, rs: false, mv: false, cap: false };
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
  // A challenge provider's frame by its address; the invisible reCAPTCHA's anchor (its badge) is none.
  const challengeFrame = (doc, f) => {
    let u = null;
    try { u = new URL(f.getAttribute('src') || '', doc.baseURI); } catch (e) { return false; }
    const h = u.hostname;
    if (h === 'www.google.com' || h === 'www.recaptcha.net' || h === 'recaptcha.google.com') {
      return u.pathname.startsWith('/recaptcha/') &&
        !(u.pathname.includes('/anchor') && u.searchParams.get('size') === 'invisible');
    }
    return h === 'challenges.cloudflare.com' || h === 'hcaptcha.com' || h.endsWith('.hcaptcha.com') ||
      h === 'arkoselabs.com' || h.endsWith('.arkoselabs.com') || h.endsWith('.funcaptcha.com');
  };
  // A challenge's response field: g-recaptcha-response, h-captcha-response, cf-turnstile-response, fc-token, captcha.
  const responseName = /captcha|turnstile|^fc-token$/i;
  // A widget's box: at least 40 by 20 pixels, not parked above or left of the page (a hidden pop-up's place).
  const widgetSized = (w, e) => {
    const r = e.getBoundingClientRect();
    return r.width >= 40 && r.height >= 20 && r.bottom + w.scrollY > 0 && r.right + w.scrollX > 0;
  };
  const challenge = (w, doc) => {
    const badge = (e) => !!e.closest('.grecaptcha-badge');
    const frames = Array.from(doc.querySelectorAll('iframe')).filter((f) => challengeFrame(doc, f) && !badge(f));
    if (frames.some((f) => visible(w, f) && widgetSized(w, f))) return true;
    const fields = Array.from(doc.querySelectorAll('input[type="hidden"], textarea')).filter((f) => !badge(f) &&
      (responseName.test(f.getAttribute('name') || '') || responseName.test(f.id || '')));
    const controls = 'input:not([type="hidden"]), select, textarea, button';
    if (fields.some((f) => {
      const box = f.parentElement;
      return !!box && box !== doc.body && visible(w, box) && widgetSized(w, box) &&
        (box.textContent || '').trim() === '' && !Array.from(box.querySelectorAll(controls)).some((c) => visible(w, c));
    })) return true;
    return Array.from(doc.querySelectorAll('[aria-busy="true"]')).some((b) => visible(w, b) &&
      (frames.some((f) => b.contains(f)) || fields.some((f) => b.contains(f))));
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
    if (!out.cap && challenge(w, doc)) out.cap = true;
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

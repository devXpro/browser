() => {
  // Classifies the page after a fill, in the page and its same-origin frames. Booleans only:
  //   o    the top page is on an allowed origin;
  //   pw   a password field is visible;
  //   otp  a one-time-code field is visible (a field vaultd filled never counts: a numeric login looks like one),
  //        or a row of 4-8 digit boxes (a code entered box by box);
  //   lg   a field vaultd filled (the mark CFG.m) that is not a password field is still visible;
  //   err  a field vaultd filled is visible and marked invalid (aria-invalid="true", or the class "is-invalid" that
  //        Bootstrap-style forms set, v1.4 EF3);
  //   fe   a visible text-like field (text, email, tel, number or no type; no search field) vaultd did not fill is
  //        marked invalid (as err): after a login step, the step shown again on a new page with its own login field
  //        marked (v1.4, EF2: "couldn't find that username"); after a sign-up, a field the agent filled that the site
  //        refused (EF3: "username is not available");
  //   kept a field vaultd filled is still in a document, visible or not;
  //   rs   the top document has finished loading (readyState "complete");
  //   mv   the top page moved since the fill function submitted: the address it stored right before (a property of
  //        the top window named by the mark) is missing (a new document) or differs (a navigation, an SPA route
  //        change); false without CFG.m;
  //   cap  a challenge shows (a captcha: the site wants a person before it goes on, v1.4): a visible frame of a
  //        challenge provider (reCAPTCHA, hCaptcha, Turnstile, Arkose; never the invisible reCAPTCHA's badge); a
  //        visible, empty box of a widget's size around a challenge's response field (a provider that draws its frame
  //        in a closed shadow root); or a shown busy region (aria-busy) holding a challenge's frame or response field,
  //        shown or not ("verifying your request"). Only an unsolved one counts (v1.4, EF3): a response field that
  //        holds the provider's token is solved, and so is a frame whose widget (the nearest of its 4 ancestors that
  //        holds a response field) holds a solved one. Page structure only: frame addresses, aria-busy, the providers'
  //        response fields and whether they are empty (never their value). Or (v1.4, EF5, bench F24) the site's message
  //        that its challenge refused the send: a shown element marked as an error message (role alert, aria-live
  //        assertive, or a class or id that reads as an error, a danger, an invalid value or a validation) that holds
  //        no link, control or frame and whose text, at most 300 characters, names a challenge as a whole word
  //        (captcha, reCAPTCHA, hCaptcha, капча, robot, robotem, Roboter, робот; never "роботи" or "roboty", works:
  //        SR-C L4, SR-D I3):
  //        "there was an error validating recaptcha" beside a form that only an invisible
  //        challenge's badge guards (a notice that the site is protected by one carries links, a cookie banner its
  //        buttons).
  // With the word lists (CFG.w, js/words.json; vaultd passes them to a sign-up's watch since v1.4 EF2, to every watch
  // since EF6), one more (EF8, bench F33):
  //   es   a new document since the send (the fill function's stamp, the property named by the mark, is missing) that
  //        came with an HTTP error status (its navigation's responseStatus is 400 or more, where the browser tells it:
  //        Chromium and Firefox do): an interim answer (a 429 rate limit's challenge page that posts the form again
  //        once it passes), never the site's answer to the login; the stamped document's own status predates the send
  //        and says nothing (EF8, SR-D L1: a single-page app served with a 404 that logs in with fetch);
  // and two more (EF6, bench F27), from what the fill function stored on the top window at the send (arm.js's stamp:
  // page structure only):
  //   nq   no request of the page completed since the send: the fill function's observers counted none (false when it
  //        stored nothing, could not observe, or saw one; a native submission counts as one);
  //   st   the send changed nothing the probe sees: every field the fill filled (as many as it stored) is still shown,
  //        enabled, holding a value and not marked invalid; no field the fill did not fill is marked invalid (fe), no
  //        challenge shows (cap), and no error message shows (a shown element marked as one, as cap's message rule
  //        reads them, with a text of at most 300 characters);
  // in a login's watch (CFG.l, EF6) two more:
  //   ls   the site's login step again: no password field is visible, no log-out control is in the page, and a
  //        visible, writable, empty text-like field is the login field the fill filled (its mark, or the same id, name,
  //        type and autocomplete it stored, when they name it by more than its type: a step drawn anew; bench F25);
  //   lo   logged out: no password field is visible, a shown link or control reads as a log-in (not as a sign-up or a
  //        stop word), and no log-out control is in the page (as ac reads one; bench F20's class);
  //   ck   a challenge came up after the send (EF7, bench F34): a request to a challenge provider completed since (the
  //        fill function's observers), or the documents hold more frames of a challenge provider (by their address)
  //        than at the send;
  //   em   the site's error message (EF7, SR-D L1): a shown element marked as one (as cap's message rule reads them),
  //        with a box of some size and a text of at most 300 characters that names no challenge ("Incorrect password"
  //        beside a challenge drawn only after it: the site refused the password);
  // and in a sign-up's watch (without CFG.l) five more:
  //   bd   a bare answer, not a page (EF7, bench F36): the top document is not HTML (its contentType is not text/html
  //        or application/xhtml+xml: the browser shows a JSON or text answer as such), or its body holds nothing but
  //        that raw text (one or more pre elements and empty ones, or a lone text that reads as JSON), no link, control,
  //        image or frame;
  //   rz   the form reset (EF6, bench F28): a password field is visible, every visible one is empty, none of them in
  //        a login form or a password change form (as li and ac read them), and so is every visible, enabled text-like
  //        field (text, e-mail, tel, no type) of their groups (at least one), the e-mail the agent typed too; nothing
  //        marked invalid (err, fe), no challenge, no error message (as st);
  //   li   every visible password field is one the fill did not fill, in a login form: alone in its form (without
  //        one, its container) and not "new-password", and the group's submit controls all read as a log-in, or, none
  //        of them reading as a sign-up, the field is "current-password" (its id or name not reading as a sign-up), a
  //        link or control of the group reads as a forgotten password, or its heading as a log-in (a site that
  //        answers a sign-up with its login page: "confirm your e-mail, then log in");
  //   nx   no password field is visible and a further sign-up step is: a visible, writable field the fill did not
  //        fill, a text-like one (no e-mail or search field) or a select, in a form (without one, a container) whose
  //        submit controls (without one, its controls) or heading read as a sign-up and none of whose controls reads
  //        as a log-in (a username, a birth date: the site wants more before it makes the account); or (EF4, bench
  //        F21) such a text-like field left empty in a group whose every shown submit control is disabled until the
  //        person completes it (a username and an age confirmation before "Get started", in words that say no sign-up);
  //   ac   the logged-in account page (v1.4, EF3): a password field is visible, every visible one is a field the fill
  //        did not fill in a password change form (its form, without one its container, shows two or more password
  //        fields, one of them current by its autocomplete or the words a person reads, or the group's heading or a
  //        submit control reads as a password change), and a log-out control (a link or a control whose label, or a
  //        link whose path, reads as a log-out; shown or in a closed menu) is in the page (a site that answers a
  //        sign-up with the new account's page: "your account was created", a profile and a change-password form).
  const CFG = __VAULTD_CFG__;
  const out = { o: false, pw: false, otp: false, lg: false, err: false, kept: false, rs: false, mv: false, cap: false,
    fe: false };
  const W = CFG.w && typeof CFG.w === 'object' ? CFG.w : null;
  const LOGIN = !!W && CFG.l === true; // a login's watch (EF6); with W and without it, a sign-up's
  if (W) {
    out.es = false;
    out.nq = false;
    out.st = false;
    if (LOGIN) {
      out.ls = false;
      out.lo = false;
      out.ck = false;
      out.em = false;
    } else {
      out.bd = false;
      out.li = false;
      out.nx = false;
      out.ac = false;
      out.rz = false;
    }
  }
  try { out.o = CFG.o.includes(window.location.origin); } catch (e) { out.o = false; }
  try { out.rs = window.document.readyState === 'complete'; } catch (e) { out.rs = false; }
  if (CFG.m) {
    try {
      const at = window[CFG.m];
      out.mv = typeof at !== 'string' || at !== window.location.href;
    } catch (e) { out.mv = false; }
  }
  // As the field rule's shown(): an ancestor below the body whose overflow is not visible and whose box has no width or
  // height clips the field to nothing (a step not opened yet). visible() also wants it enabled.
  const visible = (w, f) => !!f && !f.disabled && shown(w, f);
  const shown = (w, f) => {
    if (!f) return false;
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
    const all = Array.from(doc.querySelectorAll('input[type="hidden"], textarea')).filter((f) => !badge(f) &&
      (responseName.test(f.getAttribute('name') || '') || responseName.test(f.id || '')));
    // Solved (EF3): the provider put its token in the response field; a frame's widget is the nearest of its 4
    // ancestors below the body that holds a response field.
    const token = (f) => f.value !== '';
    const solved = (e) => {
      for (let a = e.parentElement, i = 0; a && a !== doc.body && i < 4; a = a.parentElement, i++) {
        const own = all.filter((f) => a.contains(f));
        if (own.length) return own.some(token);
      }
      return false;
    };
    const frames = Array.from(doc.querySelectorAll('iframe')).filter((f) => challengeFrame(doc, f) && !badge(f) &&
      !solved(f));
    if (frames.some((f) => visible(w, f) && widgetSized(w, f))) return true;
    const fields = all.filter((f) => !token(f));
    const controls = 'input:not([type="hidden"]), select, textarea, button';
    if (fields.some((f) => {
      const box = f.parentElement;
      return !!box && box !== doc.body && visible(w, box) && widgetSized(w, box) &&
        (box.textContent || '').trim() === '' && !Array.from(box.querySelectorAll(controls)).some((c) => visible(w, c));
    })) return true;
    return Array.from(doc.querySelectorAll('[aria-busy="true"]')).some((b) => visible(w, b) &&
      (frames.some((f) => b.contains(f)) || fields.some((f) => b.contains(f))));
  };
  // A message of the site that names a challenge (cap, EF5): marked as an error message, shown, short, without a link,
  // a control or a frame, not the badge's own.
  const MESSAGES = '[role="alert"], [aria-live="assertive"], [class*="error" i], [class*="danger" i], ' +
    '[class*="invalid" i], [class*="validation" i], [id*="error" i]';
  // As whole words, as js/words.json compares them (SR-C L4: "технічні роботи", "roboty serwisowe" are works).
  const challengeWords = new RegExp('(?<![\\p{L}\\p{N}])(?:(?:re|h)?captchas?|капч\\p{L}*|robot(?:em|er|s)?|робот(?:ом)?)' +
    '(?![\\p{L}\\p{N}])', 'iu');
  const refusal = (w, doc) => Array.from(doc.querySelectorAll(MESSAGES)).some((e) => {
    if (e.closest('.grecaptcha-badge, script, style, template')) return false;
    if (e.querySelector('a, button, input, select, textarea, iframe')) return false;
    const t = (e.textContent || '').trim();
    return t !== '' && t.length <= 300 && challengeWords.test(t) && shown(w, e);
  });
  // The word lists (li, nx, ac), compiled with flags "iu" and compared as words, as arm.js does; a missing list never
  // matches.
  const RX = {};
  ['triggerText', 'signup', 'signupStop', 'forgotPassword', 'searchField', 'mailField', 'currentPassword',
    'changePassword', 'logout'].forEach((k) => {
    RX[k] = new RegExp(W && typeof W[k] === 'string' ? W[k] : '(?!)', 'iu');
  });
  const words = (s) => String(s || '').replace(/([\p{Ll}\p{N}])(\p{Lu})/gu, '$1 $2').toLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, ' ').trim();
  const reads = (rx, list) => list.some((s) => s !== '' && rx.test(s));
  const tokens = (f) => (f.getAttribute('autocomplete') || '').toLowerCase().split(/\s+/);
  const CTLS = 'button, input[type="submit"], input[type="button"], input[type="image"], [role="button"]';
  const SUBMITS = 'button[type="submit"], input[type="submit"], input[type="image"], button:not([type])';
  const ctlWords = (b) => {
    const o = [words(b.textContent), words(b.getAttribute('aria-label')), words(b.getAttribute('title'))];
    if (b.tagName === 'INPUT') o.push(words(b.getAttribute('value')));
    return o;
  };
  const shownIn = (w, scope, sel) => Array.from(scope.querySelectorAll(sel)).filter((e) => shown(w, e));
  const loginLike = (b) => reads(RX.triggerText, ctlWords(b)) && !reads(RX.signup, ctlWords(b)) &&
    !reads(RX.signupStop, ctlWords(b));
  // A field's group: its form, else the nearest of its 5 ancestors holding a shown control that is no show/hide toggle
  // or social button (signupStop), else its parent.
  const group = (w, f) => {
    if (f.form) return f.form;
    let n = f.parentElement;
    for (let i = 0; n && i < 5; i++, n = n.parentElement) {
      if (shownIn(w, n, CTLS).some((b) => !reads(RX.signupStop, ctlWords(b)))) return n;
    }
    return f.parentElement || w.document.body;
  };
  // A group's own headings, else the nearest one before it.
  const headings = (w, doc, scope) => {
    const own = shownIn(w, scope, 'h1, h2, h3, h4, legend, [role="heading"]').map((h) => words(h.textContent));
    if (own.length) return own;
    const before = shownIn(w, doc, 'h1, h2, h3, h4, [role="heading"]').filter((h) =>
      h.compareDocumentPosition(scope) & Node.DOCUMENT_POSITION_FOLLOWING);
    return before.length ? [words(before[before.length - 1].textContent)] : [];
  };
  // li: a password field p (not the fill's) alone in a group that reads as a login form.
  const loginForm = (w, doc, p) => {
    const scope = group(w, p);
    if (tokens(p).includes('new-password') || shownIn(w, scope, 'input[type="password"]').length !== 1) return false;
    const subs = shownIn(w, scope, SUBMITS);
    if (subs.some((b) => reads(RX.signup, ctlWords(b)))) return false;
    if (subs.length && subs.every((b) => reads(RX.triggerText, ctlWords(b)))) return true;
    if (tokens(p).includes('current-password') &&
      !reads(RX.signup, [words(p.getAttribute('id')), words(p.getAttribute('name'))])) return true;
    if (shownIn(w, scope, 'a, ' + CTLS).some((b) => reads(RX.forgotPassword, ctlWords(b)))) return true;
    const heads = headings(w, doc, scope);
    return reads(RX.triggerText, heads) && !reads(RX.signup, heads);
  };
  // nx: a field the fill did not fill that a further sign-up step asks for (text-like but no e-mail or search field,
  // or a select), in a group that reads as a sign-up and has no log-in control.
  const stepField = (w, f) => {
    if ((CFG.m && f.hasAttribute(CFG.m)) || !visible(w, f) || f.readOnly) return false;
    if (f.tagName !== 'INPUT') return true;
    const t = (f.getAttribute('type') || 'text').toLowerCase();
    const own = ['name', 'id', 'placeholder', 'aria-label'].map((n) => words(f.getAttribute(n)));
    Array.from(f.labels || []).forEach((l) => own.push(words(l.textContent)));
    return ['text', 'tel', 'number', 'date', ''].includes(t) && !tokens(f).includes('email') &&
      !reads(RX.mailField, own) && !reads(RX.searchField, own) && !f.closest('[role="search"]');
  };
  const held = (b) => b.disabled || (b.getAttribute('aria-disabled') || '').toLowerCase() === 'true';
  const signupStep = (w, doc) => Array.from(doc.querySelectorAll('input, select')).some((f) => {
    if (!stepField(w, f)) return false;
    const scope = group(w, f);
    const ctls = shownIn(w, scope, CTLS);
    if (ctls.some(loginLike)) return false;
    const heads = headings(w, doc, scope);
    if (reads(RX.signupStop, heads)) return false;
    const subs = shownIn(w, scope, SUBMITS);
    return reads(RX.signup, heads) || (subs.length ? subs : ctls).some((b) => reads(RX.signup, ctlWords(b)) &&
      !reads(RX.signupStop, ctlWords(b))) || (f.tagName === 'INPUT' && f.value === '' && subs.length > 0 &&
      subs.every(held));
  });
  // ac: a password field p (not the fill's) in a password change form; a log-out control anywhere in a document.
  const readWords = (f) => {
    const o = [words(f.getAttribute('placeholder')), words(f.getAttribute('aria-label'))];
    Array.from(f.labels || []).forEach((l) => o.push(words(l.textContent)));
    return o;
  };
  const changeForm = (w, doc, p) => {
    const scope = group(w, p);
    const pws = shownIn(w, scope, 'input[type="password"]');
    if (pws.length < 2) return false;
    if (pws.some((f) => tokens(f).includes('current-password') || reads(RX.currentPassword, readWords(f)))) return true;
    return reads(RX.changePassword, headings(w, doc, scope)) ||
      shownIn(w, scope, SUBMITS).some((b) => reads(RX.changePassword, ctlWords(b)));
  };
  const logoutIn = (doc) => Array.from(doc.querySelectorAll('a, [role="menuitem"], ' + CTLS)).some((b) => {
    if (reads(RX.logout, ctlWords(b))) return true;
    if (b.tagName !== 'A' || !b.getAttribute('href')) return false;
    try { return reads(RX.logout, [words(new URL(b.getAttribute('href'), doc.baseURI).pathname)]); } catch (e) {
      return false;
    }
  });
  // A field marked invalid (err, fe): aria-invalid="true", or Bootstrap's class "is-invalid" (EF3).
  const invalid = (f) => (f.getAttribute('aria-invalid') || '').toLowerCase() === 'true' ||
    f.classList.contains('is-invalid');
  // An error message of the site (st, rz; EF6): shown, marked as one (cap's MESSAGES), with a short text.
  const message = (w, doc) => Array.from(doc.querySelectorAll(MESSAGES)).some((e) => {
    if (e.closest('.grecaptcha-badge, script, style, template')) return false;
    const t = (e.textContent || '').trim();
    return t !== '' && t.length <= 300 && shown(w, e);
  });
  // What arm.js stored on the top window at the send (EF6): a data property only, never a getter of the page.
  const stored = (name) => {
    try {
      const d = Object.getOwnPropertyDescriptor(window, CFG.m + name);
      return d && !d.get && !d.set ? d.value : undefined;
    } catch (e) {
      return undefined;
    }
  };
  const textLike = (f) => ['text', 'email', 'tel', ''].includes((f.getAttribute('type') || 'text').toLowerCase());
  // A challenge provider's address (ck), as arm.js's stamp counts its frames.
  const PROVIDER = new RegExp('^https://(?:(?:www\\.google\\.com|www\\.recaptcha\\.net|recaptcha\\.google\\.com)' +
    '/recaptcha/|(?:[a-z0-9-]+\\.)?hcaptcha\\.com/|challenges\\.cloudflare\\.com/|' +
    '(?:[a-z0-9-]+\\.)?(?:arkoselabs|funcaptcha)\\.com/)', 'i');
  // bd (EF7): the top document is a bare answer, not a page.
  const bare = () => {
    try {
      const d = window.document;
      const ct = String(d.contentType || '').toLowerCase();
      if (ct && ct !== 'text/html' && ct !== 'application/xhtml+xml') return true;
      const b = d.body;
      if (!b || b.querySelector('a, button, input, select, textarea, form, img, iframe, svg, video')) return false;
      const kids = Array.from(b.children).filter((e) => e.tagName !== 'SCRIPT' && e.tagName !== 'STYLE');
      const t = (b.textContent || '').trim();
      if (t === '') return false;
      if (kids.length === 0) return t[0] === '{' || t[0] === '[';
      return kids.some((e) => e.tagName === 'PRE') && kids.every((e) => e.tagName === 'PRE' ||
        (e.textContent || '').trim() === '');
    } catch (e) {
      return false;
    }
  };
  const empty = (f) => f.value === '';
  // The filled login field's id, name, type and autocomplete (ls); only one that names the field by more than its type.
  const sig = ((v) => (typeof v === 'string' && v.split('\n').some((x, i) => i !== 2 && x !== '') ? v : null))(
    CFG.m ? stored('-f') : undefined);
  const sigOf = (f) => ['id', 'name', 'type', 'autocomplete'].map((a) => f.getAttribute(a) || '').join('\n');
  let passwords = 0; // visible password fields (li, ac)
  let logins = 0; // of them, those not the fill's in a login form
  let changes = 0; // of them, those not the fill's in a password change form
  let logout = false; // a log-out control in a document (ac, lo)
  let said = false; // an error message shows (st, rz)
  let filled = 0; // fields the fill filled, in the documents (st)
  let intact = 0; // of them, those shown, enabled, holding a value and not marked invalid (st)
  let loginAgain = false; // ls before the password check
  let loginShown = false; // a shown log-in link or control (lo)
  let providers = 0; // frames of a challenge provider, by their address (ck)
  let siteError = false; // a shown error message of some size that names no challenge (em)
  let reset = true; // every visible password field and text-like field of their groups is empty (rz)
  let resetText = 0; // the text-like fields rz saw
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
    if (!out.cap && (challenge(w, doc) || refusal(w, doc))) out.cap = true;
    if (inputs.some((f) => !(CFG.m && f.hasAttribute(CFG.m)) && !f.closest('[role="search"]') &&
      ['text', 'email', 'tel', 'number', ''].includes((f.getAttribute('type') || 'text').toLowerCase()) &&
      invalid(f))) out.fe = true;
    if (CFG.m) {
      const marked = Array.from(doc.querySelectorAll('input[' + CFG.m + ']'));
      if (marked.length > 0) out.kept = true;
      const seen = marked.filter((f) => visible(w, f));
      if (seen.some((f) => (f.getAttribute('type') || '').toLowerCase() !== 'password')) out.lg = true;
      if (seen.some(invalid)) out.err = true;
      filled += marked.length;
      intact += seen.filter((f) => !empty(f) && !invalid(f)).length;
    }
    if (W) {
      if (!said && message(w, doc)) said = true;
      if (!logout && logoutIn(doc)) logout = true;
      const pws = inputs.filter((f) => (f.getAttribute('type') || '').toLowerCase() === 'password');
      if (LOGIN) {
        if (!siteError && Array.from(doc.querySelectorAll(MESSAGES)).some((e) => {
          if (e.closest('.grecaptcha-badge, script, style, template')) return false;
          const t = (e.textContent || '').trim();
          if (t === '' || t.length > 300 || challengeWords.test(t) || !shown(w, e)) return false;
          const r = e.getBoundingClientRect();
          return r.width >= 1 && r.height >= 1;
        })) siteError = true;
        Array.from(doc.querySelectorAll('iframe')).forEach((f) => {
          try { if (PROVIDER.test(new URL(f.getAttribute('src') || '', doc.baseURI).href)) providers++; } catch (e) {
            /* none */
          }
        });
        if (!loginAgain && inputs.some((f) => textLike(f) && !f.readOnly && empty(f) &&
          ((CFG.m && f.hasAttribute(CFG.m)) || (sig !== null && sigOf(f) === sig)))) loginAgain = true;
        if (!loginShown && shownIn(w, doc, 'a[href], ' + CTLS).some(loginLike)) loginShown = true;
      } else {
        pws.forEach((p) => {
          passwords++;
          if (!empty(p)) reset = false;
          shownIn(w, group(w, p), 'input').filter((f) => textLike(f) && !f.disabled).forEach((f) => {
            resetText++;
            if (!empty(f)) reset = false;
          });
          if (CFG.m && p.hasAttribute(CFG.m)) return;
          if (loginForm(w, doc, p)) logins++;
          if (changeForm(w, doc, p)) changes++;
        });
        if (!out.pw && !out.nx && signupStep(w, doc)) out.nx = true;
      }
    }
    if (depth < 3) {
      for (let i = 0; i < w.frames.length; i++) scan(w.frames[i], depth + 1);
    }
  };
  scan(window, 0);
  if (W) {
    try {
      const fresh = !!CFG.m && stored('') === undefined; // no stamp: a new document since the send
      const nav = fresh ? window.performance.getEntriesByType('navigation')[0] : null;
      out.es = !!nav && typeof nav.responseStatus === 'number' && nav.responseStatus >= 400;
    } catch (e) {
      out.es = false;
    }
    const n = CFG.m ? stored('-n') : undefined;
    out.nq = CFG.m ? stored('-q') === false : false;
    out.st = typeof n === 'number' && n > 0 && filled === n && intact === n && !out.fe && !out.cap && !said;
    if (LOGIN) {
      out.ls = loginAgain && !out.pw && !logout;
      out.lo = loginShown && !logout && !out.pw;
      const j = CFG.m ? stored('-j') : undefined;
      out.ck = !!CFG.m && (stored('-k') === true || (typeof j === 'number' && providers > j));
      out.em = siteError;
    } else {
      out.li = passwords > 0 && logins === passwords;
      out.nx = out.nx && !out.pw;
      out.ac = passwords > 0 && changes === passwords && logout;
      out.rz = passwords > 0 && reset && resetText > 0 && changes === 0 && logins === 0 && !out.err && !out.fe &&
        !out.cap && !said;
      out.bd = bare();
    }
  }
  return out;
}

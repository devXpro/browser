() => {
  // Empties, in the page and its same-origin frames, every field vaultd filled (the mark CFG.m, also on copies the
  // page made with cloneNode), every password field (hidden and disabled ones included) and every hidden input whose
  // name says it holds a password. vaultd runs it after every fill, whatever the outcome. When the page puts a value
  // back after the emptying (a framework restoring its state), it empties the field once more without events. It also
  // removes the copies a page keeps in attributes, from empty fields too: the value attribute (React mirrors a
  // controlled input's value there) and every data-* attribute but the mark (input-mask helpers keep the previous
  // value there). Returns how many fields it emptied or stripped.
  // First it sets the cancel mark (v1.4, EF4): the property <mark>-c of the top window. A fill function of this fill
  // that is still running (vaultd stopped waiting for it: a busy page, a failed call) checks it before it decrypts,
  // fills a field or sends, and then empties what it filled and stops.
  const CFG = __VAULTD_CFG__;
  if (CFG.m) {
    try { window[CFG.m + '-c'] = true; } catch (e) { /* ignore */ }
  }
  const secretName = /pass|pwd|secret/i;
  let n = 0;
  const scan = (w, depth) => {
    let doc;
    try { doc = w.document; } catch (e) { return; }
    if (!doc) return;
    const setter = Object.getOwnPropertyDescriptor(w.HTMLInputElement.prototype, 'value').set;
    const getter = Object.getOwnPropertyDescriptor(w.HTMLInputElement.prototype, 'value').get;
    const marked = CFG.m ? Array.from(doc.querySelectorAll('[' + CFG.m + ']')) : [];
    const passwords = Array.from(doc.querySelectorAll('input[type="password"]'));
    const hidden = Array.from(doc.querySelectorAll('input[type="hidden"]')).filter((f) =>
      secretName.test(f.getAttribute('name') || '') || secretName.test(f.id || '') ||
      /password/.test((f.getAttribute('autocomplete') || '').toLowerCase()));
    new Set([...marked, ...passwords, ...hidden]).forEach((f) => {
      if (!(f instanceof w.HTMLInputElement)) return;
      let done = false;
      if (getter.call(f) !== '') {
        setter.call(f, '');
        f.dispatchEvent(new w.Event('input', { bubbles: true }));
        f.dispatchEvent(new w.Event('change', { bubbles: true }));
        if (getter.call(f) !== '') setter.call(f, '');
        done = true;
      }
      f.getAttributeNames().forEach((a) => {
        if (a === 'value' || (a.startsWith('data-') && a !== CFG.m)) {
          f.removeAttribute(a);
          done = true;
        }
      });
      if (done) n++;
    });
    // The pristine frame arm.js may have left (its attribute: the mark + "-p").
    if (CFG.m) Array.from(doc.querySelectorAll('iframe[' + CFG.m + '-p]')).forEach((f) => f.remove());
    if (depth < 3) {
      for (let i = 0; i < w.frames.length; i++) scan(w.frames[i], depth + 1);
    }
  };
  scan(window, 0);
  return n;
}

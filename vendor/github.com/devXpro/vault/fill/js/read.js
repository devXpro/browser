() => {
  // Reads (and, once final, removes) the result slot of one fill round. Only a state word, two flags and a detail
  // code. With CFG.c (SR-C I3) it first sets the fill's cancel mark, the property <CFG.m>-c of the window, as clear.js
  // does: the page function checks it before it decrypts, so a slot still "armed" in the same evaluation stays so.
  const CFG = __VAULTD_CFG__;
  if (CFG.c === true && typeof CFG.m === 'string' && CFG.m) {
    try { window[CFG.m + '-c'] = true; } catch (e) { /* ignore */ }
  }
  let v = null;
  try { v = window[CFG.s] || null; } catch (e) { v = null; }
  if (!v) {
    try {
      const j = window.sessionStorage.getItem(CFG.s);
      if (j) v = JSON.parse(j);
    } catch (e) { v = null; }
  }
  if (v && !CFG.peek && v.s !== 'armed' && v.s !== 'received') {
    try { delete window[CFG.s]; } catch (e) { /* ignore */ }
    try { window.sessionStorage.removeItem(CFG.s); } catch (e) { /* ignore */ }
  }
  return v ? { s: String(v.s), l: !!v.l, p: !!v.p, d: typeof v.d === 'string' ? v.d : '' } :
    { s: 'none', l: false, p: false, d: '' };
}

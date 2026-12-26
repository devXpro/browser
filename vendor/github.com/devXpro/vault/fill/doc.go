// Package fill is the fill engine of the vault's receivers (docs/PROTOCOL.md §9.6): it fills a login form, or a
// sign-up form, in a browser tab with values the caller holds, sends it and watches how the page took it, through a
// Driver of seven browser operations. vaultd runs it over Paseo's agent MCP endpoint (its Paseo backend); a browser
// module runs it over a browser of its own.
//
// The method: page functions embedded here (js/open.js, arm.js, read.js, probe.js, clear.js and the word lists
// js/words.json) run in the page through Driver.Evaluate. arm.js adds a hidden file input, the engine uploads into it
// AES-256-GCM ciphertext of the values whose one-time key is only in arm.js's text, and arm.js decrypts, fills (as a
// password manager's paste) and sends. A login fills in a tab the engine opens next to the caller's tab (no script of
// the caller's pages ran in it or holds a reference to it) and hands that tab over after a login that went on (done,
// needs_code, login_sent) or waits for a person (captcha); a sign-up (Request.Mode ModeSignup) fills in the caller's
// own tab and leaves it there (docs/THREATS.md 4.20). Engine.Precheck looks at a sign-up's tab before any value exists.
//
// # What the engine guarantees
//
//   - No value travels in a Driver argument but Upload's data, and that is ciphertext: the login and the password
//     reach the page only through the upload, and its key only through the page function's text (Evaluate's fn). The
//     pre-check passes a hash of the login, never the login.
//   - Origin checks happen inside the page, at the moment of filling: arm.js fills only a document whose origin, and
//     whose top-level page's origin, are in Request.Origins, and sends only to them; the engine also checks the
//     caller tab's URL (Tabs) first and, before every login round, the fill tab's (Snapshot).
//   - Wipes: the upload's plaintext buffer and the key's bytes are overwritten after use; after every fill clear.js
//     empties every field the fill filled and every password field of the tab (twice when the first run fails); a
//     tab that could not be emptied, or whose URL carries the password, is never handed over (a sign-up's caller tab
//     is then closed). Fields are the caller's: it wipes them after Fill returns.
//   - No value reaches a field, and no form is sent, after the engine stopped waiting for a round (EF4): arm.js gets
//     the round's deadline (pageTime) and checks it, and the cancel mark clear.js sets, before it decrypts, before each
//     field and right before it sends; the engine waits for the round's result until that deadline has passed, and
//     a tab the upload may have reached is cleared (the mark set) before the fill returns, whenever it stopped waiting.
//   - It logs codes only (outcomes, details, error kinds), never a value, a URL or page text.
//   - One attempt: a form is sent at most once per round, at most two rounds (a login step, then a password step);
//     a sign-up is one round.
//
// # What every Driver must guarantee
//
//   - Its operations reach only the right caller's browser context and only the tab they name: the caller's tab of
//     the target and the tabs NewTab opened for this fill. Tabs lists only that context's tabs. Tab ids are stable for
//     the tab's life and match TabSyntax.
//   - Its operations are never exposed to an agent or to the page: no tool, no log, no event carries an Evaluate
//     function text (it holds the upload's key), Upload's data or anything a page function returned.
//   - It logs nothing of the arguments or results of an operation: no function text, no upload bytes, no snapshot,
//     no URL. Its errors carry kinds and codes only.
//   - Upload's bytes reach only the file input the ref names, in that tab; whatever the driver keeps of them outside
//     the page (a temporary file) is the driver's to delete (Releaser), never left behind.
//   - KindRefused is sticky: after the first refusal every later operation of the fill fails the same way without
//     reaching the browser.
//   - Snapshot shows the elements the engine needs, in Paseo's format (see Snapshot): an element whose box is on the
//     page, off-screen or not, has a ref, and an input that has an aria-label is named by it.
//   - Its browser keeps no value the fill submits: no password saving (nor an offer to save), no form history of text
//     fields, nothing in the profile that outlives the fill (docs/THREATS.md 4.2). Paseo's browser has no password
//     manager; a Chromium or Firefox (Camoufox) profile must run with both turned off, or it keeps the login, and
//     may keep the password, in a file the fill never clears.
//
// The receiver around the engine keeps the rest: who may fill (the opened envelope, the target binding), when, and
// the report. A driver adds what its browser needs (vaultd's Paseo driver: Paseo's owner socket, the agent, its
// workspace and the upload's file there).
package fill

package fill

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// The sign-up mode (docs/PROTOCOL.md §9.6 "Sign-up mode"). A sign-up fills the sign-up form in the caller's own tab: a
// sign-up is often multi-step and half filled by the agent, and a tab of the fill's own would lose that. arm.js runs
// there in sign-up mode (CFG.v "signup", without an element), the upload and the paste imitation are the login's, the
// form is sent at once, and the watch judges: password fields gone → signed_up, still there → signup_unclear. Once
// the form may have gone out the outcome is one of the two, never a "nothing sent" one (the record must stay whenever
// the site may hold the password). The caller's tab is emptied and stays; nothing is handed over.

// signupAnswer is arm.js's answer in sign-up mode: a word, a detail code and, from the pre-check, the rules.
type signupAnswer struct {
	A string     `json:"a"`
	D string     `json:"d"`
	R *pageRules `json:"r"`
}

// pageRules are the password fields' constraints as arm.js reads them.
type pageRules struct {
	Min     float64 `json:"min"`
	Max     float64 `json:"max"`
	Pattern string  `json:"pattern"`
	Rules   string  `json:"rules"`
}

// detail is the answer's detail code when it has the form of one, else def.
func (a signupAnswer) detail(def string) string {
	if detailCode.MatchString(a.D) {
		return a.D
	}
	return def
}

// evalSignup runs arm.js in sign-up mode, without an element (it finds the document itself), with cfg.
func (j *job) evalSignup(ctx context.Context, cfg map[string]any) (signupAnswer, error) {
	raw, err := j.eval(ctx, armJS, cfg, "")
	if err != nil {
		return signupAnswer{}, err
	}
	var a signupAnswer
	if json.Unmarshal(raw, &a) != nil {
		return signupAnswer{}, nil // no answer arm.js gives: no form
	}
	return a, nil
}

// failSignup is fail for a sign-up.
func failSignup(err error, step string) Result { return forSignup(fail(err, step)) }

// forSignup turns no_login_form (a stale ref) into no_signup_form: a sign-up never ends no_login_form.
func forSignup(r Result) Result {
	if r.Outcome == NoLoginForm {
		r.Outcome = NoSignupForm
	}
	return r
}

// nothingSent tells a sign-up's outcomes that say the form did not go out although the values may have reached the
// page: the page function or the engine refused before sending, the page never read the upload, or the page function
// stopped itself before sending once its deadline had passed (page_late, EF4). After the upload every other end (the
// browser stopped answering, refused a call, the tab went away, a deadline) may follow a sent form.
func nothingSent(r Result) bool {
	switch r.Outcome {
	case NotAccepted, PasswordRules, LoginMismatch, NoSignupForm, WrongSite:
		return true
	case BackendUnavailable:
		return r.Detail == "page_builtins"
	case Timeout:
		return r.Detail == "drop_unread" || r.Detail == "page_late"
	}
	return false
}

// fatal tells the errors of a call that end a fill whatever the page does.
func fatal(err error) bool {
	k := kindOf(err)
	return k == KindGone || k == KindUnavailable || k == kindDeadline || k == KindRefused
}

// runSignup is a sign-up: the caller's tab (step 1), its readiness, one round, one watch.
func (j *job) runSignup(ctx context.Context) Result {
	if _, r, ok := j.resolve(ctx); !ok {
		return r
	}
	j.tab = j.agentTab
	j.waitReady(ctx)
	if r, ok := j.signupRound(ctx); !ok {
		return r
	}
	res, _ := j.watch(ctx, true)
	return res
}

// signupRound arms the caller's tab in sign-up mode, hands the encrypted values over and reads what the page did; ok
// when the form went out (or may have: the page left the slot's session).
func (j *job) signupRound(ctx context.Context) (Result, bool) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return result(BackendUnavailable, "rand"), false
	}
	defer clear(key)
	pt := j.pageTime(ctx)
	cfg := map[string]any{
		"o": j.origins,
		"k": base64.StdEncoding.EncodeToString(key),
		"r": 1,
		"s": "__vd" + randHex(8),
		"l": "vault-drop-" + randHex(6),
		"m": j.mark,
		"w": words,
		"v": ModeSignup,
		"t": pt.Milliseconds(),
	}
	ans, err := j.evalSignup(ctx, cfg)
	if err != nil {
		if fatal(err) {
			return failSignup(err, "arm"), false
		}
		return result(NoSignupForm, "no_fields"), false
	}
	armedAt := time.Now() // the page's deadline is at most pt after it
	switch ans.A {
	case "armed_signup":
		j.armed = true
	case "wrong_site":
		return result(WrongSite, "arm"), false
	case "tampered":
		return result(BackendUnavailable, "page_builtins"), false
	case "no_signup_form":
		return result(NoSignupForm, ans.detail("no_evidence")), false
	default:
		return result(NoSignupForm, "no_fields"), false
	}
	s, err := j.snapshot(ctx)
	if err != nil {
		return failSignup(err, "snapshot"), false
	}
	drop := labelRef(s.Text, cfg["l"].(string))
	if drop == "" {
		return result(NoSignupForm, "no_drop"), false
	}
	if r, ok := j.handOver(ctx, key, drop, cfg, true); !ok {
		return forSignup(r), false
	}
	until := armedAt.Add(pt + lateMargin) // the page's own deadline has passed (pageTime)
	for {
		st := j.read(ctx, cfg, false)
		if r, ok, final := signupSlot(st); final {
			return r, ok
		}
		if time.Now().After(until) || !sleep(ctx, j.t.Step) {
			if st.S == "armed" {
				// The last read said the page never read the upload, but that read may have run in the page well before
				// it came back (SR-C I3): the cancel mark first, then one more read in the same evaluation.
				st = j.cancelRead(ctx, cfg)
				if st.S == "armed" {
					// Nothing was filled, and nothing will be: the page function checks the mark before it decrypts.
					return result(Timeout, "drop_unread"), false
				}
				if r, ok, final := signupSlot(st); final {
					return r, ok
				}
			}
			// The page took the values and never said what came of them: the form may have gone out. (Its deadline has
			// passed, so it sends nothing from now on; whether it sent before is unknown, so the record stays.)
			return result(SignupUnclear, "page_result"), false
		}
	}
}

// signupSlot maps a sign-up round's slot to its end: ok when the form went out (or may have: the page left the slot's
// session); final false while the page function is still at work (armed, received) or did not answer.
func signupSlot(st roundState) (res Result, ok, final bool) {
	switch st.S {
	case "submitted", "none":
		if st.S == "submitted" && (st.D == "wrong_control" || st.D == "form_method" || st.D == "form_action") {
			// SR-D L3: the control was clicked and the page's own handlers ran before the page function stopped the
			// form (a toggle's type change, a GET or off-site submission it prevented): the form may have gone out, so
			// signup_unclear with that detail, the record kept; the fields were emptied, so there is nothing to watch.
			return result(SignupUnclear, st.D), false, true
		}
		return Result{}, true, true
	case "late":
		// EF4: the page function outlived its deadline (or the clear's cancel mark): it emptied what it filled and sent
		// nothing.
		return result(Timeout, "page_late"), false, true
	case "not_accepted":
		return result(NotAccepted, st.detail("")), false, true
	case "wrong_site":
		return result(WrongSite, st.detail("page")), false, true
	case "no_fields":
		return result(NoSignupForm, "no_fields"), false, true
	case "no_submit":
		return result(NoSignupForm, st.detail("no_submit")), false, true
	case "no_signup_form":
		return result(NoSignupForm, st.detail("no_evidence")), false, true
	case "login_mismatch":
		return result(LoginMismatch, ""), false, true
	case "password_rules":
		return result(PasswordRules, st.detail("")), false, true
	case "error":
		if st.D == "page_builtins" {
			return result(BackendUnavailable, "page_builtins"), false, true
		}
		return result(NoSignupForm, st.detail("page_error")), false, true
	}
	return Result{}, false, false
}

// decideSignup maps a reading after a sign-up's round to its end (as decide does for a password round); ok false:
// keep watching. The password fields gone (another origin, a code step, nothing asked) is signed_up, and so is the new
// account's page (EF3: a password change form beside a log-out control, detail account); a field the fill touched
// marked invalid, a password field still shown, only the site's login form asking for one (EF2: its login page,
// detail login_page), a further sign-up step (EF2: detail next_step), a challenge (v1.4: the site wants a person
// before it takes the sign-up; detail captcha), or a page that never settled is signup_unclear. While the same
// document still shows a password field, only a field the fill touched marked invalid, the site's login form or the
// account page decide early (EF3); a field of the agent's part marked invalid beside a password field is field_error
// once the page moved or at the end, beside a challenge too. It never ends a sign-up with a login's outcome.
//
// EF7 (bench F36): a bare answer document after the send (JSON or text, not a page) is signup_unclear/raw_answer, never
// signed_up.
//
// EF6: the form shown again with every field empty, the agent's e-mail too, and no error is form_reset (bench F28:
// sites that make the account and empty the form without a word; still unclear, as a wrong signed_up costs more), and
// a form as the fill left it that nothing answered (no navigation, no request, no error) is no_effect at the end
// (bench F27: the site may never have got it; the record stays, as a request the fill function cannot see, over a
// socket or from a worker, may still have carried it).
func decideSignup(r reading, same int, early bool) (Result, bool) {
	// unclear is signup_unclear with detail d, or captcha when a challenge shows.
	unclear := func(d string) (Result, bool) {
		if r.Cap {
			d = "captcha"
		}
		return result(SignupUnclear, d), true
	}
	switch {
	case !r.O && r.Es && early:
		return Result{}, false // EF8 (SR-D I1): an interim answer on another origin: never signed_up
	case !r.O && r.Es:
		return result(SignupUnclear, "error_status"), true
	case !r.O:
		return result(SignedUp, "left_origin"), true
	case r.Err:
		return result(SignupUnclear, "field_error"), true
	case r.Pw && r.Ac && !r.Cap:
		// EF3 (the bench's F14): the site answered with the new account's page, logged in: its password fields are a
		// password change form (a current password beside a new pair), not the sign-up form again.
		return result(SignedUp, "account"), true
	case r.Pw && r.Li:
		// The site's login form asks for the password, not the sign-up form the fill sent: "confirm your e-mail, then
		// log in" after a sign-up it took, or "that e-mail is registered, log in" after one it refused. Never
		// signed_up, which would replace the unconfirmed records of the same site and login (one of them may hold the
		// password the site took).
		return unclear("login_page")
	case r.Pw && early && !r.Mv:
		// EF3 (the bench's F15): the same document still shows a password field, the fill's or a re-rendered copy whose
		// mark the page dropped: the site may be at work, or a navigation is pending (a browser that evaluates in the
		// waiting document, Camoufox, reads the old page until the next one commits). Only a new page or the end of the
		// watch decides.
		return Result{}, false
	case r.Pw && r.Fe:
		// EF3 (the bench's F17): a field the fill did not fill (the agent's part) is marked invalid beside the form
		// ("username is not available"): the site refused a field, also beside a challenge.
		return result(SignupUnclear, "field_error"), true
	case r.Pw && !r.Kept && early && r.Rz:
		// EF6 (bench F28): a new page shows the form again, every field empty and no error.
		return result(SignupUnclear, "form_reset"), true
	case r.Pw && !r.Kept && early:
		// A new page asks for a password: the sign-up form again (with an error).
		return unclear("asked_again")
	case r.Pw && early:
		return Result{}, false // the filled form is still shown: the site may be at work
	case r.Pw && r.Rz:
		return result(SignupUnclear, "form_reset"), true
	case r.Pw && r.unanswered():
		return result(SignupUnclear, "no_effect"), true
	case r.Pw:
		return unclear("form_stays")
	case r.Bd:
		// EF7 (bench F36): the send led to a bare answer, not a page (a JSON or text document: "Forbidden",
		// "success": false): never signed_up, whatever it says; the record stays.
		return result(SignupUnclear, "raw_answer"), true
	case r.Otp:
		return result(SignedUp, "code"), true
	case r.Nx:
		// The password went out on a step that is not the last: the site asks for more (a username, a birth date)
		// before it makes the account.
		return unclear("next_step")
	case r.Es && early:
		// EF8 (bench F33): an interim answer (an HTTP error status): the site has not said its word yet.
		return Result{}, false
	case r.Es:
		return unclear("error_status")
	case r.Cap && early:
		// The form is gone and a challenge shows ("verifying your request"): it may pass by itself, so the watch goes on.
		return Result{}, false
	case r.Cap:
		return unclear("")
	case early && (r.Mv || same >= sameDocDone):
		return result(SignedUp, ""), true
	case early:
		return Result{}, false
	case r.Rs || r.Mv:
		return result(SignedUp, ""), true
	default:
		return result(SignupUnclear, "watch"), true
	}
}

// finishSignup runs after every sign-up once a value may have reached the caller's tab (or arm.js armed it): it
// empties every field the fill touched and every password field there (clear.js, once more when the first run fails).
// The caller's tab stays, unless the clear could not run (it may still hold the password) or its URL carries the
// password (a page's script sent the form by GET; the outcome then is signup_unclear/form_method): then it is closed.
func (j *job) finishSignup(ctx context.Context, res *Result) {
	if j.tab == "" || !j.touched && !j.armed {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	cleared := j.clear(cctx)
	if !cleared {
		cleared = j.clear(cctx) // once more: a hiccup should not cost the caller its tab
	}
	// EF7 (SR-D I3): a bare answer document (raw_answer) is closed too: such a page may echo the posted fields, and
	// nothing on it is worth the agent's look.
	closeTab := !cleared || res.Outcome == SignupUnclear && res.Detail == "raw_answer"
	if cleared && j.touched {
		if carries, ok := j.urlCarriesValue(cctx); ok && carries {
			j.log.Warn("fill: the URL of the caller's sign-up tab carries a value; closed", "detail", "form_method")
			*res = result(SignupUnclear, "form_method")
			closeTab = true
		}
	}
	if !closeTab {
		return
	}
	if !cleared {
		j.log.Warn("fill: the caller's sign-up tab not cleared; closed", "detail", "clear_failed")
	}
	if err := j.closeTab(cctx, j.agentTab); err != nil {
		j.log.Warn("fill: the caller's sign-up tab not closed", "kind", string(kindOf(err)))
	}
}

// Precheck looks at a sign-up's tab before the phone is asked (§9.6 "Sign-up mode", the pre-check), within
// MaxPrecheck: the tab is the caller's, on an allowed origin; it shows a sign-up form arm.js would fill (the same rule,
// run with no value in the page: nothing is added to it); the form's login field is empty or holds req.Login
// (compared by loginHash, so the login travels in no driver argument); and it reads the password fields' rules. The
// answer's Outcome is "" when the tab passed.
func (e *Engine) Precheck(ctx context.Context, d Driver, req PrecheckRequest) PrecheckResult {
	if !TabSyntax.MatchString(req.Tab) {
		return precheckEnd(TargetGone, "bad_target")
	}
	ctx, cancel := context.WithTimeout(ctx, MaxPrecheck)
	defer cancel()
	dl, _ := ctx.Deadline()
	j := &job{t: e.Timings, log: e.log(), d: d, agentTab: req.Tab, origins: req.Origins, mark: "data-vd-" + randHex(6),
		signup: true, deadline: dl}
	res := j.precheck(ctx, req.Login)
	if j.refused != "" && !res.OK() {
		res = precheckEnd(BackendUnavailable, j.refused)
	}
	return res
}

func (j *job) precheck(ctx context.Context, login string) PrecheckResult {
	if _, r, ok := j.resolve(ctx); !ok {
		return precheckEnd(r.Outcome, r.Detail)
	}
	j.tab = j.agentTab
	cfg := map[string]any{"o": j.origins, "m": j.mark, "w": words, "v": ModeSignup, "x": true}
	if login != "" {
		cfg["h"] = loginHash(login)
		cfg["e"] = strings.Contains(login, "@")
	}
	ans, err := j.evalSignup(ctx, cfg)
	if err != nil {
		r := failSignup(err, "precheck")
		return precheckEnd(r.Outcome, r.Detail)
	}
	switch ans.A {
	case "ok":
		var r Rules
		if ans.R != nil {
			r = sanitizeRules(*ans.R)
		}
		return PrecheckResult{Rules: r}
	case "wrong_site":
		return precheckEnd(WrongSite, "arm")
	case "tampered":
		return precheckEnd(BackendUnavailable, "page_builtins")
	case "login_mismatch":
		return precheckEnd(LoginMismatch, "")
	case "no_signup_form":
		return precheckEnd(NoSignupForm, ans.detail("no_evidence"))
	default:
		return precheckEnd(NoSignupForm, "no_fields")
	}
}

func precheckEnd(o Outcome, detail string) PrecheckResult {
	return PrecheckResult{Outcome: o, Detail: detail}
}

// maxRuleLength bounds MinLength and MaxLength (an HTML attribute may say anything).
const maxRuleLength = 4096

// sanitizeRules keeps lengths in 0..maxRuleLength and page texts that are valid UTF-8, at most MaxRuleText bytes and
// free of control characters (else "").
func sanitizeRules(p pageRules) Rules {
	n := func(v float64) int {
		if v < 1 || v > maxRuleLength || v != float64(int(v)) {
			return 0
		}
		return int(v)
	}
	text := func(s string) string {
		if len(s) > MaxRuleText || !utf8.ValidString(s) {
			return ""
		}
		for _, r := range s {
			if unicode.IsControl(r) || r == utf8.RuneError {
				return ""
			}
		}
		return s
	}
	return Rules{MinLength: n(p.Min), MaxLength: n(p.Max), Pattern: text(p.Pattern), PasswordRules: text(p.Rules)}
}

// loginHash is arm.js's loginHash: 32-bit FNV-1a over the UTF-16 code units of the login with surrounding whitespace
// (space, tab, LF, FF, CR, NBSP) cut and ASCII letters in lower case.
func loginHash(s string) uint32 {
	s = strings.Trim(s, " \t\n\f\r ")
	h := uint32(2166136261)
	for _, c := range utf16.Encode([]rune(s)) {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		h ^= uint32(c)
		h *= 16777619
	}
	return h
}

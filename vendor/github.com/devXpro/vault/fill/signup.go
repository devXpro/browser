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
// page: the page function or the engine refused before sending, or the page never read the upload. After the upload
// every other end (the browser stopped answering, refused a call, the tab went away, a deadline) may follow a sent
// form.
func nothingSent(r Result) bool {
	switch r.Outcome {
	case NotAccepted, PasswordRules, LoginMismatch, NoSignupForm, WrongSite:
		return true
	case BackendUnavailable:
		return r.Detail == "page_builtins"
	case Timeout:
		return r.Detail == "drop_unread"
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
	cfg := map[string]any{
		"o": j.origins,
		"k": base64.StdEncoding.EncodeToString(key),
		"r": 1,
		"s": "__vd" + randHex(8),
		"l": "vault-drop-" + randHex(6),
		"m": j.mark,
		"w": words,
		"v": ModeSignup,
	}
	ans, err := j.evalSignup(ctx, cfg)
	if err != nil {
		if fatal(err) {
			return failSignup(err, "arm"), false
		}
		return result(NoSignupForm, "no_fields"), false
	}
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
	until := time.Now().Add(j.t.ResultWait)
	for {
		st := j.read(ctx, cfg, false)
		switch st.S {
		case "submitted", "none":
			return Result{}, true
		case "not_accepted":
			return result(NotAccepted, st.detail("")), false
		case "wrong_site":
			return result(WrongSite, st.detail("page")), false
		case "no_fields":
			return result(NoSignupForm, "no_fields"), false
		case "no_submit":
			return result(NoSignupForm, st.detail("no_submit")), false
		case "no_signup_form":
			return result(NoSignupForm, st.detail("no_evidence")), false
		case "login_mismatch":
			return result(LoginMismatch, ""), false
		case "password_rules":
			return result(PasswordRules, st.detail("")), false
		case "error":
			if st.D == "page_builtins" {
				return result(BackendUnavailable, "page_builtins"), false
			}
			return result(NoSignupForm, st.detail("page_error")), false
		}
		if time.Now().After(until) || !sleep(ctx, j.t.Step) {
			if st.S == "armed" {
				// The page never read the upload: nothing was filled.
				return result(Timeout, "drop_unread"), false
			}
			// The page took the values and never said what came of them: the form may have gone out.
			return result(SignupUnclear, "page_result"), false
		}
	}
}

// decideSignup maps a reading after a sign-up's round to its end (as decide does for a password round); ok false:
// keep watching. The password fields gone (another origin, a code step, nothing asked) is signed_up; a field the fill
// touched marked invalid, a password field still shown, a challenge (v1.4: the site wants a person before it takes
// the sign-up; detail captcha), or a page that never settled is signup_unclear.
func decideSignup(r reading, same int, early bool) (Result, bool) {
	// unclear is signup_unclear with detail d, or captcha when a challenge shows.
	unclear := func(d string) (Result, bool) {
		if r.Cap {
			d = "captcha"
		}
		return result(SignupUnclear, d), true
	}
	switch {
	case !r.O:
		return result(SignedUp, "left_origin"), true
	case r.Err:
		return result(SignupUnclear, "field_error"), true
	case r.Pw && !r.Kept && early:
		// A new page asks for a password: the form again with an error, or the site's login page. It cannot tell.
		return unclear("asked_again")
	case r.Pw && early:
		return Result{}, false // the filled form is still shown: the site may be at work
	case r.Pw:
		return unclear("form_stays")
	case r.Otp:
		return result(SignedUp, "code"), true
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
	closeTab := !cleared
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

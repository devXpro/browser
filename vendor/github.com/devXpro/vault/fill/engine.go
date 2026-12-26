package fill

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"github.com/devXpro/vault/internal/origin"
)

// DetailAgentTabOpen is the log detail code of a hand-over whose caller login tab could not be closed.
const DetailAgentTabOpen = "agent_tab_open"

// Timings are the engine's waits; DefaultTimings has the protocol's, tests shorten them.
type Timings struct {
	PageWait time.Duration // the most to wait for the fill's tab on an allowed origin, and then for the page to be loaded
	// PageGrace is how long a page on an allowed origin whose snapshot shows no text box is given before the fill goes
	// on without one: Paseo's snapshot leaves out a field with opacity 0 and cuts a long page after ~1500 nodes.
	PageGrace time.Duration
	Watch     time.Duration // the most to watch the page after a round (cut watchReserve before the deadline)
	// ResultWait is the most to wait for a login round's slot to say what the page function did (it may take ~2.5 s:
	// the value check and a disabled submit control). With UploadWait it is also the page function's own deadline
	// (pageTime): the engine waits for the slot until that deadline has passed.
	ResultWait time.Duration
	// SignupResultWait is ResultWait for a sign-up's round (EF4): the agent's tab can be heavy (a page busy with its own
	// scripts, another tab of the site loading in the same process). 0 is ResultWait.
	SignupResultWait time.Duration
	// Step is the interval of polls; the probe runs every 2 Steps (500 ms), the page is given 2 Steps of quiet once
	// it is loaded, and the watch starts 4 Steps (1 s) after a round.
	Step       time.Duration
	UploadWait time.Duration // the most to wait for the page to read an upload before Releaser.Release
	// OpenWait is the most to wait for a login field after a click on the site's login control (ensureForm).
	OpenWait time.Duration
}

// DefaultTimings are the protocol's timings.
func DefaultTimings() Timings {
	return Timings{
		PageWait:         10 * time.Second,
		PageGrace:        3 * time.Second,
		Watch:            15 * time.Second,
		ResultWait:       5 * time.Second,
		SignupResultWait: 8 * time.Second,
		Step:             250 * time.Millisecond,
		UploadWait:       3 * time.Second,
		OpenWait:         6 * time.Second,
	}
}

// Engine runs fills and pre-checks over a Driver. It holds no state between calls: one Engine serves any number of
// fills at once, each with its own Driver.
type Engine struct {
	Timings
	// Log gets the engine's warnings and debug lines: codes only, never a value, a URL or page text. nil discards.
	Log *slog.Logger
}

// New is an engine with the protocol's timings.
func New(log *slog.Logger) *Engine {
	return &Engine{Timings: DefaultTimings(), Log: log}
}

func (e *Engine) log() *slog.Logger {
	if e.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return e.Log
}

// watchReserve is the time a watch leaves before the fill's deadline: for the clear, the hand-over and the report.
const watchReserve = 3 * time.Second

// lateMargin is how long past a round's page deadline (pageTime, counted from the arm answer) the engine still waits
// for the slot: a page's clock may be coarse (a browser that rounds Date.now), and the slot may say "late".
const lateMargin = 500 * time.Millisecond

// resultWait is ResultWait, or SignupResultWait for a sign-up.
func (j *job) resultWait() time.Duration {
	if j.signup && j.t.SignupResultWait > 0 {
		return j.t.SignupResultWait
	}
	return j.t.ResultWait
}

// pageTime is a round's page deadline (EF4), arm.js's CFG.t: the page function counts it from its arm and, once it
// has passed, neither decrypts, fills a field nor sends (it wipes what it filled and records "late"). It is UploadWait
// plus the result wait, cut lateMargin before the fill's deadline; the engine waits for the slot until lateMargin
// after it (counted from the arm answer, which comes after the page's own start), so that it never reports a round
// whose page function may still fill or send. A page function the engine stops waiting for earlier (the deadline, a
// failed call) is stopped by the cancel mark the clear sets (clear.js).
func (j *job) pageTime(ctx context.Context) time.Duration {
	t := j.t.UploadWait + j.resultWait()
	if dl, ok := ctx.Deadline(); ok {
		t = min(t, max(0, time.Until(dl)-lateMargin))
	}
	return t
}

// result is a fill's end.
func result(o Outcome, detail string) Result {
	return Result{Outcome: o, Detail: detail}
}

// Fill fills and sends the login form in a tab of its own next to the caller's tab (PROTOCOL.md §9.6 steps 1-10), or,
// in sign-up mode, the sign-up form in the caller's own tab (§9.6 "Sign-up mode"), through d.
func (e *Engine) Fill(ctx context.Context, d Driver, req Request) Result {
	if !TabSyntax.MatchString(req.Tab) {
		return result(TargetGone, "bad_target")
	}
	if req.Mode != ModeLogin && req.Mode != ModeSignup {
		return result(EnvelopeInvalid, "mode")
	}
	if len(req.Origins) == 0 || len(req.Fields.Password) == 0 {
		return result(EnvelopeInvalid, "values")
	}
	deadline := req.Deadline
	if latest := time.Now().Add(MaxFill); deadline.IsZero() || deadline.After(latest) {
		deadline = latest
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	j := &job{t: e.Timings, log: e.log(), d: d, agentTab: req.Tab, signup: req.Mode == ModeSignup,
		origins: req.Origins, fields: req.Fields, loginURL: req.URL, mark: "data-vd-" + randHex(6), deadline: deadline}
	var res Result
	if j.signup {
		res = j.runSignup(ctx)
	} else {
		res = j.run(ctx)
	}
	switch {
	case j.refused != "" && !j.touched && !j.stands(res.Outcome):
		// The driver was refused before any value could reach the page: whatever came of it, the cause is the access.
		// (A refused call after that ends as its step makes it: the refusal's detail where a failed call is
		// backend_unavailable, a timeout where a value may have gone out.)
		res = result(BackendUnavailable, j.refused)
	case j.signup && j.touched && !j.stands(res.Outcome) && !nothingSent(res):
		// The values reached the page and nothing says the sign-up form stayed unsent: the site may hold the password,
		// so the record must stay (signup_unclear), never a "nothing sent" outcome.
		if ctx.Err() != nil {
			res.Detail = "deadline"
		}
		res.Outcome = SignupUnclear
	case ctx.Err() != nil && !j.stands(res.Outcome):
		res = result(Timeout, "deadline")
	}
	if j.signup {
		j.finishSignup(ctx, &res)
	} else {
		j.finish(ctx, &res)
	}
	return res
}

// job is one fill's (or pre-check's) state.
type job struct {
	t        Timings
	log      *slog.Logger
	d        Driver
	agentTab string // the caller's tab, the target's: listed and reloaded, never filled (but in sign-up mode)
	tab      string // the tab the fill opened for itself (in sign-up mode the caller's), "" before it exists
	origins  []string
	fields   Fields
	loginURL string
	mark     string    // the attribute arm.js puts on every field it fills, clear.js empties
	touched  bool      // a value may have reached the page
	deadline time.Time // the fill's end: a watch stops watchReserve before it
	// signup: a sign-up (§9.6 "Sign-up mode"): the fill works in the caller's own tab (tab is agentTab) and never
	// hands a tab over; armed: arm.js armed that tab (its pristine frame may still be in the page).
	signup, armed bool
	// refused is the Detail of the first KindRefused error of the driver ("refused" without one), "" while none.
	refused string
}

// stands tells the outcomes a deadline that passed afterwards does not change: those after which the site's session
// goes on (a login), or after which the sign-up form went out.
func (j *job) stands(o Outcome) bool {
	if j.signup {
		return o == SignedUp || o == SignupUnclear
	}
	return handsOver(o)
}

// handsOver tells the outcomes after which the site's session goes on in the fill's tab: it is handed to the caller
// (after captcha, so that a person can solve the challenge there).
func handsOver(o Outcome) bool {
	return o == Done || o == NeedsCode || o == LoginSent || o == Captcha
}

// note records a refusal of the driver.
func (j *job) note(err error) {
	if err != nil && j.refused == "" && kindOf(err) == KindRefused {
		j.refused = detailOf(err)
		if j.refused == "" {
			j.refused = "refused"
		}
	}
}

// The driver's operations, each noted.

func (j *job) tabs(ctx context.Context) ([]Tab, error) {
	t, err := j.d.Tabs(ctx)
	j.note(err)
	return t, err
}

func (j *job) closeTab(ctx context.Context, tab string) error {
	err := j.d.CloseTab(ctx, tab)
	j.note(err)
	return err
}

func (j *job) reload(ctx context.Context, tab string) error {
	err := j.d.Reload(ctx, tab)
	j.note(err)
	return err
}

func (j *job) snapshot(ctx context.Context) (Snapshot, error) {
	s, err := j.d.Snapshot(ctx, j.tab)
	j.note(err)
	return s, err
}

// eval runs a page function with its constants in the fill's tab and returns its result as JSON.
func (j *job) eval(ctx context.Context, fn string, cfg map[string]any, ref string) (json.RawMessage, error) {
	if cfg != nil {
		c, err := json.Marshal(cfg)
		if err != nil {
			return nil, err
		}
		fn = strings.Replace(fn, cfgSlot, string(c), 1)
	}
	raw, err := j.d.Evaluate(ctx, j.tab, fn, ref)
	j.note(err)
	return raw, err
}

// finish runs after every fill, whatever its outcome: it empties every field the fill filled in its tab. After done,
// needs_code, login_sent and captcha it then hands the fill's tab (emptied) to the caller: it closes the caller's
// login tab and reports the tab's id in res.Tab, so that a site which keeps its session in one tab (a bank) is not
// reloaded away from it, and a challenge stays where a person can solve it. After every other outcome it closes the
// fill's tab and leaves the caller's. When the field-clearing page function fails twice, the tab may still hold a
// value: it is closed whatever the outcome, needs_code included, nothing is handed over (res.Tab stays empty), and
// after done the caller's tab is reloaded.
//
// Before a hand-over it reads the tab's URL as the caller would list it (SR4 L2): a URL that carries the password (a
// page sent the form by GET with its own script) is never handed over; the tab is closed and the outcome is
// no_login_form/form_method. The login is not compared: many sites put it in the URL of their next step (a "check
// your e-mail" page) and show it on the page anyway. A URL it cannot read is not handed over either (the outcome
// stands, as after a failed clear).
func (j *job) finish(ctx context.Context, res *Result) {
	if j.tab == "" {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	cleared := true
	if j.touched {
		cleared = j.clear(cctx)
		if !cleared {
			cleared = j.clear(cctx) // once more: a hiccup should not cost the hand-over
		}
	}
	if handsOver(res.Outcome) && cleared {
		switch carries, ok := j.urlCarriesValue(cctx); {
		case !ok:
			j.log.Warn("fill: the URL of the fill's tab not read; not handed over", "detail", "url_unread")
			cleared = false
		case carries:
			j.log.Warn("fill: the URL of the fill's tab carries a value; closed", "detail", "form_method")
			*res = result(NoLoginForm, "form_method")
		}
	}
	if handsOver(res.Outcome) && cleared {
		// A failure to close the caller's tab never turns the outcome into a failure: the login went through, and the
		// caller gets the tab all the same.
		if err := j.closeTab(cctx, j.agentTab); err != nil {
			j.log.Warn("fill: the caller's login tab not closed", "detail", DetailAgentTabOpen, "kind", string(kindOf(err)))
		}
		res.Tab = j.tab
		return
	}
	if err := j.closeTab(cctx, j.tab); err != nil {
		j.log.Warn("fill: the fill's tab not closed", "kind", string(kindOf(err)))
	}
	if res.Outcome == Done {
		if err := j.reload(cctx, j.agentTab); err != nil {
			j.log.Debug("fill: the caller's tab not reloaded", "kind", string(kindOf(err)))
		}
	}
}

// urlCarriesValue reads the URL of the fill's tab from Tabs (what the caller sees) and tells whether it holds the
// password, as is or percent-encoded (query, path or form encoding). ok is false when the URL could not be read.
// Nothing of the URL or the value is logged.
func (j *job) urlCarriesValue(ctx context.Context) (carries, ok bool) {
	tabs, err := j.tabs(ctx)
	if err != nil {
		return false, false
	}
	for _, t := range tabs {
		if t.ID == j.tab {
			return holds(t.URL, j.fields.Password), true
		}
	}
	return false, false
}

// fail maps a driver error to an outcome.
func fail(err error, step string) Result {
	switch kindOf(err) {
	case KindGone:
		return result(TargetGone, step)
	case kindDeadline:
		return result(Timeout, step)
	case KindStale:
		return result(NoLoginForm, "stale_ref")
	case KindRefused:
		if d := detailOf(err); d != "" {
			return result(BackendUnavailable, d)
		}
		return result(BackendUnavailable, "refused")
	case KindUnavailable:
		if d := detailOf(err); d != "" {
			return result(BackendUnavailable, d)
		}
		return result(BackendUnavailable, step)
	default:
		return result(BackendUnavailable, step)
	}
}

// resolve is step 1: the target's tab is among the caller's tabs, on an allowed origin. It returns the caller's tab.
func (j *job) resolve(ctx context.Context) (t *Tab, res Result, ok bool) {
	tabs, err := j.tabs(ctx)
	if err != nil {
		return nil, fail(err, "list_tabs"), false
	}
	for i := range tabs {
		if tabs[i].ID == j.agentTab {
			t = &tabs[i]
		}
	}
	if t == nil {
		return nil, result(TargetGone, "no_tab"), false
	}
	if !origin.Allowed(t.URL, j.origins) {
		return nil, result(WrongSite, "tab_origin"), false
	}
	return t, Result{}, true
}

func (j *job) run(ctx context.Context) Result {
	// 1. Resolve: the tab is the caller's, on an allowed origin.
	t, r, ok := j.resolve(ctx)
	if !ok {
		return r
	}

	// 2. The fill's own tab, at the record's login page (else the caller tab's page): no script of the caller's pages
	// ever ran in it, and none of them holds a reference to it.
	pageURL := j.loginURL
	if pageURL == "" {
		pageURL = t.URL
	}
	if r, ok := j.open(ctx, pageURL); !ok {
		return r
	}
	if r, ok := j.waitPage(ctx); !ok {
		return r
	}
	j.waitReady(ctx)
	if r, ok := j.ensureForm(ctx); !ok {
		return r
	}

	// 3-8, at most two rounds (a login step, then a password step), both in the fill's tab, each followed by a watch.
	// One attempt: a round is never repeated.
	for round := 1; round <= 2; round++ {
		afterPassword, r, ok := j.round(ctx, round)
		if !ok {
			return r
		}
		res, next := j.watch(ctx, afterPassword)
		if !next || afterPassword {
			return res // decide never asks for a round after a password round: one attempt
		}
	}
	return result(NoLoginForm, "rounds")
}

// open opens the fill's tab at pageURL in the caller's browser context.
func (j *job) open(ctx context.Context, pageURL string) (Result, bool) {
	id, err := j.d.NewTab(ctx, pageURL)
	j.note(err)
	if err != nil {
		if kindOf(err) == KindGone {
			return result(BackendUnavailable, "new_tab"), false
		}
		return fail(err, "new_tab"), false
	}
	if !TabSyntax.MatchString(id) || id == j.agentTab {
		return result(BackendUnavailable, "new_tab"), false
	}
	j.tab = id
	return Result{}, true
}

// waitPage waits for the fill's tab on an allowed origin. It goes on at once when the snapshot shows a text box, else
// once the page has been on an allowed origin for PageGrace, counted from the first of the consecutive snapshots on
// one: a field with opacity 0 or a pop-up past the snapshot's cut never shows there, and ensureForm and arm.js decide
// from the page itself. When PageWait passed it goes on if the page is on an allowed origin, else it is wrong_site. A
// snapshot that fails (a browser that answers while the new tab has no document yet, F4) is taken again within
// PageWait, as one off the origins; a tab that is gone, a refusal, the deadline, or a failure when PageWait passed end
// the wait with the snapshot's failure.
func (j *job) waitPage(ctx context.Context) (Result, bool) {
	until := time.Now().Add(j.t.PageWait)
	var since time.Time // the first of the consecutive snapshots on an allowed origin; zero while off them
	for {
		s, err := j.snapshot(ctx)
		if err != nil {
			if k := kindOf(err); k == KindGone || k == KindRefused || k == kindDeadline || time.Now().After(until) {
				return fail(err, "snapshot"), false
			}
			since = time.Time{}
			if !sleep(ctx, j.t.Step*2) {
				return result(Timeout, "page_wait"), false
			}
			continue
		}
		now, on := time.Now(), origin.Allowed(s.URL, j.origins)
		switch {
		case on && len(textboxRefs(s.Text)) > 0:
			return Result{}, true
		case !on:
			since = time.Time{} // a snapshot off the origins starts the grace again
		case since.IsZero():
			since = now
		}
		switch {
		case on && (now.Sub(since) >= j.t.PageGrace || now.After(until)):
			return Result{}, true
		case now.After(until):
			return result(WrongSite, "page_origin"), false
		}
		if !sleep(ctx, j.t.Step*2) {
			return result(Timeout, "page_wait"), false
		}
	}
}

// waitReady waits, before round 1, until the probe says the top document is loaded (readyState complete), at most
// PageWait (it goes on without), then gives the page 2 Steps (500 ms) of quiet: a page still hydrating may reset a
// field filled too early.
func (j *job) waitReady(ctx context.Context) {
	until := time.Now().Add(j.t.PageWait)
	for {
		if r, ok := j.probe(ctx); ok && r.Rs {
			break
		}
		if time.Now().After(until) || !sleep(ctx, 2*j.t.Step) {
			break
		}
	}
	sleep(ctx, 2*j.t.Step)
}

// ensureForm runs before round 1 only (§9.6 step 2): when the page shows no field a fill can take, it has the login
// opener click exactly one login control of the allowed site (a pop-up login), once per fill, and waits for the login
// field; with no control or several it clicks nothing and still waits as long (a slow page may draw its form late).
// Nothing is uploaded and no value exists in the page while it runs. An opener that gives no answer leaves the
// decision to round 1, as before v1.1.4.
func (j *job) ensureForm(ctx context.Context) (Result, bool) {
	ans, err := j.opener(ctx, false)
	switch {
	case err != nil:
		if k := kindOf(err); k == KindGone || k == KindUnavailable || k == kindDeadline || k == KindRefused {
			return fail(err, "opener"), false
		}
		return Result{}, true
	case ans == "wrong_site":
		return result(WrongSite, "page_origin"), false
	case ans != "closed":
		return Result{}, true // ready
	}
	// The one click of this fill. A click that errs may still have gone through (a link that navigates): wait.
	ans, err = j.opener(ctx, true)
	if err != nil {
		if k := kindOf(err); k == KindGone || k == kindDeadline || k == KindRefused {
			return fail(err, "opener"), false
		}
	}
	// Nothing clicked (no login control, or several): a slow page may still be drawing its form, so it is watched for
	// OpenWait as after a click, and only then ends with the opener's detail.
	detail := "trigger_no_form"
	switch ans {
	case "none":
		detail = "no_trigger"
	case "many":
		detail = "many_triggers"
	case "wrong_site":
		return result(WrongSite, "page_origin"), false
	case "clicked":
		j.log.Info("fill: opened the login pop-up")
	}
	until := time.Now().Add(j.t.OpenWait)
	var lastErr error // the last poll's error; nil once a poll gave a reading
	for {
		if !sleep(ctx, j.t.Step) {
			return result(Timeout, "open_wait"), false
		}
		ans, err := j.opener(ctx, false)
		switch {
		case err != nil:
			// A navigation (a login link, a reload) makes an evaluation fail: no reading, keep polling.
			if k := kindOf(err); k == KindGone || k == kindDeadline || k == KindRefused {
				return fail(err, "opener"), false
			}
			lastErr = err
		case ans == "wrong_site":
			return result(WrongSite, "page_origin"), false
		case ans == "ready":
			// A short random pause, as a person's eye takes the pop-up in, before round 1.
			sleep(ctx, openPause())
			return Result{}, true
		default:
			lastErr = nil
		}
		if time.Now().After(until) {
			if lastErr != nil && kindOf(lastErr) == KindUnavailable {
				return fail(lastErr, "opener"), false // the browser stopped answering, not the page
			}
			return result(NoLoginForm, detail), false
		}
	}
}

// opener runs open.js with c (may click) and returns its answer word.
func (j *job) opener(ctx context.Context, click bool) (string, error) {
	raw, err := j.eval(ctx, openJS, map[string]any{"o": j.origins, "w": words, "c": click}, "")
	if err != nil {
		return "", err
	}
	var ans string
	_ = json.Unmarshal(raw, &ans)
	return ans, nil
}

// openPause is a random 300-700 ms (crypto/rand).
func openPause() time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(401))
	if err != nil {
		return 500 * time.Millisecond
	}
	return 300*time.Millisecond + time.Duration(n.Int64())*time.Millisecond
}

// roundState is what the page function recorded: its state and detail code (its flags l and p are not read: the
// round's type comes from the arm answer).
type roundState struct {
	S string `json:"s"`
	D string `json:"d"`
}

// detail is the page's detail code when it has the form of one, else def.
func (st roundState) detail(def string) string {
	if detailCode.MatchString(st.D) {
		return st.D
	}
	return def
}

// round arms the page, hands the encrypted values over and reads what the page did. afterPassword is the round's
// type as arm.js decided it when it was armed (a fillable password field visible then: "armed_password"), never a
// reading or the slot's p: a login-only round's file carries no password and its page never fills one.
func (j *job) round(ctx context.Context, round int) (afterPassword bool, res Result, ok bool) {
	s, err := j.snapshot(ctx)
	if err != nil {
		return false, fail(err, "snapshot"), false
	}
	if !origin.Allowed(s.URL, j.origins) {
		return false, result(WrongSite, "page_origin"), false
	}
	refs := textboxRefs(s.Text)
	if len(refs) > 3 {
		refs = refs[:3]
	}
	// Last, arm.js runs once without a ref and finds the form itself (the top document first, then same-origin
	// frames): the only try when the snapshot shows no text box (a field with opacity 0, fields past its cut), the
	// fallback when none of the text boxes armed (a search box at the top, the login form in a frame).
	refs = append(refs, "")
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return false, result(BackendUnavailable, "rand"), false
	}
	defer clear(key)
	pt := j.pageTime(ctx)
	cfg := map[string]any{
		"o": j.origins,
		"k": base64.StdEncoding.EncodeToString(key),
		"r": round,
		"s": "__vd" + randHex(8),
		"l": "vault-drop-" + randHex(6),
		"m": j.mark,
		"w": words,
		"t": pt.Milliseconds(),
	}
	armed := false
	var armedAt time.Time // when the arm answer came back: the page's deadline is at most pt after it
	for _, ref := range refs {
		raw, err := j.eval(ctx, armJS, cfg, ref)
		if err != nil {
			if k := kindOf(err); k == KindGone || k == KindUnavailable || k == kindDeadline || k == KindRefused {
				return false, fail(err, "arm"), false
			}
			continue
		}
		var ans string
		_ = json.Unmarshal(raw, &ans)
		switch ans {
		case "wrong_site":
			return false, result(WrongSite, "arm"), false
		case "tampered":
			return false, result(BackendUnavailable, "page_builtins"), false
		case "signup":
			// A sign-up or password-change form (an unknown login can bring one up): nothing is filled or uploaded.
			return false, result(NoLoginForm, "signup"), false
		case "armed":
			armed = true
		case "armed_password":
			armed, afterPassword = true, true
		}
		if armed {
			armedAt = time.Now()
			break
		}
	}
	if !armed {
		return false, result(NoLoginForm, "no_fields"), false
	}
	if round == 2 && !afterPassword {
		// The page asked for a password after the login step, but shows no field a fill can take (read-only, in a
		// frame): a second login-only round would send the login again. Nothing is uploaded.
		return false, result(NoLoginForm, "no_fields"), false
	}
	s, err = j.snapshot(ctx)
	if err != nil {
		return false, fail(err, "snapshot"), false
	}
	drop := labelRef(s.Text, cfg["l"].(string))
	if drop == "" {
		return false, result(NoLoginForm, "no_drop"), false
	}
	if r, ok := j.handOver(ctx, key, drop, cfg, afterPassword); !ok {
		return false, r, false
	}
	// 7. The page's result, until the page's own deadline has passed (pageTime).
	until := armedAt.Add(pt + lateMargin)
	for {
		st := j.read(ctx, cfg, false)
		switch st.S {
		case "submitted", "none":
			// "none": the slot is gone with the page; the form was sent and the browser left this origin's session.
			// Either way, whether a password went out is the round's type from the arm answer.
			return afterPassword, Result{}, true
		case "late":
			// EF4: the page function outlived its deadline (or the clear's cancel mark): it emptied what it filled and
			// sent nothing.
			return false, result(Timeout, "page_late"), false
		case "not_accepted":
			// The form did not take the values (a field empty again, a submit control that stayed disabled, a toggle
			// that was clicked, a form the browser found invalid): the page function emptied them and sent nothing.
			return false, result(NotAccepted, st.detail("")), false
		case "wrong_site":
			return false, result(WrongSite, st.detail("page")), false
		case "no_fields":
			return false, result(NoLoginForm, "no_fields"), false
		case "no_submit":
			return false, result(NoLoginForm, st.detail("no_submit")), false
		case "error":
			if st.D == "page_builtins" {
				// A check right before the values pass through an await found a replaced builtin: as the arm answer
				// "tampered".
				return false, result(BackendUnavailable, "page_builtins"), false
			}
			return false, result(NoLoginForm, st.detail("page_error")), false
		}
		if time.Now().After(until) || !sleep(ctx, j.t.Step) {
			return false, result(Timeout, "page_result"), false
		}
	}
}

// handOver encrypts the values, uploads them into the drop input and, once the page has read them (at most
// UploadWait), has the driver release what it kept of them. The upload of a login-only round carries the login only
// (withPassword false: "p" is the empty string).
func (j *job) handOver(ctx context.Context, key []byte, ref string, cfg map[string]any, withPassword bool) (Result, bool) {
	var password []byte
	if withPassword {
		password = j.fields.Password
	}
	data, err := sealDrop(key, j.fields.Login, password)
	if err != nil {
		return result(BackendUnavailable, "drop_file"), false
	}
	if r, ok := j.d.(Releaser); ok {
		defer r.Release()
	}
	err = j.d.Upload(ctx, j.tab, ref, randHex(16)+".json", data)
	j.note(err)
	if err == nil || !unsent(err) {
		j.touched = true
	}
	if err != nil {
		return fail(err, "upload"), false
	}
	until := time.Now().Add(j.t.UploadWait)
	for time.Now().Before(until) {
		if s := j.read(ctx, cfg, true).S; s != "armed" && s != "unknown" {
			break
		}
		if !sleep(ctx, j.t.Step/2) {
			break
		}
	}
	return Result{}, true
}

// sealDrop is the upload's content, {"iv","ct"}: AES-256-GCM under key of {"u": base64(login), "p":
// base64(password)} (password may be empty: "p" is then ""). The plaintext buffer is overwritten before it returns;
// the result holds ciphertext only.
func sealDrop(key, login, password []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	enc := base64.StdEncoding
	plain := make([]byte, 0, 16+enc.EncodedLen(len(login))+enc.EncodedLen(len(password)))
	plain = append(plain, `{"u":"`...)
	plain = enc.AppendEncode(plain, login)
	plain = append(plain, `","p":"`...)
	plain = enc.AppendEncode(plain, password)
	plain = append(plain, `"}`...)
	defer clear(plain)
	iv := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, iv, plain, nil)
	return json.Marshal(map[string]string{"iv": enc.EncodeToString(iv), "ct": enc.EncodeToString(ct)})
}

// reading is one answer of probe.js: booleans only.
type reading struct {
	O    bool // the top page is on an allowed origin
	Pw   bool // a visible password field
	Otp  bool // a visible one-time-code field
	Lg   bool // a visible marked input that is not a password field (the login the fill filled is still shown)
	Err  bool // a visible marked input with aria-invalid="true"
	Kept bool // a marked input is still in a document, visible or not
	Rs   bool // the top document's readyState is complete
	Mv   bool // the top page moved since the submission: a new document, or another location (an SPA route)
	// Cap: a challenge shows (a captcha's frame or widget, or a busy region holding one: "verifying your request"):
	// the site wants a person before it goes on (v1.4).
	Cap bool
	// Fe: a visible text-like field the fill did not fill is marked invalid (after a login step: the step again on a
	// new page, its login field marked, v1.4 EF2; after a sign-up: a field the agent filled that the site refused, EF3).
	Fe bool
	// Li, Nx and Ac are read in a sign-up's watch only (the probe gets the word lists there, v1.4 EF2). Li: every
	// visible password field is the site's own login form, none the fill filled (its login page after the sign-up). Nx:
	// no password field is visible and a further sign-up step asks for more (a username, a birth date). Ac (EF3): the
	// new account's page: every visible password field is in a password change form, none the fill filled, beside a
	// log-out control.
	Li, Nx, Ac bool
	// EF6, read in every watch (the probe gets the word lists in both since EF6). Nq: no request of the page completed
	// since the send (the fill function's observers counted none; false when they could not count). St: the send
	// changed nothing the probe sees: every field the fill filled still shown with a value, nothing marked invalid, no
	// challenge, no error message. With !Mv the three say that nothing answered the send (bench F27).
	Nq, St bool
	// EF6, a login's watch only. Ls: the site's login step again (no password field; the login field the fill filled,
	// or one with its id, name, type and autocomplete, shown and empty; no log-out control: bench F25). Lo: logged out
	// (no password field; a log-in link or control shown, no log-out control in the page: bench F20's class).
	Ls, Lo bool
	// Ck (EF7), a login's watch only: a challenge came up after the send (a request to a challenge provider since, or
	// more frames of one than at the send: bench F34). Em (SR-D L1): the site's error message shows, one that names no
	// challenge ("Incorrect password").
	Ck, Em bool
	// Es (EF8, every watch): a new document since the send that came with an HTTP error status (its navigation's
	// responseStatus is 400 or more): an interim answer, never the site's word on the login or the sign-up (bench F33:
	// a 429 rate limit's challenge page that posts the form again). The fill's own document never counts (SR-D L1).
	Es bool
	// Bd (EF7), a sign-up's watch only: the top document is a bare answer, not a page (a JSON or text document, or a
	// body of nothing but that raw text: bench F36).
	Bd bool
	// Rz (EF6), a sign-up's watch only: the form reset (every shown password field empty, and every shown text-like
	// field of their groups, the agent's e-mail too; no error of any kind: bench F28).
	Rz bool
}

// unanswered tells a reading that says nothing answered the send (EF6, bench F27): no navigation, no request the fill
// function's observers counted, and every filled field as the fill left it, with no error shown.
func (r reading) unanswered() bool {
	return r.Nq && r.St && !r.Mv
}

// page is what of a reading the watch compares: everything but the readiness.
func (r reading) page() reading {
	r.Rs = false
	return r
}

// probe runs probe.js; false when it gave no reading.
func (j *job) probe(ctx context.Context) (reading, bool) {
	// The word lists in both watches (EF6): li, nx, ac and rz in a sign-up's, ls and lo in a login's (CFG.l), nq and st
	// in both.
	cfg := map[string]any{"o": j.origins, "m": j.mark, "w": words}
	if !j.signup {
		cfg["l"] = true
	}
	raw, err := j.eval(ctx, probeJS, cfg, "")
	if err != nil {
		return reading{}, false
	}
	var p struct {
		O    bool  `json:"o"`
		Pw   bool  `json:"pw"`
		Otp  bool  `json:"otp"`
		Lg   bool  `json:"lg"`
		Err  bool  `json:"err"`
		Kept bool  `json:"kept"`
		Rs   *bool `json:"rs"`
		Mv   bool  `json:"mv"`
		Cap  bool  `json:"cap"`
		Fe   bool  `json:"fe"`
		Li   bool  `json:"li"`
		Nx   bool  `json:"nx"`
		Ac   bool  `json:"ac"`
		Nq   bool  `json:"nq"`
		St   bool  `json:"st"`
		Ls   bool  `json:"ls"`
		Lo   bool  `json:"lo"`
		Ck   bool  `json:"ck"`
		Em   bool  `json:"em"`
		Es   bool  `json:"es"`
		Bd   bool  `json:"bd"`
		Rz   bool  `json:"rz"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return reading{}, false
	}
	// A probe that does not tell the readiness (one from before v1.1.1) counts as loaded.
	return reading{O: p.O, Pw: p.Pw, Otp: p.Otp, Lg: p.Lg, Err: p.Err, Kept: p.Kept, Rs: p.Rs == nil || *p.Rs,
		Mv: p.Mv, Cap: p.Cap, Fe: p.Fe, Li: p.Li, Nx: p.Nx, Ac: p.Ac, Nq: p.Nq, St: p.St, Ls: p.Ls, Lo: p.Lo,
		Rz: p.Rz, Ck: p.Ck, Em: p.Em, Bd: p.Bd, Es: p.Es}, true
}

// watch follows the page from outside after a round (§9.6 step 8) and decides how the round ended; next is true when
// a login-only round led to a password step (round 2). It probes every 2 Steps until Watch passes (cut watchReserve
// before the deadline) and decides early once two readings in a row agree on a loaded page; else by the last reading.
// afterPassword is the round's type from the arm answer: done is possible only when a password went out.
func (j *job) watch(ctx context.Context, afterPassword bool) (res Result, next bool) {
	end := time.Now().Add(j.t.Watch)
	if cut := j.deadline.Add(-watchReserve); cut.Before(end) {
		end = cut
	}
	sleep(ctx, max(0, min(4*j.t.Step, j.t.Watch, time.Until(end))))
	var last *reading
	same := 0 // consecutive readings equal to the last on everything but the readiness, the last included
	for {
		if r, ok := j.probe(ctx); ok {
			if last != nil && last.page() == r.page() {
				same++
			} else {
				same = 1
			}
			last = &r
			if r.Rs && same >= 2 {
				if res, next, ok := j.decide(r, afterPassword, same, true); ok {
					return res, next
				}
			}
		}
		left := time.Until(end)
		if left <= 0 || !sleep(ctx, min(2*j.t.Step, left)) {
			break
		}
	}
	if last == nil {
		if j.signup {
			return result(SignupUnclear, "watch"), false // the form went out: the record must stay
		}
		return result(Timeout, "watch"), false
	}
	res, next, _ = j.decide(*last, afterPassword, same, false)
	return res, next
}

// decide is decideSignup for a sign-up, else decide.
func (j *job) decide(r reading, afterPassword bool, same int, early bool) (res Result, next, ok bool) {
	if j.signup {
		res, ok = decideSignup(r, same, early)
		return res, false, ok
	}
	return decide(r, afterPassword, same, early)
}

// sameDocDone is how many equal readings (5 s) a password round needs to end done early when the page asks for
// nothing but did not move: an SPA at work may unmount its form while it signs in and show it again with an error.
const sameDocDone = 10

// decide maps a reading to a round's end. early: two readings agree on a loaded page and the watch goes on unless the
// reading decides (ok false: keep watching); else it is the last reading at the end of the watch, which always
// decides.
//
// EF6: an outcome never claims more than the watch saw. Nothing answered the send (unanswered: no navigation, no
// request, the filled fields as the fill left them, no error) is not_accepted/no_effect at the end, never rejected or
// login_rejected: the site never got the step (bench F27). The site's login step again after a password round (Ls) is
// never rejected or done: login_rejected/login_step when no request followed the send (the password never left the
// page), else timeout/login_step (the watch cannot tell what the site did with it; bench F25); after a login-only round
// it is login_rejected/login_step, never login_sent. A page that offers a log-in and shows no log-out control after a
// password round (Lo) is never done: timeout/logged_out (bench F20's class). A password field asked again without its
// mark decides early only once the page moved (a document that waits for the next one, or patched its form, may show
// it so: bench F15's login side); else at the end.
//
// EF7 (bench F34, SR-D I2): with no request after the send (Nq), a password round never reads rejected: the
// password never reached the site; timeout/no_request at the end (a field marked invalid then waits for the end: the
// observers report a request a moment after it ends). A form still shown beside a challenge that came up after the
// send (Cap and Ck: a send the challenge held) and no error message of the site (Em, SR-D L1) is captcha/password_form,
// not rejected.
//
// EF8 (bench F33): an interim answer is never done. A new document that came with an HTTP error status (Es: a 429
// rate limit's challenge page, which posts the form again once it passes) keeps the watch going; still there at the
// end it is timeout/error_status, also on another origin (SR-D I1) and after a login-only round (SR-D I2).
func decide(r reading, afterPassword bool, same int, early bool) (res Result, next, ok bool) {
	if !afterPassword {
		switch {
		case !r.O:
			// Only the login went out, and the next step is on an origin the record does not name.
			return result(WrongSite, "next_step_origin"), false, true
		case r.Pw:
			return Result{}, true, true // the login step went through; the password step follows
		case r.Otp:
			return result(NeedsCode, ""), false, true
		case r.Err || r.Fe:
			// The login field marked invalid: the one the fill filled, or the step shown again on a new page with its own
			// (EF2: "couldn't find that username"; never login_sent).
			return result(LoginRejected, "login_error"), false, true
		case early:
			return Result{}, false, false
		case r.Cap:
			// No password step and a challenge shows (often the login step again, on a new page whose field the fill
			// never marked): the site did not take the step yet; a person must solve it (v1.4, never login_sent or
			// login_rejected).
			return result(Captcha, "login_step"), false, true
		case r.Lg && r.unanswered():
			// EF6: the login field as the fill left it, and nothing answered the send: the site never got the step.
			return result(NotAccepted, "no_effect"), false, true
		case r.Lg:
			return result(LoginRejected, "login_stays"), false, true
		case r.Ls:
			// EF6 (bench F25): the login step drawn anew, its field empty: the site asks for the login again.
			return result(LoginRejected, "login_step"), false, true
		case r.Es:
			// EF8 (SR-D I2): an interim error page still there at the end: the site moved on to nothing, never
			// login_sent.
			return result(Timeout, "error_status"), false, true
		default:
			// The login field is gone and nothing is asked: an e-mail link, a confirmation in an app.
			return result(LoginSent, ""), false, true
		}
	}
	switch {
	case !r.O && r.Es && early:
		return Result{}, false, false // EF8 (SR-D I1): an interim answer on another origin: never done
	case !r.O && r.Es:
		return result(Timeout, "error_status"), false, true
	case !r.O:
		return result(Done, "left_origin"), false, true
	case r.Otp:
		return result(NeedsCode, ""), false, true
	case r.Err && !r.Nq:
		return result(Rejected, "password_error"), false, true
	case r.Err && early:
		return Result{}, false, false // EF7: no request seen yet (a client-side mark, or the observers not told yet)
	case r.Err:
		return result(Timeout, "no_request"), false, true
	case r.Pw && !r.Kept && early && r.Mv && !r.Nq:
		return result(Rejected, "asked_again"), false, true // a new page asks for the password again
	case (r.Pw || r.Lg || r.Ls) && early:
		// A filled field is still on the screen (lg also counts a password field a toggle turned into text), or the
		// password field without its mark in the same document, or the login step again: the site may be at work.
		return Result{}, false, false
	case r.Ls && r.Nq:
		// EF6 (bench F25): back at the login step and no request followed the send: the password never left the page.
		return result(LoginRejected, "login_step"), false, true
	case r.Ls:
		// EF6 (bench F25): back at the login step after the send: whether the site took the password is unknown (a bot
		// check that failed, an expired step), so never rejected or done.
		return result(Timeout, "login_step"), false, true
	case (r.Pw || r.Lg) && r.unanswered():
		// EF6 (bench F27): the form as the fill left it, and nothing answered the send: the password never reached the
		// site, so never rejected.
		return result(NotAccepted, "no_effect"), false, true
	case (r.Pw || r.Lg) && r.Cap && r.Ck && !r.Em:
		// EF7 (bench F34): a challenge came up after the send and the form is still shown, with no error message of the
		// site: the challenge held the send; never rejected. With the site's error message ("Incorrect password", a
		// challenge drawn only after it: SR-D L1) the site refused the password: rejected below, as before EF7.
		return result(Captcha, "password_form"), false, true
	case (r.Pw || r.Lg) && r.Nq:
		// EF7 (SR-D I2): the form changed (emptied, a message) but no request followed the send: the password never
		// reached the site, so never rejected.
		return result(Timeout, "no_request"), false, true
	case r.Pw || r.Lg:
		return result(Rejected, ""), false, true
	// Nothing is asked from here on.
	case r.Cap && early:
		// A challenge shows ("verifying you are human"): it may pass by itself, so the watch goes on.
		return Result{}, false, false
	case r.Cap:
		// The password went out and the site waits for a person to solve a challenge: never done (v1.4).
		return result(Captcha, "password_step"), false, true
	case r.Lo && early:
		// EF6: a log-in offered and no log-out control: a page on its way to the session may still change.
		return Result{}, false, false
	case r.Lo:
		// EF6 (bench F20's class): the page offers a log-in and shows no session: never done.
		return result(Timeout, "logged_out"), false, true
	case r.Es && early:
		// EF8 (bench F33): an interim answer (an HTTP error status): the site has not said its word yet.
		return Result{}, false, false
	case r.Es:
		return result(Timeout, "error_status"), false, true
	case early && (r.Mv || same >= sameDocDone):
		return result(Done, ""), false, true
	case early:
		return Result{}, false, false
	case r.Rs || r.Mv:
		return result(Done, ""), false, true
	default:
		// The page never settled and never moved: the watch could not tell whether the site took the password.
		return result(Timeout, "watch"), false, true
	}
}

// cancelRead sets the round's cancel mark and reads the slot in the same evaluation (SR-C I3), with a context of its
// own (the fill's may have ended): a slot still "armed" then is final, since the page function checks the mark before
// it decrypts. A final state stays in place (peek).
func (j *job) cancelRead(ctx context.Context, cfg map[string]any) roundState {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	raw, err := j.eval(cctx, readJS, map[string]any{"s": cfg["s"], "peek": true, "m": j.mark, "c": true}, "")
	var st roundState
	if err != nil || json.Unmarshal(raw, &st) != nil || st.S == "" {
		return roundState{S: "unknown"}
	}
	return st
}

// read reads the page's result slot ("none" when it has none, "unknown" when the page did not answer); peek leaves
// a final state in place.
func (j *job) read(ctx context.Context, cfg map[string]any, peek bool) roundState {
	raw, err := j.eval(ctx, readJS, map[string]any{"s": cfg["s"], "peek": peek}, "")
	var st roundState
	if err != nil || json.Unmarshal(raw, &st) != nil || st.S == "" {
		return roundState{S: "unknown"}
	}
	return st
}

// clear empties every field the fill filled and every password field of its tab (clear.js); false when it could not
// run.
func (j *job) clear(ctx context.Context) bool {
	if _, err := j.eval(ctx, clearJS, map[string]any{"m": j.mark}, ""); err != nil {
		j.log.Debug("fill: clear failed", "kind", string(kindOf(err)))
		return false
	}
	return true
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// sleep waits d or until ctx ends; false when ctx ended.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

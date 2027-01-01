package receiver

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devXpro/family-hub/pkg/contract/confirm"
	"github.com/devXpro/vault/fill"

	"github.com/devXpro/browser/internal/origin"
	"github.com/devXpro/browser/internal/store"
	wire "github.com/devXpro/browser/internal/vaultwire"
)

// The pull loop (vault docs/PROTOCOL.md §9.4), one per paired person for as long as the module runs (browser or not):
// poll with wait 25, act on the events in order, poll again. key_needed makes and publishes a short-lived key (once
// per request and round) for a target a running browser's browser_login bound, a sign-up's only after a look at its
// tab (the pre-check), whose refusal is reported instead; envelope opens it with that key and fills; cancel destroys a
// key; revoked ends the pairing.

func (m *Manager) pollLoop(ctx context.Context, r *person) {
	defer func() {
		m.mu.Lock()
		r.polling, r.cancel, r.pollStop = false, nil, nil
		r.lastPoll = time.Time{}
		m.mu.Unlock()
		m.kickLease(r) // the keeper releases the lease unless a fill still needs it
	}()
	backoff, limited := time.Duration(0), time.Duration(0)
	// The loop's first poll does not wait: vault counts the receiver online from its answer on, at once, and browser_login
	// waits for that (Ready). The polls after it are held.
	wait := 0
	for ctx.Err() == nil && !m.shutting.Load() {
		if !m.leased(r) {
			// Another process (the other side of a swap) may still poll for this person: this one polls only once
			// that lease is released or expired and its keeper took it (vault PROTOCOL §8.10).
			m.waitLease(ctx, r)
			continue
		}
		m.sweep(r)
		pr, err := m.load(r.p)
		if err != nil || pr == nil {
			return
		}
		key, err := pr.key()
		if err != nil {
			return
		}
		cctx, cancel := context.WithTimeout(forPerson(ctx, r.p), (pollWait+20)*time.Second)
		m.mu.Lock()
		await, held := r.awaitingEnvelope(), m.fresh(r)
		if held {
			r.pollStop = cancel // the keeper ends the poll if the lease goes while it is held
		}
		m.mu.Unlock()
		if !held {
			cancel()
			continue
		}
		if await {
			cctx = urgent(cctx) // the poll that brings the envelope once the person approves
		}
		var ans wire.PollAnswer
		err = m.cli.call(cctx, key, wire.OpPoll, wire.Poll{Common: m.common(pr), Wait: wait}, &ans)
		m.mu.Lock()
		r.pollStop = nil
		m.mu.Unlock()
		cancel()
		if ctx.Err() != nil || m.shutting.Load() {
			return
		}
		if !m.leased(r) {
			continue // the lease went during the poll: what it brought is for the process that holds it now
		}
		switch {
		case err == nil:
			wait = pollWait
			backoff, limited = 0, 0
			m.mu.Lock()
			r.lastPoll = m.now()
			r.checked = r.lastPoll
			if r.lastError == ErrUnreachable || r.lastError == ErrRateLimited {
				r.lastError = ""
			}
			seen := m.now()
			keep := seen.Sub(r.seenKept) >= seenEvery
			if keep {
				r.seenKept = seen
			}
			m.mu.Unlock()
			if keep {
				m.keepSeen(r.p, seen)
			}
			if m.handle(r, pr, ans.Events) {
				return
			}
			switch {
			case m.busyOnly(r, ans.Events):
				m.idle(ctx, r, busyWait)
			case len(ans.Events) > 0:
				sleep(ctx, m.cfg.EventGap)
			}
		case isCode(err, wire.ErrRevoked):
			m.revoked(r)
			return
		case isCode(err, wire.ErrRateLimited):
			m.setError(r, ErrRateLimited)
			limited = nextLimited(limited)
			sleep(ctx, max(limited, retryAfter(err)))
		default:
			m.setError(r, ErrUnreachable)
			backoff = next(backoff)
			m.log.Warn("a vault poll failed", "error", code(err))
			m.idle(ctx, r, max(backoff, retryAfter(err)))
		}
	}
}

func (m *Manager) setError(r *person, c string) {
	m.mu.Lock()
	r.lastError = c
	m.mu.Unlock()
}

func (m *Manager) idle(ctx context.Context, r *person, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-r.wake:
	case <-t.C:
	}
}

// awaitingEnvelope: a published key still waits for its envelope. m.mu is held.
func (r *person) awaitingEnvelope() bool {
	for _, rounds := range r.keys {
		for _, k := range rounds {
			if !k.published.IsZero() {
				return true
			}
		}
	}
	return false
}

// busyOnly: every event is an envelope already being filled or reported (vault repeats it until the report).
func (m *Manager) busyOnly(r *person, events []wire.Event) bool {
	if len(events) == 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ev := range events {
		if ev.Type != wire.EventEnvelope {
			return false
		}
		if dr := r.done[ev.Req]; !r.filling[ev.Req] && (dr == nil || !dr.reporting) {
			return false
		}
	}
	return true
}

// handle acts on a poll's events; true when the pairing ended.
func (m *Manager) handle(r *person, pr *Pairing, events []wire.Event) bool {
	for _, ev := range events {
		switch ev.Type {
		case wire.EventKeyNeeded:
			m.keyNeeded(r, pr, ev)
		case wire.EventCancel:
			m.cancel(r, ev.Req, ev.Round)
		case wire.EventEnvelope:
			m.envelope(r, pr, ev)
		case wire.EventRevoked:
			m.revoked(r)
			return true
		}
	}
	return false
}

func (m *Manager) keyNeeded(r *person, pr *Pairing, ev wire.Event) {
	if !wire.RequestID.MatchString(ev.Req) || ev.Round < 1 || ev.Round > 9 {
		return
	}
	now := m.now()
	if ev.NotAfter <= now.Unix() || ev.NotAfter > now.Add(maxKeyAhead+clockSkew).Unix() {
		return
	}
	switch ev.Mode {
	case "":
	case wire.ModeSignup:
		if !signupEvent(ev) {
			m.log.Warn("key_needed refused: a sign-up without one site or a login", "req", ev.Req)
			return // vault times the request out (receiver_offline)
		}
	default:
		m.log.Warn("key_needed refused: an unknown mode", "req", ev.Req)
		return
	}
	m.mu.Lock()
	if _, finished := r.done[ev.Req]; finished || r.filling[ev.Req] || r.checks[ev.Req] {
		m.mu.Unlock()
		return
	}
	label, bound := m.boundLabel(r, ev.Target)
	if !bound {
		if ev.Mode == wire.ModeSignup {
			// A sign-up may end in keying (vault PROTOCOL §8.6): the assistant is told to get the target again.
			dr := m.refused(r, ev.Req, wire.OutcomeTargetGone, "unbound")
			r.busy++
			m.mu.Unlock()
			m.group.Go(func() {
				defer m.unbusy(r)
				m.report(r, pr, ev.Req, dr)
			})
			return
		}
		// Not a login the person's own assistant prepared with browser_login in a browser that still runs: its fill
		// would be refused (openAndFill), so the person is never asked on the phone for it. With no key, Vault ends
		// the request as receiver_offline, whose words tell the assistant to check the browser and log in again.
		m.mu.Unlock()
		m.log.Debug("no key for a target no running browser prepared", "req", ev.Req)
		return
	}
	rounds := r.keys[ev.Req]
	if rounds == nil {
		rounds = map[int]*shortKey{}
		r.keys[ev.Req] = rounds
	}
	k := rounds[ev.Round]
	if k == nil && ev.Mode == wire.ModeSignup {
		if len(r.checks) >= maxPrechecks {
			// Poll answers are not signed: a flood of sign-up events must not drive the person's tab (SR-A I5). Vault
			// repeats key_needed with the next poll.
			m.mu.Unlock()
			m.log.Debug("key_needed deferred: pre-checks are running", "req", ev.Req)
			return
		}
		// A sign-up's tab is looked at before any key exists for it (vault PROTOCOL §9.4): its key carries the form's
		// rules, and a refusal ends the request before the phone rings. The pre-check keeps the lease, as a fill does.
		r.checks[ev.Req] = true
		r.busy++
		m.mu.Unlock()
		m.group.Go(func() {
			defer m.unbusy(r)
			m.precheck(r, pr, ev, label)
		})
		return
	}
	if k == nil {
		var err error
		if k, err = newKey(ev.NotAfter, ev.Target, "", nil); err != nil {
			m.mu.Unlock()
			return
		}
		rounds[ev.Round] = k
	}
	m.mu.Unlock()
	m.publish(r, pr, ev, k, label)
}

// signupEvent reports whether a sign-up's key_needed names exactly one origin and a login of 1 to 256 bytes without
// NUL or control characters (vault PROTOCOL §9.4).
func signupEvent(ev wire.Event) bool {
	origins, err := origin.Parse(ev.Site)
	if err != nil || len(origins) != 1 || ev.Login == "" || len(ev.Login) > maxSignupLen ||
		!utf8.ValidString(ev.Login) {
		return false
	}
	for _, c := range ev.Login {
		if c < 0x20 || c == 0x7f || c >= 0x80 && c < 0xa0 {
			return false
		}
	}
	return true
}

// newKey makes a short-lived key for target: a sign-up's with its mode and its form's rules.
func newKey(notAfter int64, target, mode string, rules *wire.Rules) (*shortKey, error) {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &shortKey{priv: priv, pub: priv.PublicKey().Bytes(), notAfter: notAfter, mode: mode, rules: rules,
		target: target}, nil
}

// refused ends a request this receiver will not take a key for (a sign-up's pre-check refused it, or its target is not
// bound): its outcome is kept for the report and the status, its keys go. m.mu is held.
func (m *Manager) refused(r *person, req, outcome, detail string) *doneReq {
	dr := &doneReq{outcome: outcome, detail: detail, at: m.now()}
	r.done[req] = dr
	delete(r.keys, req)
	r.recent = append(r.recent, Fill{Req: req, Outcome: outcome, At: m.now().UTC()})
	if len(r.recent) > recentFills {
		r.recent = r.recent[len(r.recent)-recentFills:]
	}
	return dr
}

// precheck runs a sign-up's pre-check on the bound tab (Filler.Precheck, at most precheckFor): a refusal is reported
// and no key exists; a pass makes the key and publishes it with the mode and the form's rules.
func (m *Manager) precheck(r *person, pr *Pairing, ev wire.Event, label string) {
	outcome, detail, rules := m.runPrecheck(r.p, ev)
	m.mu.Lock()
	delete(r.checks, ev.Req)
	if _, finished := r.done[ev.Req]; finished || r.filling[ev.Req] {
		m.mu.Unlock()
		return
	}
	if outcome != "" {
		dr := m.refused(r, ev.Req, outcome, detail)
		m.mu.Unlock()
		m.log.Info("sign-up refused before the phone", "req", ev.Req, "outcome", outcome, "detail", detail)
		m.report(r, pr, ev.Req, dr)
		m.signal(r)
		return
	}
	rounds := r.keys[ev.Req]
	if rounds == nil {
		rounds = map[int]*shortKey{}
		r.keys[ev.Req] = rounds
	}
	k := rounds[ev.Round]
	if k == nil {
		var err error
		if k, err = newKey(ev.NotAfter, ev.Target, wire.ModeSignup, &rules); err != nil {
			m.mu.Unlock()
			return
		}
		rounds[ev.Round] = k
	}
	m.mu.Unlock()
	m.publish(r, pr, ev, k, label)
}

// precheckOutcomes are the outcomes vault takes from a sign-up's pre-check (PROTOCOL §8.6); any other refusal goes as
// backend_unavailable with the outcome as its detail.
var precheckOutcomes = []string{wire.OutcomeWrongSite, wire.OutcomeTargetGone, wire.OutcomeNoSignupForm,
	wire.OutcomeLoginMismatch, wire.OutcomePasswordRules, wire.OutcomeBackendUnavailable}

// runPrecheck asks the person's browser whether the target's tab holds a sign-up form a fill may take. It returns ""
// and the form's rules when it does, else the outcome and detail to report.
func (m *Manager) runPrecheck(p store.Person, ev wire.Event) (outcome, detail string, rules wire.Rules) {
	session, tab, ok := ParseTarget(ev.Target)
	if !ok {
		return wire.OutcomeTargetGone, "target", wire.Rules{}
	}
	origins, err := origin.Parse(ev.Site)
	if err != nil {
		return wire.OutcomeWrongSite, "site", wire.Rules{}
	}
	ctx, cancel := context.WithTimeout(m.ctx, precheckFor)
	defer cancel()
	res := m.cfg.Filler.Precheck(ctx, p, PrecheckRequest{Session: session, Tab: tab, Origins: origins, Login: ev.Login})
	detail = res.Detail
	if !wire.DetailCode.MatchString(detail) {
		detail = ""
	}
	switch {
	case res.Outcome == "":
		return "", "", wireRules(res.Rules)
	case slices.Contains(precheckOutcomes, res.Outcome):
		return res.Outcome, detail, wire.Rules{}
	case wire.DetailCode.MatchString(res.Outcome):
		return wire.OutcomeBackendUnavailable, res.Outcome, wire.Rules{}
	}
	return wire.OutcomeBackendUnavailable, "", wire.Rules{}
}

// wireRules are the pre-check's rules as the key op carries them: lengths within 0..wire.MaxRuleLength, texts within
// wire.MaxRuleText bytes of valid UTF-8, else left out.
func wireRules(r fill.Rules) wire.Rules {
	w := wire.Rules{MinLength: min(max(r.MinLength, 0), wire.MaxRuleLength),
		MaxLength: min(max(r.MaxLength, 0), wire.MaxRuleLength), Pattern: r.Pattern, PasswordRules: r.PasswordRules}
	if len(w.Pattern) > wire.MaxRuleText || !utf8.ValidString(w.Pattern) {
		w.Pattern = ""
	}
	if len(w.PasswordRules) > wire.MaxRuleText || !utf8.ValidString(w.PasswordRules) {
		w.PasswordRules = ""
	}
	return w
}

// publish signs and publishes a request's short-lived key (vault PROTOCOL §8.6), at most every republish: a sign-up's
// with its mode and rules.
func (m *Manager) publish(r *person, pr *Pairing, ev wire.Event, k *shortKey, label string) {
	now := m.now()
	m.mu.Lock()
	if !k.published.IsZero() && now.Sub(k.published) < republish {
		m.mu.Unlock()
		return
	}
	pub, notAfter, mode, rules := k.pub, k.notAfter, k.mode, k.rules
	m.mu.Unlock()
	// A key is the round's for good (a second one for the round revokes the receiver, §8.9 rule 1): only the holder
	// of a fresh lease that the volume still names publishes one, and nothing once the shutdown began.
	if m.shutting.Load() || !m.leased(r) || !m.fenced(r) {
		return
	}
	idKey, err := pr.key()
	if err != nil {
		return
	}
	sig, err := confirm.Sign(idKey, confirm.ReceiverKeyStatement(pr.Issuer, wire.Module, pr.Rcv, pub, notAfter, ev.Req))
	if err != nil {
		return
	}
	// Not ended with the poll loop: the loop, and so the lease, waits for a key on its way, which then has landed or
	// failed before another process can poll; keyFor keeps it within the lease's life.
	cctx, cancel := context.WithTimeout(urgent(m.ctx), keyFor) // vault waits 10 s for it: ahead of polls (SR1 M5)
	defer cancel()
	err = m.cli.call(cctx, idKey, wire.OpKey, wire.Key{Common: m.common(pr), Req: ev.Req, Round: ev.Round,
		Kid: confirm.KID(pub), Pub: confirm.Encode(pub), NotAfter: notAfter, Sig: confirm.Encode(sig), Label: label,
		Mode: mode, Rules: rules}, nil)
	if err != nil {
		if isCode(err, wire.ErrRevoked) {
			m.revoked(r)
			return
		}
		m.log.Warn("a key was not published", "req", ev.Req, "round", ev.Round, "error", code(err))
		return
	}
	m.mu.Lock()
	k.published = m.now()
	m.mu.Unlock()
	m.log.Info("key published", "req", ev.Req, "round", ev.Round, "kid", confirm.KID(pub), "mode", mode)
}

func (m *Manager) cancel(r *person, req string, round int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rounds := r.keys[req]
	if rounds == nil {
		return
	}
	if round == 0 {
		delete(r.keys, req)
	} else {
		delete(rounds, round)
		if len(rounds) == 0 {
			delete(r.keys, req)
		}
	}
}

// sweep destroys keys past their not_after and forgets old outcomes.
func (m *Manager) sweep(r *person) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for req, rounds := range r.keys {
		for round, k := range rounds {
			if k.notAfter <= now.Unix() {
				delete(rounds, round)
			}
		}
		if len(rounds) == 0 {
			delete(r.keys, req)
		}
	}
	for req, dr := range r.done {
		if now.Sub(dr.at) > doneKeep {
			delete(r.done, req)
		}
	}
}

// envelope starts the fill of an envelope, or repeats the report of one already filled. Either keeps the person's
// lease until it ends (busy). None starts once the shutdown began: the envelope waits in vault for the next process.
func (m *Manager) envelope(r *person, pr *Pairing, ev wire.Event) {
	if !wire.RequestID.MatchString(ev.Req) || m.shutting.Load() || !m.fenced(r) {
		return
	}
	m.mu.Lock()
	if dr := r.done[ev.Req]; dr != nil {
		r.busy++
		m.mu.Unlock()
		m.group.Go(func() {
			defer m.unbusy(r)
			m.report(r, pr, ev.Req, dr)
		})
		return
	}
	if r.filling[ev.Req] {
		m.mu.Unlock()
		return
	}
	r.filling[ev.Req] = true
	r.busy++
	rounds := r.keys[ev.Req] // whatever happens, the keys of this request go now (§9.5 step 2)
	delete(r.keys, ev.Req)
	m.mu.Unlock()
	m.group.Go(func() {
		defer m.unbusy(r)
		outcome, detail := m.openAndFill(r, pr, ev.Req, ev.Envelope, rounds)
		dr := &doneReq{outcome: outcome, detail: detail, at: m.now()}
		m.mu.Lock()
		delete(r.filling, ev.Req)
		r.done[ev.Req] = dr
		r.recent = append(r.recent, Fill{Req: ev.Req, Outcome: outcome, At: m.now().UTC()})
		if len(r.recent) > recentFills {
			r.recent = r.recent[len(r.recent)-recentFills:]
		}
		m.mu.Unlock()
		m.log.Info("vault fill finished", "req", ev.Req, "outcome", outcome, "detail", detail)
		m.report(r, pr, ev.Req, dr)
		m.signal(r)
	})
}

// Value keys of vault's add form: the device-sealed values and the bound site.
const (
	keyLogin    = "login"
	keyPassword = "password"
	keySite     = "site"
)

// fillContext is the context vault puts in its confirmation (vault docs/PROTOCOL.md §7.2), signed by the phone.
type fillContext struct {
	V      int    `json:"v"`
	Req    string `json:"req"`
	Rcv    string `json:"rcv"`
	Alias  string `json:"alias,omitempty"`
	Target string `json:"target"`
	Exp    int64  `json:"exp"`
	// Mode (v1.4) is wire.ModeSignup for a sign-up, absent for a login: the mode is taken only from here.
	Mode string `json:"mode,omitempty"`
}

// openAndFill opens an envelope with the request's key and checks all of it (§9.5) before the values reach a fill:
// the HPKE binding, the device signature and its pin, the context (its mode and target the key's), the target and the
// values.
func (m *Manager) openAndFill(r *person, pr *Pairing, req, value string, rounds map[int]*shortKey) (string, string) {
	kid, _, err := confirm.ParseEnvelope(value)
	if err != nil {
		return wire.OutcomeEnvelopeInvalid, "format"
	}
	var priv *ecdh.PrivateKey
	mode, keyTarget := "", ""
	for _, k := range rounds {
		if confirm.KID(k.pub) == kid && k.notAfter > m.now().Unix() {
			priv, mode, keyTarget = k.priv, k.mode, k.target
		}
	}
	clear(rounds)
	if priv == nil {
		return wire.OutcomeEnvelopeInvalid, "no_key"
	}
	env, err := confirm.OpenEnvelope(priv, value, pr.Issuer, wire.Module, pr.Rcv, wire.Module+":"+req)
	if err != nil {
		if errors.Is(err, confirm.ErrSignature) || errors.Is(err, confirm.ErrKey) {
			return wire.OutcomeEnvelopeInvalid, "signature"
		}
		return wire.OutcomeEnvelopeInvalid, "open"
	}
	defer func() {
		clear(env.Values)
		clear(env.Bound)
	}()
	dev, err := confirm.DecodeKey(env.DevicePub)
	if err != nil {
		return wire.OutcomeEnvelopeInvalid, "signature"
	}
	if !slices.Contains(pr.Devices, confirm.Encode(dev)) {
		m.setError(r, ErrDeviceChanged)
		m.log.Warn("an envelope from another phone than the one paired: nothing filled; pair again",
			"req", req, "device", confirm.Fingerprint(dev))
		return wire.OutcomeEnvelopeInvalid, ErrDeviceChanged
	}
	var c fillContext
	if err := json.Unmarshal([]byte(env.Context), &c); err != nil || c.V != 1 || c.Req != req || c.Rcv != pr.Rcv ||
		c.Exp <= m.now().Unix() || c.Mode != "" && c.Mode != wire.ModeSignup {
		return wire.OutcomeEnvelopeInvalid, "context"
	}
	if (c.Mode == wire.ModeSignup) != env.Mint {
		// The phone marks a mint's envelope under its signature (SR-A M1): a sign-up's values are only ones it just
		// made, and a stored login's never go into a sign-up form, whatever the module's context says.
		return wire.OutcomeEnvelopeInvalid, "mode"
	}
	if c.Mode != mode {
		// A sign-up's envelope only for a key published after its tab passed the pre-check, a login's only for a
		// login's key (SR-A M1: an honest login's key never opens an envelope marked sign-up).
		return wire.OutcomeEnvelopeInvalid, "mode"
	}
	if c.Target != keyTarget {
		return wire.OutcomeEnvelopeInvalid, "target" // the key was published for another target
	}
	session, tab, ok := ParseTarget(c.Target) // the target only from the signed context
	if !ok {
		return wire.OutcomeEnvelopeInvalid, "target"
	}
	m.mu.Lock()
	_, bound := m.boundLabel(r, c.Target)
	m.mu.Unlock()
	if !bound {
		// Not a login the person's own assistant asked for with browser_login in the last 30 minutes.
		return wire.OutcomeTargetGone, "unbound"
	}
	site, ok := env.Bound[keySite]
	if !ok {
		return wire.OutcomeEnvelopeInvalid, "values"
	}
	origins, err := origin.Parse(site)
	if err != nil {
		return wire.OutcomeEnvelopeInvalid, "values"
	}
	login := env.Values[keyLogin]
	password, okP := env.Values[keyPassword]
	if !okP || password == "" || strings.IndexByte(login, 0) >= 0 || strings.IndexByte(password, 0) >= 0 {
		return wire.OutcomeEnvelopeInvalid, "values"
	}
	if c.Mode == wire.ModeSignup && (login == "" || len(login) > maxSignupLen) {
		return wire.OutcomeEnvelopeInvalid, "values" // a sign-up registers a login: never a password-only one
	}
	fr := FillRequest{Session: session, Tab: tab, Origins: origins, URL: origin.LoginURL(site), Mode: c.Mode,
		Login: []byte(login), Password: []byte(password), Deadline: m.now().Add(FillGateWait + maxFill), Within: maxFill}
	defer func() {
		clear(fr.Login)
		clear(fr.Password)
	}()
	ctx, cancel := context.WithDeadline(m.ctx, fr.Deadline)
	defer cancel()
	res := m.cfg.Filler.Fill(ctx, r.p, fr)
	if !ValidOutcome(res.Outcome) {
		res = FillResult{Outcome: wire.OutcomeBackendUnavailable, Detail: "outcome"}
	}
	if !wire.DetailCode.MatchString(res.Detail) {
		res.Detail = ""
	}
	return res.Outcome, res.Detail
}

// ValidOutcome reports whether o is one of the outcomes vault takes in a report (PROTOCOL §9.7).
func ValidOutcome(o string) bool {
	switch o {
	case wire.OutcomeDone, wire.OutcomeNeedsCode, wire.OutcomeRejected, wire.OutcomeWrongSite, wire.OutcomeNoLoginForm,
		wire.OutcomeTargetGone, wire.OutcomeBackendUnavailable, wire.OutcomeTimeout, wire.OutcomeEnvelopeInvalid,
		wire.OutcomeNotAccepted, wire.OutcomeLoginRejected, wire.OutcomeLoginSent, wire.OutcomeCaptcha, wire.OutcomeSignedUp,
		wire.OutcomeSignupUnclear, wire.OutcomeNoSignupForm, wire.OutcomeLoginMismatch, wire.OutcomePasswordRules:
		return true
	}
	return false
}

// olderOutcome is the nearest outcome an older vault knows, for the outcomes it does not; "" for the rest (vaultd's,
// PROTOCOL §9.7): before v1.1.1 not_accepted, login_rejected and login_sent, before v1.4 captcha. A sign-up's outcomes
// have none: a vault that asks for a sign-up knows them.
func olderOutcome(o string) string {
	switch o {
	case wire.OutcomeNotAccepted, wire.OutcomeLoginRejected:
		return wire.OutcomeRejected
	case wire.OutcomeLoginSent:
		return wire.OutcomeNeedsCode // the session goes on in the tab, as after a code request
	case wire.OutcomeCaptcha:
		// The site waits for a person in the tab, and the record is not touched (a done would mark it used and confirm
		// a sign-up's password).
		return wire.OutcomeLoginSent
	}
	return ""
}

// report sends a request's outcome, retried for up to a minute; a repeated envelope event repeats it. An older vault
// refuses the outcomes it does not know as invalid: the report then goes once more, at once, with the nearest outcome
// it knows and the real one as the detail (the status keeps the real one).
func (m *Manager) report(r *person, pr *Pairing, req string, dr *doneReq) {
	m.mu.Lock()
	if dr.reported || dr.reporting {
		m.mu.Unlock()
		return
	}
	dr.reporting = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		dr.reporting = false
		m.mu.Unlock()
	}()
	key, err := pr.key()
	if err != nil {
		return
	}
	until := m.now().Add(reportFor)
	backoff := time.Duration(0)
	for {
		if !m.fenced(r) {
			return // another process holds the lease now: it answers for the person (SR2 I3)
		}
		m.mu.Lock()
		outcome, detail := dr.outcome, dr.detail
		if dr.older {
			outcome, detail = olderOutcome(dr.outcome), dr.outcome
		}
		m.mu.Unlock()
		cctx, cancel := context.WithTimeout(urgent(m.ctx), 15*time.Second)
		err := m.cli.call(cctx, key, wire.OpReport, wire.Report{Common: m.common(pr), Req: req,
			Outcome: outcome, Detail: detail}, nil)
		cancel()
		if err == nil {
			m.mu.Lock()
			dr.reported = true
			m.mu.Unlock()
			return
		}
		if isCode(err, wire.ErrRevoked) {
			m.revoked(r)
			return
		}
		if isCode(err, wire.ErrInvalid) && outcome == dr.outcome && olderOutcome(dr.outcome) != "" {
			m.mu.Lock()
			dr.older = true
			m.mu.Unlock()
			m.log.Info("vault does not know the outcome: reported again as the nearest it knows", "req", req,
				"outcome", dr.outcome, "sent_as", olderOutcome(dr.outcome))
			continue
		}
		if isCode(err, wire.ErrInvalid) || isCode(err, wire.ErrDenied) {
			m.log.Warn("vault refused a report", "req", req, "error", code(err))
			return
		}
		backoff = next(backoff)
		if m.now().Add(backoff).After(until) || m.ctx.Err() != nil || m.shutting.Load() {
			m.log.Warn("a report was not delivered", "req", req, "error", code(err))
			return
		}
		sleep(m.ctx, max(backoff, retryAfter(err)))
	}
}

// The polling lease (vault PROTOCOL §8.10: one process polls for a sealed receiver at a time). One keeper per person
// (keep) is the only one that touches the person's lease on the volume: it takes the lease when it is free or
// expired, renews it every LeaseBeat, and releases it as soon as nothing here needs it. The poll loop needs it, and so
// do a fill, a report and a first poll in flight (busy), so that the next process never sees, and answers, an
// envelope this one still fills: a swap's new process polls only after the old one's fill has finished or failed.

// keepLease starts the person's lease keeper unless one runs. m.mu is held.
func (m *Manager) keepLease(r *person) {
	if m.cfg.Leases == nil {
		return
	}
	if r.keeping {
		m.kickLease(r)
		return
	}
	r.keeping = true
	done := make(chan struct{})
	r.kept = done
	m.group.Go(func() {
		defer close(done)
		m.keep(r)
	})
}

// kickLease wakes the keeper: what needs the lease changed.
func (m *Manager) kickLease(r *person) {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// unbusy ends a fill, a report or a first poll: the keeper releases the lease once nothing else needs it.
func (m *Manager) unbusy(r *person) {
	m.mu.Lock()
	r.busy--
	m.mu.Unlock()
	m.kickLease(r)
}

// needLease: the poll loop runs, or a fill, a report or a first poll is in flight. m.mu is held.
func (m *Manager) needLease(r *person) bool {
	return m.ctx.Err() == nil && (r.polling || r.busy > 0)
}

func (m *Manager) keep(r *person) {
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
		case <-r.kick:
		case <-t.C:
		}
		m.mu.Lock()
		need := m.needLease(r)
		m.mu.Unlock()
		if need {
			t.Reset(m.renew(r))
			continue
		}
		m.dropLease(r)
		m.mu.Lock()
		if !m.needLease(r) { // nothing asked for it again while it went
			r.keeping = false
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		t.Reset(0)
	}
}

// renew takes or renews the lease and gives the time to the next try. A lease another process holds, or one no
// renewal kept fresh, ends the poll in flight.
func (m *Manager) renew(r *person) time.Duration {
	now := m.now()
	ok, err := m.cfg.Leases.TryLease(r.p, m.cfg.Owner, now, m.cfg.LeaseTTL)
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case err != nil:
		// Left as it was: unless a later try renews it in time, it goes stale below.
		m.log.Warn("the polling lease could not be renewed", "error", err.Error())
	case ok:
		if !r.leased {
			select {
			case r.held <- struct{}{}:
			default:
			}
		}
		r.leased, r.leaseAt = true, now
	default:
		if r.leased {
			m.log.Warn("another process holds the polling lease now: this one stops polling for the person")
		}
		r.leased = false
	}
	if !m.fresh(r) {
		r.leased = false
		if r.pollStop != nil {
			r.pollStop()
		}
		return m.cfg.LeaseRetry
	}
	return m.cfg.LeaseBeat
}

// dropLease gives the person's lease up (ReleaseLease drops it only while it is this process's).
func (m *Manager) dropLease(r *person) {
	m.mu.Lock()
	r.leased = false
	m.mu.Unlock()
	if err := m.cfg.Leases.ReleaseLease(r.p, m.cfg.Owner); err != nil {
		m.log.Warn("the polling lease could not be released; it expires", "error", err.Error())
	}
}

// leased reports whether this process holds the person's lease, renewed recently enough that no other process can
// take it over before a call started now ends (keyFor ≤ LeaseBeat). Without Leases (one process alone) it holds.
func (m *Manager) leased(r *person) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fresh(r)
}

// fresh is leased with m.mu held.
func (m *Manager) fresh(r *person) bool {
	if m.cfg.Leases == nil {
		return true
	}
	return r.leased && m.now().Sub(r.leaseAt) < m.cfg.LeaseTTL-m.cfg.LeaseBeat
}

// waitLease waits for the keeper to take the lease, for LeaseRetry at most.
func (m *Manager) waitLease(ctx context.Context, r *person) {
	t := time.NewTimer(m.cfg.LeaseRetry)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-r.held:
	case <-t.C:
	}
}

// ValidDetail reports whether d has the form of a report's detail code.
func ValidDetail(d string) bool { return wire.DetailCode.MatchString(d) }

// fenced re-reads the person's lease on the volume and reports whether it still names this process (SR2 I3). A fresh
// lease is measured on this process's clock; a clock step could let another process take it over while this one
// still counts it fresh. Right before a key is published, a fill starts or a report goes, the file decides.
func (m *Manager) fenced(r *person) bool {
	if m.cfg.Leases == nil {
		return true
	}
	l, ok := m.cfg.Leases.LeaseOf(r.p)
	if !ok || l.Owner != m.cfg.Owner {
		m.log.Warn("the polling lease names another process: this one does not act for the person")
		return false
	}
	return true
}

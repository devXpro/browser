package receiver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"slices"
	"time"

	"github.com/devXpro/family-hub/pkg/contract/confirm"

	"github.com/devXpro/browser/internal/store"
	wire "github.com/devXpro/browser/internal/vaultwire"
)

// Pairing v2 (vault docs/PROTOCOL.md §8.3): the receiver makes an identity key and asks vault to keep it pending
// (pair_start); the person enters its code (the key's fingerprint) in Vault's "Connect a computer" on the iPhone and
// approves with one Face ID; pair_wait then answers the pairing, with the phone that approved, which is pinned.

// StartPair starts a pairing for the person: their code shows in Status until the person enters it or it lapses (10
// minutes). A pairing in progress is kept.
func (m *Manager) StartPair(ctx context.Context, p store.Person) error {
	pr, err := m.load(p)
	if err != nil {
		return err
	}
	if pr != nil {
		return ErrAlreadyPaired
	}
	m.mu.Lock()
	if m.forgottenLocked(p) {
		m.mu.Unlock()
		return ErrVault
	}
	r := m.get(p)
	if r.pend != nil && m.now().Before(r.pend.expires) || r.starting {
		m.mu.Unlock()
		return nil
	}
	now := m.now()
	old := func(at time.Time) bool { return now.Sub(at) >= time.Hour }
	r.pairs, m.pairs = slices.DeleteFunc(r.pairs, old), slices.DeleteFunc(m.pairs, old)
	family := slices.DeleteFunc(m.familyPairs[p.Acc], old)
	if len(r.pairs) >= MaxPairsPerHour || len(family) >= MaxPairsPerHourFamily || len(m.pairs) >= MaxPairsPerHourAll {
		m.familyPairs[p.Acc] = family
		m.mu.Unlock()
		return ErrTooManyPairings
	}
	r.pairs, m.pairs, m.familyPairs[p.Acc] = append(r.pairs, now), append(m.pairs, now), append(family, now)
	r.starting = true
	inst := r.inst
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		r.starting = false
		m.mu.Unlock()
	}()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	pub := confirm.PublicKey(priv)
	var ans wire.PairStartAnswer
	cctx, cancel := context.WithTimeout(forPerson(ctx, p), 20*time.Second)
	err = m.cli.call(cctx, priv, wire.OpPairStart, wire.PairStart{Pub: confirm.Encode(pub), Name: Name,
		Backends: []string{wire.BackendBrowser}, Mode: Mode, TS: m.now().Unix(), N: wire.Nonce(),
		Inst: inst}, &ans)
	cancel()
	if err != nil {
		m.log.Warn("vault refused pair_start", "error", code(err))
		if isCode(err, wire.ErrRateLimited) {
			return ErrBusy
		}
		return ErrVault
	}
	if ans.Code != wire.PairCode(confirm.Fingerprint(pub)) || ans.Hub != m.cfg.Issuer ||
		ans.ExpiresAt <= m.now().Unix() {
		m.log.Warn("vault's pair_start answer is not valid: not pairing")
		return ErrVault
	}
	pctx, pcancel := context.WithCancel(m.ctx)
	pd := &pending{priv: priv, pub: pub, issuer: ans.Hub, name: Name, expires: time.Unix(ans.ExpiresAt, 0),
		phase: PhaseScan, cancel: pcancel}
	m.mu.Lock()
	if r.pend != nil {
		r.pend.cancel()
	}
	r.pend, r.lastError = pd, ""
	m.mu.Unlock()
	m.log.Info("vault pairing started") // never the code: whoever reads the logs could enter it first (SR1 L4)
	m.group.Add(1)
	go func() {
		defer m.group.Done()
		m.pairWait(pctx, r, pd)
	}()
	return nil
}

// CancelPair ends the person's pairing in progress, if any.
func (m *Manager) CancelPair(p store.Person) {
	m.mu.Lock()
	r := m.people[p]
	var pd *pending
	if r != nil {
		pd, r.pend = r.pend, nil
	}
	m.mu.Unlock()
	if pd != nil {
		pd.cancel()
	}
}

func (m *Manager) endPair(r *person, pd *pending, why string) {
	pd.cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.pend != pd {
		return
	}
	r.pend, r.lastError = nil, why
	if why != "" {
		m.log.Warn("vault pairing ended unpaired", "reason", why)
	}
}

func (m *Manager) pairWait(ctx context.Context, r *person, pd *pending) {
	backoff, limited := time.Duration(0), time.Duration(0)
	stop := pd.expires.Add(pairGrace)
	for {
		if ctx.Err() != nil {
			m.endPair(r, pd, "")
			return
		}
		if m.now().After(stop) {
			m.endPair(r, pd, ErrPairExpired)
			return
		}
		var ans wire.PairWaitAnswer
		start := m.now()
		cctx, cancel := context.WithTimeout(forPerson(ctx, r.p), (wire.MaxWait+20)*time.Second)
		err := m.cli.call(cctx, pd.priv, wire.OpPairWait, wire.PairWait{Pub: confirm.Encode(pd.pub),
			Wait: wire.MaxWait, TS: m.now().Unix(), N: wire.Nonce(), Inst: r.inst}, &ans)
		cancel()
		if ctx.Err() != nil {
			m.endPair(r, pd, "")
			return
		}
		switch {
		case err == nil:
			backoff, limited = 0, 0
			switch ans.Status {
			case wire.PairWaiting, wire.PairConfirming:
				m.mu.Lock()
				if ans.Status == wire.PairConfirming {
					pd.phase = PhaseConfirm
					if wire.ReceiverName.MatchString(ans.Name) {
						pd.name = ans.Name
					}
				}
				m.mu.Unlock()
			case wire.PairPaired:
				m.finishPair(r, pd, ans)
				return
			case wire.PairDenied:
				m.endPair(r, pd, ErrPairDenied)
				return
			case wire.PairExpired:
				m.endPair(r, pd, ErrPairExpired)
				return
			}
			if m.now().Sub(start) < time.Second {
				sleep(ctx, 2*time.Second)
			}
		case isCode(err, wire.ErrDenied):
			m.endPair(r, pd, ErrPairExpired)
			return
		case isCode(err, wire.ErrRateLimited):
			limited = nextLimited(limited)
			sleep(ctx, max(limited, retryAfter(err)))
		default:
			backoff = next(backoff)
			sleep(ctx, max(backoff, retryAfter(err)))
		}
	}
}

// finishPair checks the approved pairing and keeps it, sealed, with the phone that approved it pinned.
func (m *Manager) finishPair(r *person, pd *pending, ans wire.PairWaitAnswer) {
	dev, derr := confirm.DecodeKey(ans.Device)
	if !wire.ReceiverID.MatchString(ans.Rcv) || !wire.Capability.MatchString(ans.Cap) ||
		!wire.ReceiverName.MatchString(ans.Name) || ans.Fingerprint != confirm.Fingerprint(pd.pub) || derr != nil ||
		ans.Hub != "" && ans.Hub != pd.issuer {
		m.log.Warn("vault's paired answer is not valid: not paired")
		m.endPair(r, pd, ErrPairInvalid)
		return
	}
	der, err := x509.MarshalPKCS8PrivateKey(pd.priv)
	if err != nil {
		m.endPair(r, pd, ErrStore)
		return
	}
	pr := &Pairing{V: 1, Issuer: pd.issuer, Name: ans.Name, Rcv: ans.Rcv, Cap: ans.Cap, Key: der,
		Devices: []string{confirm.Encode(dev)}, Inst: r.inst, PairedAt: m.now().UTC()}
	if err := m.save(r.p, pr); errors.Is(err, errForgotten) {
		m.endPair(r, pd, "") // the person was deleted meanwhile: nothing of theirs is kept
		return
	} else if err != nil {
		m.log.Error("a pairing could not be kept: disconnect it in Vault and connect again", "error", err.Error())
		m.endPair(r, pd, ErrStore)
		return
	}
	m.endPair(r, pd, "")
	m.log.Info("vault paired", "rcv", pr.Rcv, "device", confirm.Fingerprint(dev))
	defer m.Activate(r.p) // then it stays online (R7 M1), browser or not; not once the shutdown began
	// The first authenticated call ends vault's copy of the capability in clear (PROTOCOL §8.3 step 5): a poll without
	// wait, under the person's lease like every poll. Once the shutdown began, the next process's first poll does it.
	m.mu.Lock()
	if m.shutting.Load() {
		m.mu.Unlock()
		return
	}
	r.busy++
	m.keepLease(r)
	m.mu.Unlock()
	defer m.unbusy(r)
	cctx, cancel := context.WithTimeout(forPerson(m.ctx, r.p), 20*time.Second) // not the pairing's: endPair ended it
	defer cancel()
	for !m.leased(r) {
		if cctx.Err() != nil {
			m.log.Warn("the first poll after pairing waited in vain for the polling lease")
			return
		}
		m.waitLease(cctx, r)
	}
	var poll wire.PollAnswer
	if err := m.cli.call(cctx, mustKey(pr), wire.OpPoll, wire.Poll{Common: m.common(pr), Wait: 0},
		&poll); err != nil {
		m.log.Warn("the first poll after pairing failed", "error", code(err))
		return
	}
	m.mu.Lock()
	r.checked = m.now() // the tab's «Проверено» right after the pairing
	m.mu.Unlock()
}

func mustKey(pr *Pairing) *ecdsa.PrivateKey {
	k, err := pr.key()
	if err != nil {
		panic(err) // unreachable: the key was just made
	}
	return k
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func next(b time.Duration) time.Duration {
	if b == 0 {
		return time.Second
	}
	return min(2*b, maxBackoff)
}

func nextLimited(b time.Duration) time.Duration {
	if b == 0 {
		return minLimited
	}
	return min(2*b, maxLimited)
}

package session_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devXpro/browser/internal/receiver"
	"github.com/devXpro/browser/internal/session"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/vaulttest"
	"github.com/devXpro/browser/internal/worker"
	"github.com/devXpro/browser/internal/workertest"
)

// The SR4 round (reports/SR4-vault-presence.md).

// sessionFiller lets the real receiver fill into the session manager, which is made after it.
type sessionFiller struct{ m *session.Manager }

func (f *sessionFiller) Fill(ctx context.Context, p store.Person, req receiver.FillRequest) receiver.FillResult {
	return f.m.Fill(ctx, p, req)
}

func (f *sessionFiller) Precheck(ctx context.Context, p store.Person, req receiver.PrecheckRequest) receiver.PrecheckResult {
	return f.m.Precheck(ctx, p, req)
}

// stopSignal is the real receiver; dropped closes when a stop first drops the person's targets (Deactivate).
type stopSignal struct {
	*receiver.Manager
	dropped chan struct{}
	once    sync.Once
}

func (v *stopSignal) Deactivate(p store.Person) {
	v.Manager.Deactivate(p)
	v.once.Do(func() { close(v.dropped) })
}

// SR4 L1: a browser_login whose page op was under way when the browser began to stop binds nothing. The stop drops
// the person's targets before it saves the profile, while the worker still answers, so the login's Bind could come
// after that: the always-on receiver would then key the stopped session's target, Vault would ask the person on the
// phone for a browser that is gone, and main would open the envelope only for the fill to refuse it.
func TestALoginRacingTheStopBindsNothing(t *testing.T) {
	v := vaulttest.New("https://hub.example.net")
	t.Cleanup(v.Close)
	fill := &sessionFiller{}
	vault := &stopSignal{dropped: make(chan struct{})}
	e := setup(t, 2, func(c *session.Config) {
		vault.Manager = receiver.New(receiver.Config{Hub: v.URL, Issuer: "https://hub.example.net", States: c.Store,
			Leases: c.Store, Owner: "a", Filler: fill, EventGap: 10 * time.Millisecond,
			LeaseBeat: 100 * time.Millisecond, LeaseTTL: time.Second, LeaseRetry: 25 * time.Millisecond,
			ShareEvery: time.Millisecond, CallEvery: time.Millisecond})
		c.Vault = vault
	})
	t.Cleanup(vault.Close)
	fill.m = e.m
	if err := vault.StartPair(context.Background(), alice); err != nil {
		t.Fatal(err)
	}
	if !v.Enter(vault.Status(alice).Code, true) {
		t.Fatal("the fake vault has no pairing with the code the tab shows")
	}
	waitFor(t, "paired and online", func() bool {
		s := vault.Status(alice)
		return s.State == receiver.StatePaired && s.Online
	})
	var rcv string
	for id := range v.Receivers() {
		rcv = id
	}

	start(t, e, alice, false)
	var w *workertest.Worker
	waitFor(t, "the worker", func() bool { w = e.hub.worker(alice); return w != nil })
	target := receiver.Target(e.m.Status(alice).SessionID, workertest.FirstTab)
	// The worker answers browser_login's tab list only once the stop dropped the targets, and the stop's save only
	// once browser_login answered.
	tabs, save := make(chan struct{}), make(chan struct{})
	var tabsOnce, saveOnce sync.Once
	answerTabs := func() { tabsOnce.Do(func() { close(tabs) }) }
	answerSave := func() { saveOnce.Do(func() { close(save) }) }
	t.Cleanup(func() { answerTabs(); answerSave() })
	list := workertest.Defaults()[worker.OpEngineTabs]
	w.Handle(worker.OpEngineTabs, func(w *workertest.Worker, r workertest.Req) workertest.Reply {
		<-tabs
		return list(w, r)
	})
	w.Handle("profile.get", func(*workertest.Worker, workertest.Req) workertest.Reply {
		<-save
		return workertest.Reply{Stream: []byte("a profile archive"), Kind: workertest.KindProfile}
	})

	login := make(chan error, 1)
	go func() {
		_, err := e.m.Login(context.Background(), session.Caller{P: alice, Client: "claude"},
			"https://example.com/login")
		login <- err
	}()
	if _, err := w.WaitOp(worker.OpEngineTabs, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() {
		e.m.Stop(context.Background(), alice, session.StoppedByPerson)
		close(stopped)
	}()
	select {
	case <-vault.dropped:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop never dropped the targets")
	}
	answerTabs()
	var err error
	select {
	case err = <-login:
	case <-time.After(5 * time.Second):
		t.Fatal("browser_login never answered")
	}
	answerSave()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop never ended")
	}
	if !errors.Is(err, session.ErrStopping) {
		t.Errorf("browser_login during the stop: %v, want %v", err, session.ErrStopping)
	}

	// The receiver stays online after the stop, and keys a target that is bound (the control), but not the stopped
	// session's: Vault never asks the person for it.
	waitFor(t, "online after the stop", func() bool { return vault.Status(alice).Online })
	v.KeyNeeded(rcv, "lr_"+strings.Repeat("l", 22), target, 1)
	select {
	case k := <-v.Keys:
		t.Fatalf("a key for %s of the stopped browser (request %s)", target, k.Req)
	case <-time.After(700 * time.Millisecond):
	}
	control := receiver.Target("s-fedcba9876543210", "0")
	if err := vault.Bind(alice, control, ""); err != nil {
		t.Fatal(err)
	}
	v.KeyNeeded(rcv, "lr_"+strings.Repeat("m", 22), control, 1)
	select {
	case <-v.Keys:
	case <-time.After(5 * time.Second):
		t.Fatal("no key for a bound target")
	}
}

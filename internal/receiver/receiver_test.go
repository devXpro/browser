package receiver_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devXpro/browser/internal/receiver"
	"github.com/devXpro/browser/internal/seal"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/vaulttest"
)

const (
	markerLogin    = "login-MARKER-7c1e"
	markerPassword = "pass-MARKER-4d9a" //nolint:gosec // G101: a marker for the leak checks, no credential
)

var alice = store.Person{Acc: "acc_one", ID: "per_alice"}

// filler records fills and pre-checks; it copies nothing but the origins and a hash of the values.
type filler struct {
	mu      sync.Mutex
	fills   []receiver.FillRequest
	gotPass bool
	result  receiver.FillResult
	gate    chan struct{} // when set, a fill waits for it to close
	inFill  bool
	checks  []receiver.PrecheckRequest
	check   receiver.PrecheckResult // the pre-check's answer
	// checkGate, when set, holds every pre-check until it closes; inCheck counts the pre-checks held.
	checkGate chan struct{}
	inCheck   int
}

func (f *filler) Precheck(_ context.Context, _ store.Person, req receiver.PrecheckRequest) receiver.PrecheckResult {
	f.mu.Lock()
	f.checks = append(f.checks, req)
	gate := f.checkGate
	f.inCheck++
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inCheck--
	return f.check
}

func (f *filler) running() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inCheck
}

func (f *filler) Fill(_ context.Context, _ store.Person, req receiver.FillRequest) receiver.FillResult {
	f.mu.Lock()
	gate := f.gate
	f.inFill = true
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFill = false
	f.gotPass = string(req.Password) == markerPassword && string(req.Login) == markerLogin
	cp := req
	cp.Login, cp.Password = nil, nil
	f.fills = append(f.fills, cp)
	if f.result.Outcome == "" {
		return receiver.FillResult{Outcome: "done"}
	}
	return f.result
}

func (f *filler) hold(gate chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate = gate
}

func (f *filler) filling() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inFill
}

type env struct {
	m    *receiver.Manager
	v    *vaulttest.Vault
	st   *store.Store
	f    *filler
	logs *bytes.Buffer
	dir  string
}

// Lease timings of the tests: short, so that a lease expires in a second.
const (
	testBeat  = 100 * time.Millisecond
	testTTL   = time.Second
	testRetry = 25 * time.Millisecond
)

func setup(t *testing.T) *env { return setupWith(t, nil) }

// setupWith is a receiver manager, process "a", on a fresh store and a fake vault; mut changes its config.
func setupWith(t *testing.T, mut func(*receiver.Config)) *env {
	t.Helper()
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	keys, _ := seal.NewKeys(kek, "browser")
	dir := t.TempDir()
	st, err := store.New(store.Config{Dir: dir, Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	v := vaulttest.New("https://hub.example.net")
	t.Cleanup(v.Close)
	logs := &bytes.Buffer{}
	f := &filler{}
	cfg := receiver.Config{Hub: v.URL, Issuer: "https://hub.example.net", States: st, Leases: st, Owner: "a",
		Filler: f, Log: slog.New(slog.NewTextHandler(&syncWriter{w: logs}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		EventGap: 10 * time.Millisecond, LeaseBeat: testBeat, LeaseTTL: testTTL, LeaseRetry: testRetry,
		ShareEvery: time.Millisecond, CallEvery: time.Millisecond}
	if mut != nil {
		mut(&cfg)
	}
	m := receiver.New(cfg)
	t.Cleanup(m.Close)
	return &env{m: m, v: v, st: st, f: f, logs: logs, dir: dir}
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func pair(t *testing.T, e *env) receiver.Status {
	t.Helper()
	if err := e.m.StartPair(context.Background(), alice); err != nil {
		t.Fatal(err)
	}
	s := e.m.Status(alice)
	if s.State != receiver.StatePairing || len(strings.ReplaceAll(s.Code, " ", "")) != 16 || s.Phase != receiver.PhaseScan {
		t.Fatalf("pairing status: %+v", s)
	}
	if !e.v.Enter(s.Code, true) {
		t.Fatal("the fake vault has no pairing with the code the tab shows")
	}
	waitFor(t, "paired", func() bool { return e.m.Status(alice).State == receiver.StatePaired })
	return e.m.Status(alice)
}

func TestPairLoginReport(t *testing.T) {
	e := setup(t)
	s := pair(t, e)
	if s.Name != "browser" || s.Fingerprint == "" || s.DeviceFingerprint == "" {
		t.Fatalf("paired status: %+v", s)
	}
	// The tab's «Проверено» right after the pairing, before any browser polls (R6 #10), and in a process that
	// never polled (after a restart): the pairing's approval.
	if s.CheckedAt.IsZero() {
		t.Fatal("no «Проверено» right after the pairing")
	}
	var rcv string
	for id := range e.v.Receivers() {
		rcv = id
	}
	e.m.Activate(alice)
	waitFor(t, "online", func() bool { return e.m.Status(alice).Online })

	target := receiver.Target("s-0123456789abcdef", "0")
	if err := e.m.Bind(alice, target, "Browser, asked by Claude"); err != nil {
		t.Fatal(err)
	}
	e.v.KeyNeeded(rcv, "lr_"+strings.Repeat("a", 22), target, 2)
	key := <-e.v.Keys
	if key.Label != "Browser, asked by Claude" {
		t.Fatalf("label %q", key.Label)
	}
	if err := e.v.Envelope(key, vaulttest.Login{Site: "https://bank.example/login", Login: markerLogin,
		Password: markerPassword, Target: target}); err != nil {
		t.Fatal(err)
	}
	rep := <-e.v.Reports
	if rep.Outcome != "done" || rep.Req != key.Req {
		t.Fatalf("report: %+v", rep)
	}
	e.f.mu.Lock()
	if len(e.f.fills) != 1 || !e.f.gotPass || !slices.Equal(e.f.fills[0].Origins, []string{"https://bank.example"}) ||
		e.f.fills[0].Session != "s-0123456789abcdef" || e.f.fills[0].Tab != "0" ||
		e.f.fills[0].URL != "https://bank.example/login" {
		t.Fatalf("fill: %+v (values reached: %t)", e.f.fills, e.f.gotPass)
	}
	e.f.mu.Unlock()
	waitFor(t, "recent", func() bool { return len(e.m.Status(alice).Recent) == 1 })

	// Leaks: neither value in the logs, in any body sent to vault, in the status or on disk.
	assertNoMarkers(t, e)
}

func assertNoMarkers(t *testing.T, e *env) {
	t.Helper()
	for _, m := range []string{markerLogin, markerPassword} {
		if strings.Contains(e.logs.String(), m) {
			t.Errorf("%s in the logs", m)
		}
		if bytes.Contains(e.v.AllBodies(), []byte(m)) {
			t.Errorf("%s in a body sent to vault", m)
		}
		if st := e.m.Status(alice); strings.Contains(strings.Join([]string{st.Name, st.LastError, st.Code}, " "), m) {
			t.Errorf("%s in the status", m)
		}
		_ = filepath.Walk(e.dir, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				if b, _ := os.ReadFile(path); bytes.Contains(b, []byte(m)) { //nolint:gosec // G304: the test's own temp dir
					t.Errorf("%s in %s", m, path)
				}
			}
			return nil
		})
	}
}

func TestUnboundTargetIsNotFilled(t *testing.T) {
	e := setup(t)
	pair(t, e)
	var rcv string
	for id := range e.v.Receivers() {
		rcv = id
	}
	e.m.Activate(alice)
	target := receiver.Target("s-0123456789abcdef", "0")
	_ = e.m.Bind(alice, target, "")
	e.v.KeyNeeded(rcv, "lr_"+strings.Repeat("b", 22), target, 2)
	key := <-e.v.Keys
	e.m.Deactivate(alice) // the browser stopped once the key was out: its target is no longer bound
	_ = e.v.Envelope(key, vaulttest.Login{Site: "https://bank.example", Password: markerPassword, Target: target})
	rep := <-e.v.Reports
	if rep.Outcome != "target_gone" || rep.Detail != "unbound" {
		t.Fatalf("report: %+v", rep)
	}
	if len(e.f.fills) != 0 {
		t.Fatal("an unbound target was filled")
	}
}

func TestEnvelopeFromAnotherPhone(t *testing.T) {
	e := setup(t)
	pair(t, e)
	var rcv string
	for id := range e.v.Receivers() {
		rcv = id
	}
	e.m.Activate(alice)
	target := receiver.Target("s-0123456789abcdef", "0")
	_ = e.m.Bind(alice, target, "")
	e.v.KeyNeeded(rcv, "lr_"+strings.Repeat("c", 22), target, 2)
	key := <-e.v.Keys
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	_ = e.v.Envelope(key, vaulttest.Login{Site: "https://bank.example", Password: markerPassword, Target: target,
		Signer: other})
	rep := <-e.v.Reports
	if rep.Outcome != "envelope_invalid" || rep.Detail != "device_changed" {
		t.Fatalf("report: %+v", rep)
	}
	if len(e.f.fills) != 0 || e.m.Status(alice).LastError != receiver.ErrDeviceChanged {
		t.Fatal("an envelope of another phone was filled, or not reported")
	}
}

func TestContextOfAnotherRequest(t *testing.T) {
	e := setup(t)
	pair(t, e)
	var rcv string
	for id := range e.v.Receivers() {
		rcv = id
	}
	e.m.Activate(alice)
	target := receiver.Target("s-0123456789abcdef", "0")
	_ = e.m.Bind(alice, target, "")
	e.v.KeyNeeded(rcv, "lr_"+strings.Repeat("d", 22), target, 2)
	key := <-e.v.Keys
	_ = e.v.Envelope(key, vaulttest.Login{Site: "https://bank.example", Password: markerPassword, Target: target,
		Context: `{"v":1,"req":"lr_` + strings.Repeat("z", 22) + `","rcv":"` + rcv + `","target":"` + target +
			`","exp":9999999999}`})
	rep := <-e.v.Reports
	if rep.Outcome != "envelope_invalid" || rep.Detail != "context" {
		t.Fatalf("report: %+v", rep)
	}
}

func TestDeniedPairingAndRevoke(t *testing.T) {
	e := setup(t)
	if err := e.m.StartPair(context.Background(), alice); err != nil {
		t.Fatal(err)
	}
	e.v.Enter(e.m.Status(alice).Code, false)
	waitFor(t, "denied", func() bool { return e.m.Status(alice).LastError == receiver.ErrPairDenied })
	if e.m.Status(alice).State != receiver.StateUnpaired {
		t.Fatal("a denied pairing left a state")
	}
	pair(t, e)
	for id := range e.v.Receivers() {
		e.v.Revoke(id)
	}
	e.m.Activate(alice)
	waitFor(t, "revoked", func() bool { return e.m.Status(alice).State == receiver.StateUnpaired })
	if st, _ := e.st.State(alice); len(st.Vault) != 0 {
		t.Fatal("a revoked pairing stayed in the state")
	}
}

func TestUnpairTellsVault(t *testing.T) {
	e := setup(t)
	pair(t, e)
	if err := e.m.Unpair(context.Background(), alice); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "vault told", func() bool {
		for _, revoked := range e.v.Receivers() {
			if !revoked {
				return false
			}
		}
		return true
	})
	if e.m.Status(alice).State != receiver.StateUnpaired {
		t.Fatal("still paired")
	}
	if err := e.m.Unpair(context.Background(), alice); err == nil {
		t.Fatal("a second unpair passed")
	}
}

func TestTargets(t *testing.T) {
	s, tab, ok := receiver.ParseTarget("browser:s-0123456789abcdef/0")
	if !ok || s != "s-0123456789abcdef" || tab != "0" {
		t.Fatal("ParseTarget")
	}
	for _, bad := range []string{"paseo:a/b", "browser:a", "browser:a/b/c", "browser:/b", "browser:a b/c"} {
		if _, _, ok := receiver.ParseTarget(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

// another is a second process of main on the same data and the same vault, with the lease owner id owner: a restart,
// or the new side of a swap. mut changes its config.
func another(t *testing.T, e *env, owner string, mut func(*receiver.Config)) *receiver.Manager {
	t.Helper()
	cfg := receiver.Config{Hub: e.v.URL, Issuer: "https://hub.example.net", States: e.st, Leases: e.st, Owner: owner,
		Filler: e.f, EventGap: 10 * time.Millisecond, LeaseBeat: testBeat, LeaseTTL: testTTL, LeaseRetry: testRetry,
		ShareEvery: time.Millisecond, CallEvery: time.Millisecond}
	if mut != nil {
		mut(&cfg)
	}
	m := receiver.New(cfg)
	t.Cleanup(m.Close)
	return m
}

func receiverID(e *env) string {
	for id := range e.v.Receivers() {
		return id
	}
	return ""
}

func storedInst(t *testing.T, e *env) string {
	t.Helper()
	st, err := e.st.State(alice)
	if err != nil {
		t.Fatal(err)
	}
	var pr struct {
		Inst string `json:"inst"`
	}
	_ = json.Unmarshal(st.Vault, &pr)
	return pr.Inst
}

func TestInstanceIDSurvivesARestart(t *testing.T) {
	e := setup(t)
	pair(t, e)
	rcv := receiverID(e)
	inst := storedInst(t, e)
	if len(inst) < 16 || e.v.PairInst(rcv) != inst {
		t.Fatalf("the instance id kept with the pairing (%q) is not the one pair_start sent (%q)", inst,
			e.v.PairInst(rcv))
	}
	e.m.Activate(alice)
	waitFor(t, "a poll", func() bool { return e.m.Status(alice).Online })
	e.m.BeginShutdown()
	e.m.Close()
	b := another(t, e, "b", nil)
	b.Activate(alice)
	waitFor(t, "the next process polls", func() bool { return b.Status(alice).Online })
	if got := e.v.Instances(rcv); len(got) != 1 || got[0] != inst {
		t.Fatalf("vault saw the instances %v, want only %s", got, inst)
	}
	if len(e.v.Tripped()) != 0 || storedInst(t, e) != inst {
		t.Fatal("the restart tripped the wire or changed the id")
	}
	if e.v.CallCount("repair") != 0 {
		t.Fatal("a sealed receiver asked for a re-pair")
	}
}

// The control: two processes with their own instance ids, calling in turns, are what the wire trips on. They run
// without leases here, so that both call.
func TestTwoInstanceIDsWouldTrip(t *testing.T) {
	e := setup(t)
	pair(t, e)
	e.m.Activate(alice)
	waitFor(t, "a poll", func() bool { return e.m.Status(alice).Online })
	e.m.BeginShutdown()
	first := storedInst(t, e)
	if err := e.st.UpdateState(alice, func(st *store.State) error {
		var m map[string]any
		_ = json.Unmarshal(st.Vault, &m)
		m["inst"] = "another-instance-of-mine"
		st.Vault, _ = json.Marshal(m)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	noLeases := func(c *receiver.Config) { c.Leases = nil }
	c := another(t, e, "c", noLeases)
	c.Activate(alice)
	waitFor(t, "the other id polls", func() bool { return len(e.v.Instances(receiverID(e))) == 2 })
	// The first process calls again (as a late report would): the wire trips.
	d := another(t, e, "d", noLeases)
	if err := e.st.UpdateState(alice, func(st *store.State) error {
		var m map[string]any
		_ = json.Unmarshal(st.Vault, &m)
		m["inst"] = first
		st.Vault, _ = json.Marshal(m)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d.Activate(alice)
	waitFor(t, "the trip", func() bool { return len(e.v.Tripped()) == 1 })
}

func TestBeginShutdownStopsCalling(t *testing.T) {
	e := setup(t)
	pair(t, e)
	e.m.Activate(alice)
	waitFor(t, "a poll", func() bool { return e.m.Status(alice).Online })
	e.m.BeginShutdown()
	time.Sleep(600 * time.Millisecond) // a held poll ends (the fake holds 300 ms)
	n := e.v.CallCount("poll")
	e.m.Activate(alice) // nothing starts any more
	time.Sleep(600 * time.Millisecond)
	if e.v.CallCount("poll") != n {
		t.Fatalf("%d polls after the shutdown began", e.v.CallCount("poll")-n)
	}
	if _, held := e.st.LeaseOf(alice); held {
		t.Fatal("the shutdown left the polling lease")
	}
}

// meter counts each process's polls on the wire, and the most processes that had a poll in flight at one time.
type meter struct {
	mu       sync.Mutex
	inFlight map[string]int
	polls    map[string]int
	first    map[string]time.Time
	most     int
}

func newMeter() *meter {
	return &meter{inFlight: map[string]int{}, polls: map[string]int{}, first: map[string]time.Time{}}
}

func (mt *meter) client(owner string) *http.Client {
	return &http.Client{Transport: &metered{mt: mt, owner: owner, base: http.DefaultTransport}}
}

func (mt *meter) enter(owner string) {
	mt.mu.Lock()
	defer mt.mu.Unlock()
	mt.inFlight[owner]++
	mt.polls[owner]++
	if mt.first[owner].IsZero() {
		mt.first[owner] = time.Now()
	}
	n := 0
	for _, c := range mt.inFlight {
		if c > 0 {
			n++
		}
	}
	mt.most = max(mt.most, n)
}

func (mt *meter) leave(owner string) {
	mt.mu.Lock()
	defer mt.mu.Unlock()
	mt.inFlight[owner]--
}

// reset forgets the polls so far (a pairing's first poll).
func (mt *meter) reset() {
	mt.mu.Lock()
	defer mt.mu.Unlock()
	clear(mt.polls)
	clear(mt.first)
}

func (mt *meter) count(owner string) int {
	mt.mu.Lock()
	defer mt.mu.Unlock()
	return mt.polls[owner]
}

func (mt *meter) firstPoll(owner string) time.Time {
	mt.mu.Lock()
	defer mt.mu.Unlock()
	return mt.first[owner]
}

func (mt *meter) mostAtOnce() int {
	mt.mu.Lock()
	defer mt.mu.Unlock()
	return mt.most
}

type metered struct {
	mt    *meter
	owner string
	base  http.RoundTripper
}

// RoundTrip counts a poll from its request until its answer's body is closed (or it failed).
func (rt *metered) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/poll") {
		return rt.base.RoundTrip(req)
	}
	rt.mt.enter(rt.owner)
	resp, err := rt.base.RoundTrip(req)
	if err != nil {
		rt.mt.leave(rt.owner)
		return nil, err
	}
	resp.Body = &leaving{ReadCloser: resp.Body, leave: sync.OnceFunc(func() { rt.mt.leave(rt.owner) })}
	return resp, nil
}

type leaving struct {
	io.ReadCloser
	leave func()
}

func (l *leaving) Close() error {
	err := l.ReadCloser.Close()
	l.leave()
	return err
}

// paired pairs alice through a process of its own, which then shuts down (a paired receiver polls for as long as its
// process runs), and waits until its lease is released: process "a" (e.m) has not polled yet.
func paired(t *testing.T, e *env, mt *meter) string {
	t.Helper()
	pairer := *e
	pairer.m = another(t, e, "pairer", nil)
	pair(t, &pairer)
	waitFor(t, "the first poll after pairing", func() bool { return e.v.CallCount("poll") >= 1 })
	pairer.m.BeginShutdown()
	pairer.m.Close()
	waitFor(t, "the pairer's lease released", func() bool { _, held := e.st.LeaseOf(alice); return !held })
	mt.reset()
	return receiverID(e)
}

func TestTwoProcessesNeverPollTogether(t *testing.T) {
	mt := newMeter()
	e := setupWith(t, func(c *receiver.Config) { c.HTTP = mt.client("a") })
	rcv := paired(t, e, mt)
	e.m.Activate(alice)
	waitFor(t, "a polls", func() bool { return mt.count("a") > 0 })
	if l, held := e.st.LeaseOf(alice); !held || l.Owner != "a" {
		t.Fatalf("a polls without holding the lease: %+v", l)
	}
	// The new side of a swap, with the person's browser running there too.
	b := another(t, e, "b", func(c *receiver.Config) { c.HTTP = mt.client("b") })
	b.Activate(alice)
	time.Sleep(3 * testTTL / 2) // polls (the fake holds one 300 ms) and lease renewals
	if mt.count("b") != 0 {
		t.Fatalf("b polled %d times while a held the lease", mt.count("b"))
	}
	// A login: only the holder sees key_needed; one key, one fill, one report.
	target := receiver.Target("s-0123456789abcdef", "0")
	_ = e.m.Bind(alice, target, "")
	e.v.KeyNeeded(rcv, "lr_"+strings.Repeat("e", 22), target, 2)
	key := <-e.v.Keys
	if err := e.v.Envelope(key, vaulttest.Login{Site: "https://bank.example", Password: markerPassword,
		Target: target}); err != nil {
		t.Fatal(err)
	}
	if rep := <-e.v.Reports; rep.Outcome != "done" {
		t.Fatalf("report: %+v", rep)
	}
	// The hand-over: a's shutdown releases the lease and b polls at once, long before the lease could expire.
	start := time.Now()
	e.m.BeginShutdown()
	waitFor(t, "b polls", func() bool { return mt.count("b") > 0 })
	if d := mt.firstPoll("b").Sub(start); d >= testTTL/2 {
		t.Fatalf("b polled %s after a's shutdown began: it waited for the lease to expire", d)
	}
	time.Sleep(testTTL / 2)
	if mt.mostAtOnce() != 1 {
		t.Fatalf("%d processes polled at once", mt.mostAtOnce())
	}
	if len(e.v.Tripped()) != 0 || len(e.v.Instances(rcv)) != 1 {
		t.Fatalf("tripped %v, instances %v", e.v.Tripped(), e.v.Instances(rcv))
	}
	select {
	case k := <-e.v.Keys:
		t.Fatalf("a second key: %+v", k)
	case rep := <-e.v.Reports:
		t.Fatalf("a second report: %+v", rep)
	default:
	}
}

func TestACrashedHoldersLeaseExpires(t *testing.T) {
	mt := newMeter()
	e := setupWith(t, func(c *receiver.Config) { c.HTTP = mt.client("a") })
	paired(t, e, mt)
	// A process that crashed while it held the lease: its last heartbeat, never renewed nor released.
	crashed := time.Now()
	if ok, err := e.st.TryLease(alice, "crashed", crashed, testTTL); err != nil || !ok {
		t.Fatalf("the crashed process's lease: %v %v", ok, err)
	}
	e.m.Activate(alice)
	waitFor(t, "a polls once the lease expired", func() bool { return mt.count("a") > 0 })
	if d := mt.firstPoll("a").Sub(crashed); d < testTTL {
		t.Fatalf("a polled %s after the crashed holder's last heartbeat, before its lease expired", d)
	}
	if l, held := e.st.LeaseOf(alice); !held || l.Owner != "a" {
		t.Fatalf("the lease after the take-over: %+v", l)
	}
}

func TestAFillInFlightKeepsTheLease(t *testing.T) {
	mt := newMeter()
	e := setupWith(t, func(c *receiver.Config) { c.HTTP = mt.client("a") })
	rcv := paired(t, e, mt)
	gate, open := opener(t)
	e.f.hold(gate)
	e.m.Activate(alice)
	b := another(t, e, "b", func(c *receiver.Config) { c.HTTP = mt.client("b") })
	b.Activate(alice)
	target := receiver.Target("s-0123456789abcdef", "0")
	_ = e.m.Bind(alice, target, "")
	e.v.KeyNeeded(rcv, "lr_"+strings.Repeat("f", 22), target, 2)
	key := <-e.v.Keys
	if err := e.v.Envelope(key, vaulttest.Login{Site: "https://bank.example", Password: markerPassword,
		Target: target}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the fill", e.f.filling)
	e.m.BeginShutdown() // returns at once: the fill keeps the lease
	// Longer than a lease lives without renewal: the fill's lease is still renewed, so b waits.
	time.Sleep(2 * testTTL)
	if mt.count("b") != 0 {
		t.Fatal("b polled while a's fill was in flight: it would have seen, and answered, a's envelope")
	}
	open()
	if rep := <-e.v.Reports; rep.Outcome != "done" {
		t.Fatalf("report: %+v", rep)
	}
	waitFor(t, "b polls once a's fill is reported", func() bool { return mt.count("b") > 0 })
	time.Sleep(testTTL / 2)
	select {
	case rep := <-e.v.Reports:
		t.Fatalf("a second report, from b: %+v", rep)
	default:
	}
	if mt.mostAtOnce() != 1 {
		t.Fatalf("%d processes polled at once", mt.mostAtOnce())
	}
}

func TestAKeyOnItsWayAtShutdown(t *testing.T) {
	mt := newMeter()
	e := setupWith(t, func(c *receiver.Config) { c.HTTP = mt.client("a") })
	rcv := paired(t, e, mt)
	arrived := make(chan struct{}, 1)
	release, free := opener(t)
	var once sync.Once
	e.v.SetBeforeKey(func() {
		first := false
		once.Do(func() { first = true })
		if first { // a's key: vault takes it in only once the test says so
			arrived <- struct{}{}
			<-release
		}
	})
	e.m.Activate(alice)
	b := another(t, e, "b", func(c *receiver.Config) { c.HTTP = mt.client("b") })
	b.Activate(alice)
	target := receiver.Target("s-0123456789abcdef", "0")
	_ = e.m.Bind(alice, target, "")
	_ = b.Bind(alice, target, "")
	e.v.KeyNeeded(rcv, "lr_"+strings.Repeat("g", 22), target, 2)
	<-arrived
	done := make(chan struct{})
	go func() {
		e.m.BeginShutdown()
		close(done)
	}()
	// While a's key is on its way, a keeps the lease: b must not see the key_needed it answers.
	time.Sleep(2 * testTTL)
	if mt.count("b") != 0 {
		t.Fatal("b polled while a's key was on its way")
	}
	select {
	case <-done:
		t.Fatal("the shutdown released the lease with a key on its way")
	default:
	}
	free()
	select {
	case <-e.v.Keys:
	case <-time.After(5 * time.Second):
		t.Fatal("a's key was not taken in")
	}
	waitFor(t, "the shutdown", func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	waitFor(t, "b polls", func() bool { return mt.count("b") > 0 })
	time.Sleep(testTTL / 2)
	if len(e.v.Tripped()) != 0 {
		t.Fatalf("tripped: %v", e.v.Tripped())
	}
	select {
	case k := <-e.v.Keys:
		t.Fatalf("b published a key for the same round: %+v", k)
	default:
	}
}

// opener is a channel that closes once, by the function or at the end of the test (before the fake vault and the
// managers stop, so that nothing waits on it then).
func opener(t *testing.T) (chan struct{}, func()) {
	ch := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(ch) }) }
	t.Cleanup(open)
	return ch, open
}

// A person starts at most MaxPairsPerHour pairings an hour (SR1 M5).
func TestPairingsPerHourAreCapped(t *testing.T) {
	e := setup(t)
	for i := range receiver.MaxPairsPerHour {
		if err := e.m.StartPair(context.Background(), alice); err != nil {
			t.Fatalf("pairing %d: %v", i+1, err)
		}
		e.m.CancelPair(alice)
		waitFor(t, "the pairing cancelled", func() bool { return e.m.Status(alice).State == receiver.StateUnpaired })
	}
	if err := e.m.StartPair(context.Background(), alice); !errors.Is(err, receiver.ErrTooManyPairings) {
		t.Fatalf("one pairing too many: %v", err)
	}
	if err := e.m.StartPair(context.Background(), store.Person{Acc: "acc_one", ID: "per_bob"}); err != nil {
		t.Fatalf("another person's pairing: %v", err)
	}
}

// The pairing code never reaches the logs: whoever reads them could enter it first (SR1 L4).
func TestThePairingCodeIsNotLogged(t *testing.T) {
	e := setup(t)
	if err := e.m.StartPair(context.Background(), alice); err != nil {
		t.Fatal(err)
	}
	shown := e.m.Status(alice).Code
	code := strings.ReplaceAll(shown, " ", "")
	if !e.v.Enter(code, true) {
		t.Fatal("no pairing with the code")
	}
	waitFor(t, "paired", func() bool { return e.m.Status(alice).State == receiver.StatePaired })
	if logs := e.logs.String(); len(code) != 16 || strings.Contains(logs, code) || strings.Contains(logs, shown) {
		t.Fatal("the pairing code is in the logs")
	}
}

// All people together start at most MaxPairsPerHourAll pairings an hour.
func TestPairingsOfEverybodyAreCapped(t *testing.T) {
	e := setup(t)
	start := func(p store.Person) error {
		err := e.m.StartPair(context.Background(), p)
		e.m.CancelPair(p)
		return err
	}
	// One family: MaxPairsPerHourFamily in all, whoever of its people starts them (SR2 L9).
	for i := range receiver.MaxPairsPerHourFamily {
		if err := start(store.Person{Acc: "acc_big", ID: "per_" + strconv.Itoa(i)}); err != nil {
			t.Fatalf("family pairing %d: %v", i+1, err)
		}
	}
	if err := start(store.Person{Acc: "acc_big", ID: "per_more"}); !errors.Is(err, receiver.ErrTooManyPairings) {
		t.Fatalf("one pairing too many for the family: %v", err)
	}
	// Other families still pair, up to MaxPairsPerHourAll for everybody.
	for i := receiver.MaxPairsPerHourFamily; i < receiver.MaxPairsPerHourAll; i++ {
		if err := start(store.Person{Acc: "acc_" + strconv.Itoa(i), ID: "per_" + strconv.Itoa(i)}); err != nil {
			t.Fatalf("pairing %d of another family: %v", i+1, err)
		}
	}
	if err := start(store.Person{Acc: "acc_new", ID: "per_new"}); !errors.Is(err, receiver.ErrTooManyPairings) {
		t.Fatalf("one pairing too many for the module: %v", err)
	}
}

// A deleted person's receiver is not started or written again (SR1 L15): an Activate after Forget polls nothing, a
// pairing cannot start, and a pairing approved after its account's delete keeps no state.
func TestNothingComesBackAfterADelete(t *testing.T) {
	e := setup(t)
	pair(t, e)
	waitFor(t, "the first poll", func() bool { return e.v.CallCount("poll") >= 1 })
	e.m.Forget(context.Background(), alice)
	n := e.v.CallCount("poll")
	e.m.Activate(alice) // a session that boots late
	time.Sleep(300 * time.Millisecond)
	if e.v.CallCount("poll") != n {
		t.Fatal("a forgotten person's receiver polled again")
	}
	if err := e.m.StartPair(context.Background(), alice); err == nil {
		t.Fatal("a forgotten person's pairing started")
	}
	// An account's pairing still in progress at its delete.
	bob := store.Person{Acc: "acc_two", ID: "per_bob"}
	if err := e.m.StartPair(context.Background(), bob); err != nil {
		t.Fatal(err)
	}
	code := e.m.Status(bob).Code
	e.m.ForgetAccount(bob.Acc)
	e.v.Enter(code, true)
	time.Sleep(500 * time.Millisecond)
	if st, _ := e.st.State(bob); len(st.Vault) != 0 || e.m.Status(bob).State == receiver.StatePaired {
		t.Fatal("a pairing approved after its account's delete was kept")
	}
}

// The lease file decides (SR2 I3): a process that still counts its lease fresh, but whose lease the volume now gives
// another process (a clock step let it take over), publishes no key.
func TestTheLeaseFileDecides(t *testing.T) {
	e := setupWith(t, func(c *receiver.Config) { c.LeaseBeat, c.LeaseTTL = 10*time.Second, 30*time.Second })
	rcv := paired(t, e, newMeter())
	e.m.Activate(alice)
	waitFor(t, "a poll", func() bool { return e.m.Status(alice).Online })
	// The other process's clock is an hour ahead: to it this lease expired long ago.
	if ok, err := e.st.TryLease(alice, "stepped", time.Now().Add(time.Hour), time.Minute); err != nil || !ok {
		t.Fatalf("the take-over: %v %v", ok, err)
	}
	target := receiver.Target("s-0123456789abcdef", "0")
	_ = e.m.Bind(alice, target, "")
	e.v.KeyNeeded(rcv, "lr_"+strings.Repeat("h", 22), target, 2)
	time.Sleep(700 * time.Millisecond) // polls go on (the fake holds one 300 ms)
	select {
	case k := <-e.v.Keys:
		t.Fatalf("a key was published under a lease the volume names for another process: %+v", k)
	default:
	}
}

// The receiver is Ready once its first poll was answered, which does not wait (browser_login waits for this); not
// while another process holds the person's lease.
func TestReadyAfterTheFirstPoll(t *testing.T) {
	e := setup(t)
	paired(t, e, newMeter())
	if e.m.Ready(alice) {
		t.Fatal("ready before its process polls")
	}
	start := time.Now()
	e.m.Activate(alice)
	if !e.m.WaitReady(context.Background(), alice, 5*time.Second) {
		t.Fatal("not ready")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("ready after %s: the first poll waited", d)
	}
	b := another(t, e, "b", nil)
	b.Activate(alice) // the lease is a's
	if b.WaitReady(context.Background(), alice, 500*time.Millisecond) {
		t.Fatal("ready without the lease")
	}
}

// M1 (R7): a paired receiver polls for as long as the module runs, with no browser at all, so Vault counts it online
// and the tab says so; a browser's stop leaves it polling.
func TestOnlineWithoutABrowser(t *testing.T) {
	e := setup(t)
	pair(t, e)
	rcv := receiverID(e)
	waitFor(t, "online with no browser", func() bool { return e.m.Status(alice).Online && e.v.Online(rcv) })
	e.m.Activate(alice)   // a browser starts
	e.m.Deactivate(alice) // and stops
	n := e.v.CallCount("poll")
	waitFor(t, "polls after the browser stopped", func() bool { return e.v.CallCount("poll") >= n+3 })
	if !e.m.Status(alice).Online || !e.v.Online(rcv) {
		t.Fatal("the browser's stop took the receiver offline")
	}
}

// A process that has just started and has not asked Vault yet tells the tab what was last known: online since the last
// poll of the process before it. Nobody who was gone before is called online, and the grace ends.
func TestAfterARestartTheLastKnownState(t *testing.T) {
	e := setup(t)
	pair(t, e)
	waitFor(t, "the poll's time is kept", func() bool {
		st, err := e.st.State(alice)
		return err == nil && !st.VaultSeen.IsZero()
	})
	e.m.BeginShutdown()
	e.m.Close()
	st, err := e.st.State(alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name         string
		start, asked time.Duration // after the last poll, and after the start
		want         bool
	}{
		{"just restarted", 20 * time.Second, time.Second, true},
		{"no answer in time", 20 * time.Second, 41 * time.Second, false},
		{"gone long before", time.Hour, time.Second, false},
	} {
		now := st.VaultSeen.Add(c.start)
		b := another(t, e, "b-"+strings.ReplaceAll(c.name, " ", "-"), func(cfg *receiver.Config) {
			cfg.Now = func() time.Time { return now }
		})
		now = now.Add(c.asked)
		s := b.Status(alice)
		if s.Online || s.WasOnline != c.want || !s.CheckedAt.Equal(st.VaultSeen) {
			t.Errorf("%s: %+v", c.name, s)
		}
	}
}

// M1 (R7): the next process (a restart, a swap) keeps every paired person online from its start, with no browser.
func TestTheNextProcessKeepsThePairedOnline(t *testing.T) {
	e := setup(t)
	pair(t, e)
	waitFor(t, "a poll", func() bool { return e.m.Status(alice).Online })
	e.m.BeginShutdown()
	e.m.Close()
	b := another(t, e, "b", nil)
	b.Start([]store.Person{alice, {Acc: "acc_one", ID: "per_unpaired"}})
	waitFor(t, "the next process polls", func() bool { return b.Status(alice).Online && e.v.Online(receiverID(e)) })
}

// Online, the receiver publishes no key for a target no browser_login bound, or whose browser stopped: Vault would
// ask the person on the phone for a login that cannot be filled. The request ends at Vault as receiver_offline.
func TestNoKeyForATargetNoBrowserPrepared(t *testing.T) {
	e := setup(t)
	pair(t, e)
	rcv := receiverID(e)
	e.m.Activate(alice) // a browser runs
	waitFor(t, "online", func() bool { return e.m.Status(alice).Online })
	noKey := func(why, req, target string) {
		t.Helper()
		e.v.KeyNeeded(rcv, req, target, 1)
		select {
		case k := <-e.v.Keys:
			t.Fatalf("%s: a key for %s", why, k.Req)
		case <-time.After(700 * time.Millisecond):
		}
	}
	// Each step its own target: the fake repeats a key_needed for good, as Vault does until the request ends.
	noKey("never bound", "lr_"+strings.Repeat("i", 22), receiver.Target("s-0123456789abcdef", "0"))

	stopped := receiver.Target("s-0123456789abcdef", "1")
	if err := e.m.Bind(alice, stopped, ""); err != nil {
		t.Fatal(err)
	}
	e.m.Deactivate(alice) // the browser stopped: its targets are gone
	noKey("its browser stopped", "lr_"+strings.Repeat("j", 22), stopped)

	e.m.Activate(alice) // the control: a target bound in a running browser gets its key
	target := receiver.Target("s-fedcba9876543210", "0")
	if err := e.m.Bind(alice, target, ""); err != nil {
		t.Fatal(err)
	}
	e.v.KeyNeeded(rcv, "lr_"+strings.Repeat("k", 22), target, 1)
	select {
	case <-e.v.Keys:
	case <-time.After(5 * time.Second):
		t.Fatal("no key for a bound target")
	}
}

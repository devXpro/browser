package vaultfill

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/devXpro/vault/fill"

	"github.com/devXpro/browser/internal/worker"
	"github.com/devXpro/browser/internal/workertest"
)

const (
	testLogin    = "bella-marker@example.com"
	testPassword = "MARKER-fill-9c2e-never-leak" //nolint:gosec // G101: a fake marker for the leak checks
)

var testOrigins = []string{"https://example.com"}

// connect is main's connection to a fake worker whose browser is the fake engine page.
func connect(t *testing.T) (*worker.Conn, *workertest.Worker) {
	t.Helper()
	var conn *worker.Conn
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn = worker.New(ws, nil)
		close(ready)
		_ = conn.Run(context.Background())
	}))
	t.Cleanup(srv.Close)
	fake, err := workertest.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), "w-1", "tok", nil)
	if err != nil {
		t.Fatal(err)
	}
	<-ready
	t.Cleanup(func() { conn.Close("test over") })
	return conn, fake
}

// engine is the fill engine with short waits.
func engine() *fill.Engine {
	e := fill.New(nil)
	e.Timings = fill.Timings{PageWait: time.Second, PageGrace: 50 * time.Millisecond, Watch: time.Second,
		ResultWait: time.Second, Step: 5 * time.Millisecond, UploadWait: 200 * time.Millisecond,
		OpenWait: 200 * time.Millisecond}
	return e
}

func request(mode string) Request {
	return Request{Tab: workertest.FirstTab, Origins: testOrigins, Mode: mode, Login: []byte(testLogin),
		Password: []byte(testPassword), Deadline: time.Now().Add(10 * time.Second)}
}

// noValues checks that no op but engine.protect carried a value: the upload is ciphertext, the page functions' text
// holds only their key.
func noValues(t *testing.T, fake *workertest.Worker) {
	t.Helper()
	for _, r := range fake.Reqs() {
		if r.Op == worker.OpEngineProtect {
			continue
		}
		b, _ := json.Marshal(r.Args)
		if strings.Contains(string(b), testPassword) || strings.Contains(string(b), testLogin) {
			t.Errorf("%s carried a value", r.Op)
		}
	}
}

// A login fills in a tab of the engine's own and hands it over; the values go to the worker's guards for that tab, which
// becomes the active one; the window opens and closes once.
func TestFillLogin(t *testing.T) {
	conn, fake := connect(t)
	res, info := Fill(context.Background(), conn, engine(), request(fill.ModeLogin))
	if res.Outcome != fill.Done || res.Tab == "" || res.Tab == workertest.FirstTab {
		t.Fatalf("fill: %+v", res)
	}
	if info.Origin != "https://example.com" || !info.Began {
		t.Fatalf("info: %+v", info)
	}
	p := fake.Page
	if got := p.Values(); len(got) != 1 || got[0] != [2]string{testLogin, testPassword} {
		t.Fatalf("the page got %d forms", len(got))
	}
	if tabs := p.Tabs(); len(tabs) != 1 || tabs[0] != res.Tab {
		t.Fatalf("after the hand-over the tabs are %v", tabs)
	}
	if len(p.Protected) != 1 || p.Protected[0]["browserId"] != res.Tab || p.Protected[0]["login"] != testLogin ||
		p.Protected[0]["password"] != testPassword || p.Protected[0]["origin"] != "https://example.com" {
		t.Fatalf("protect: %d calls", len(p.Protected))
	}
	if p.Began != 1 || p.Ended != 1 || p.EndActive[0] != res.Tab {
		t.Fatalf("window: began %d ended %d active %v", p.Began, p.Ended, p.EndActive)
	}
	ops := fake.Ops()
	if ops[0] != worker.OpEngineBegin || ops[len(ops)-1] != worker.OpEngineEnd ||
		ops[len(ops)-2] != worker.OpEngineProtect {
		t.Fatalf("ops: %v", ops)
	}
	noValues(t, fake)
}

// A wrong password: the engine's tab is closed, the bound tab becomes the active one again, the values are masked all
// the same (no tab named: none of them is left open).
func TestFillRejected(t *testing.T) {
	conn, fake := connect(t)
	fake.Page.Reject = true
	res, _ := Fill(context.Background(), conn, engine(), request(fill.ModeLogin))
	if res.Outcome != fill.Rejected || res.Tab != "" {
		t.Fatalf("fill: %+v", res)
	}
	p := fake.Page
	if tabs := p.Tabs(); len(tabs) != 1 || tabs[0] != workertest.FirstTab {
		t.Fatalf("tabs %v", tabs)
	}
	if len(p.Protected) != 1 || p.Protected[0]["browserId"] != "" || p.Protected[0]["password"] != testPassword {
		t.Fatal("the values were not protected")
	}
	if p.EndActive[0] != workertest.FirstTab {
		t.Fatalf("active after: %v", p.EndActive)
	}
	noValues(t, fake)
}

// A login whose password step is answered by a challenge ends captcha: the engine's tab is handed over (the person
// solves it there with browser_handoff) and the values are masked for it, as after a login that went on.
func TestFillCaptcha(t *testing.T) {
	conn, fake := connect(t)
	fake.Page.Challenge = true
	res, _ := Fill(context.Background(), conn, engine(), request(fill.ModeLogin))
	if res.Outcome != fill.Captcha || res.Detail != "password_step" || res.Tab == "" || res.Tab == workertest.FirstTab {
		t.Fatalf("fill: %+v", res)
	}
	p := fake.Page
	if tabs := p.Tabs(); len(tabs) != 1 || tabs[0] != res.Tab {
		t.Fatalf("tabs after the hand-over: %v", tabs)
	}
	if len(p.Protected) != 1 || p.Protected[0]["browserId"] != res.Tab || p.EndActive[0] != res.Tab {
		t.Fatal("the challenge's tab did not get the guards, or is not the active one")
	}
}

// A sign-up fills the bound tab itself, opens no tab, and hands only the password to the guards (the login is the
// assistant's own).
func TestFillSignup(t *testing.T) {
	conn, fake := connect(t)
	fake.Page.Signup = true
	res, _ := Fill(context.Background(), conn, engine(), request(fill.ModeSignup))
	if res.Outcome != fill.SignedUp || res.Tab != "" {
		t.Fatalf("fill: %+v", res)
	}
	p := fake.Page
	if got := p.Values(); len(got) != 1 || got[0] != [2]string{testLogin, testPassword} {
		t.Fatal("the sign-up form did not get the values")
	}
	for _, op := range fake.Ops() {
		if op == worker.OpEngineNewTab {
			t.Fatal("a sign-up opened a tab")
		}
	}
	if len(p.Protected) != 1 || p.Protected[0]["browserId"] != workertest.FirstTab ||
		p.Protected[0]["login"] != nil || p.Protected[0]["password"] != testPassword {
		t.Fatalf("protect: %+v", len(p.Protected))
	}
	// A login never fills a sign-up form; a sign-up never a login form.
	conn2, fake2 := connect(t)
	fake2.Page.Signup = true
	if res, _ := Fill(context.Background(), conn2, engine(), request(fill.ModeLogin)); res.Outcome != fill.NoLoginForm ||
		res.Detail != "signup" {
		t.Fatalf("a login on a sign-up form: %+v", res)
	}
	conn3, fake3 := connect(t)
	if res, _ := Fill(context.Background(), conn3, engine(), request(fill.ModeSignup)); res.Outcome != fill.NoSignupForm {
		t.Fatalf("a sign-up on a login form: %+v", res)
	}
	if len(fake2.Page.Values())+len(fake3.Page.Values()) != 0 {
		t.Fatal("a form of the other kind was sent")
	}
}

// Once the values may have reached the page, a sign-up ends signed_up or signup_unclear whatever the browser does
// after the upload (the site may hold the password, so the record stays): never timeout or a "nothing sent" outcome.
func TestASignupAfterTheUploadIsKept(t *testing.T) {
	for name, after := range map[string]workertest.Reply{
		"the browser stops answering": {Code: "browser_timeout"},
		"the tab is gone":             {Code: "browser_tab_not_found"},
		"the worker's own timeout":    {Code: "timeout"},
		"no answer at all":            {NoAnswer: true},
	} {
		t.Run(name, func(t *testing.T) {
			conn, fake := connect(t)
			fake.Page.Signup = true
			var uploaded atomic.Bool
			upload := workertest.Defaults()[worker.OpEngineUpload]
			fake.Handle(worker.OpEngineUpload, func(w *workertest.Worker, r workertest.Req) workertest.Reply {
				rep := upload(w, r)
				uploaded.Store(true)
				return rep
			})
			eval := workertest.Defaults()[worker.OpEngineEvaluate]
			fake.Handle(worker.OpEngineEvaluate, func(w *workertest.Worker, r workertest.Req) workertest.Reply {
				if uploaded.Load() {
					return after
				}
				return eval(w, r)
			})
			req := request(fill.ModeSignup)
			req.Deadline = time.Now().Add(3 * time.Second)
			res, _ := Fill(context.Background(), conn, engine(), req)
			if res.Outcome != fill.SignupUnclear {
				t.Fatalf("after the upload: %+v", res)
			}
			if got := fake.Page.Values(); len(got) != 1 {
				t.Fatal("the form did not get the values")
			}
		})
	}
	// An upload the worker never answers may have reached the page all the same.
	conn, fake := connect(t)
	fake.Page.Signup = true
	fake.Handle(worker.OpEngineUpload, func(*workertest.Worker, workertest.Req) workertest.Reply {
		return workertest.Reply{NoAnswer: true}
	})
	req := request(fill.ModeSignup)
	req.Deadline = time.Now().Add(2 * time.Second)
	if res, _ := Fill(context.Background(), conn, engine(), req); res.Outcome != fill.SignupUnclear {
		t.Fatalf("an unanswered upload: %+v", res)
	}
}

// The bound tab must still be there, the active one, and on the record's site; else nothing runs and no value goes
// anywhere.
func TestFillChecksTheBoundTab(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prep    func(conn *worker.Conn, fake *workertest.Worker) Request
		outcome fill.Outcome
		detail  string
	}{
		{"another tab is active", func(conn *worker.Conn, _ *workertest.Worker) Request {
			_, _ = conn.Call(context.Background(), worker.OpEngineNewTab, map[string]any{"url": "https://example.com/"}, 0)
			return request(fill.ModeLogin)
		}, fill.TargetGone, "tab_changed"},
		{"the tab is gone", func(*worker.Conn, *workertest.Worker) Request {
			r := request(fill.ModeLogin)
			r.Tab = "1700000000000-0000000000ff"
			return r
		}, fill.TargetGone, "tab_changed"},
		{"another site", func(_ *worker.Conn, fake *workertest.Worker) Request {
			fake.Page.Navigate("https://bank.example/login")
			return request(fill.ModeSignup)
		}, fill.WrongSite, "tab_origin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, fake := connect(t)
			req := tc.prep(conn, fake)
			res, _ := Fill(context.Background(), conn, engine(), req)
			if res.Outcome != tc.outcome || res.Detail != tc.detail {
				t.Fatalf("fill: %+v", res)
			}
			for _, op := range fake.Ops() {
				switch op {
				case worker.OpEngineEvaluate, worker.OpEngineUpload, worker.OpEngineProtect:
					t.Fatalf("%s ran", op)
				}
			}
			if fake.Page.Ended != 1 {
				t.Fatal("the window stayed open")
			}
		})
	}
}

// The pre-check looks at the bound tab with no value: it passes with the form's rules, or refuses.
func TestPrecheck(t *testing.T) {
	conn, fake := connect(t)
	fake.Page.Check = map[string]any{"a": "ok", "r": map[string]any{"min": 10, "max": 5000, "pattern": "[a-z]+",
		"rules": "minlength: 10;\u0007"}}
	res, info := Precheck(context.Background(), conn, engine(), workertest.FirstTab, testOrigins, testLogin)
	if !res.OK() || res.Rules != (fill.Rules{MinLength: 10, Pattern: "[a-z]+"}) || !info.Began {
		t.Fatalf("pre-check: %+v %+v", res, info)
	}
	fake.Page.Check = map[string]any{"a": "no_signup_form", "d": "current_password"}
	if res, _ := Precheck(context.Background(), conn, engine(), workertest.FirstTab, testOrigins, testLogin); res.Outcome !=
		fill.NoSignupForm || res.Detail != "current_password" {
		t.Fatalf("a change-password form: %+v", res)
	}
	if res, _ := Precheck(context.Background(), conn, engine(), "1700000000000-0000000000ff", testOrigins,
		testLogin); res.Outcome != fill.TargetGone {
		t.Fatalf("a tab that is gone: %+v", res)
	}
	noValues(t, fake)
	if len(fake.Page.Protected) != 0 {
		t.Fatal("a pre-check protected values")
	}
}

// The worker's errors map to the engine's kinds; the context's pass as they are.
func TestDriverErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		kind fill.ErrorKind
	}{
		{&worker.Error{Code: "browser_tab_not_found"}, fill.KindGone},
		{&worker.Error{Code: "browser_tab_closed"}, fill.KindGone},
		{&worker.Error{Code: "no_browser"}, fill.KindGone},
		{&worker.Error{Code: "busy"}, fill.KindGone},
		{&worker.Error{Code: "browser_stale_ref"}, fill.KindStale},
		{&worker.Error{Code: "browser_timeout"}, fill.KindUnavailable},
		{&worker.Error{Code: "timeout"}, fill.KindUnavailable},
		{&worker.Error{Code: "browser_unknown_error"}, fill.KindFailed},
		{&worker.Error{Code: "bad_request"}, fill.KindFailed},
		{worker.ErrTimeout, fill.KindUnavailable},
		{worker.ErrClosed, fill.KindUnavailable},
	} {
		var fe *fill.Error
		if got := driverError(tc.err); !errors.As(got, &fe) || fe.Kind != tc.kind {
			t.Errorf("%v: %v", tc.err, got)
		}
	}
	for _, err := range []error{context.DeadlineExceeded, context.Canceled} {
		if got := driverError(err); !errors.Is(got, err) {
			t.Errorf("%v: %v", err, got)
		}
	}
	// A tab the worker no longer knows is closed already.
	conn, _ := connect(t)
	if err := NewDriver(conn).CloseTab(context.Background(), "1700000000000-0000000000ff"); err != nil {
		t.Fatalf("close of a gone tab: %v", err)
	}
}

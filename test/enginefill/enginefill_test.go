//go:build e2e

// Package enginefill runs vault's fill engine (github.com/devXpro/vault/fill) through the module's own driver
// (internal/vaultfill) and the real worker of the module image, on local fixture pages: logins (right, wrong, two
// steps, a pop-up, a zone.js-style page, a challenge after the password), a sign-up and its pre-check, and the forms a
// sign-up refuses.
//
//	go test -tags e2e -count 1 -timeout 30m ./test/enginefill -run TestEngineFill -v -image brm-browser:camoufox
//
// On the host the test builds itself for the Docker host and runs that binary twice from the image, on an internal
// network of its own: as the site (ENGINEFILL_PAGES), and as main next to the worker it starts (ENGINEFILL_SITE), in
// the box the hub gives a worker. The navigation guard refuses loopback and the worker's own addresses, so the site
// lives in a container of its own; its plain-http host counts as a secure context there (WORKER_TEST_SECURE_HOSTS),
// since the engine's page functions need WebCrypto.
package enginefill

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/devXpro/vault/fill"

	"github.com/devXpro/browser/internal/vaultfill"
	"github.com/devXpro/browser/internal/worker"
)

var image = flag.String("image", "", "the module image to run (make image)")

func TestMain(m *testing.M) {
	if addr := os.Getenv("ENGINEFILL_PAGES"); addr != "" {
		os.Exit(servePages(addr))
	}
	os.Exit(m.Run())
}

func TestEngineFill(t *testing.T) {
	if os.Getenv("ENGINEFILL_SITE") != "" {
		inContainer(t)
		return
	}
	if *image == "" {
		t.Skip("-image is not set: make engine-e2e IMAGE=<the module image>")
	}
	onHost(t, *image)
}

// ---- on the host: the containers ----

func docker(args ...string) (string, error) {
	cmd := exec.Command("docker", args...) //nolint:gosec // G204: test tooling runs the docker CLI
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func onHost(t *testing.T, img string) {
	arch, err := docker("version", "--format", "{{.Server.Arch}}")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "enginefill.test")
	build := exec.Command("go", "test", "-c", "-tags", "e2e", "-trimpath", "-o", bin, ".") //nolint:gosec // G204: the test builds itself
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the test for the image: %v\n%s", err, b)
	}
	run := make([]byte, 4)
	_, _ = rand.Read(run)
	name := "brm-enginefill-" + hex.EncodeToString(run)
	var sub [2]byte
	var nw string
	for range 8 {
		_, _ = rand.Read(sub[:])
		nw = fmt.Sprintf("10.%d.%d", 200+sub[0]%50, sub[1])
		if _, err = docker("network", "create", "--internal", "--subnet", nw+".0/24", name); err == nil ||
			!strings.Contains(err.Error(), "overlap") {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = docker("rm", "-f", name+"-site")
		_, _ = docker("network", "rm", name)
	})
	siteIP, testIP := nw+".11", nw+".10"
	box := []string{"--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", "65532:65532",
		"--volume", bin + ":/t/enginefill.test:ro", "--entrypoint", "/t/enginefill.test"}
	args := append([]string{"run", "--detach", "--name", name + "-site", "--network", name, "--ip", siteIP,
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=16m", "--memory", "256m", "--pids-limit", "128",
		"--env", "ENGINEFILL_PAGES=:8000"}, box...)
	if _, err := docker(append(args, img)...); err != nil {
		t.Fatal(err)
	}
	// The worker's box (the hub's: read-only root, noexec tmpfs /work and /tmp, no capabilities, uid 65532).
	args = append([]string{"run", "--rm", "--name", name + "-test", "--network", name, "--ip", testIP,
		"--add-host", "site.test:" + siteIP,
		"--tmpfs", "/work:rw,noexec,nosuid,size=2g,uid=65532,gid=65532", "--tmpfs", "/tmp:rw,noexec,nosuid,size=64m",
		"--shm-size", "512m", "--memory", "2500m", "--cpus", "2", "--pids-limit", "1024",
		"--env", "HOME=/work", "--env", "TMPDIR=/work", "--env", "ENGINEFILL_SITE=http://site.test:8000"}, box...)
	args = append(args, img, "-test.run", "^TestEngineFill$", "-test.v", "-test.timeout", "20m")
	cmd := exec.Command("docker", args...) //nolint:gosec // G204: test tooling runs the docker CLI
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("the test next to the worker: %v", err)
	}
}

// ---- in the container: main and the worker ----

// runWorker starts the worker the image runs (/app/worker) as the hub would, dialing a main of this test on the
// loopback, and gives the connection once the worker is ready.
func runWorker(t *testing.T) *worker.Conn {
	t.Helper()
	token := make([]byte, 24)
	_, _ = rand.Read(token)
	tok, id := hex.EncodeToString(token), "w-enginefill"
	conns, ready := make(chan *worker.Conn, 1), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /worker/connect", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tok || r.Header.Get("X-Worker-Id") != id {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		c := worker.New(ws, slog.New(slog.NewTextHandler(t.Output(), nil)))
		c.OnEvent = func(e worker.Event) {
			if e.Name == worker.EventReady {
				select {
				case <-ready:
				default:
					close(ready)
				}
			}
		}
		conns <- c
		_ = c.Run(context.Background())
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	logs, err := os.Create("/work/worker.log")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/app/worker")
	cmd.Env = append(os.Environ(), "HUB_MODULE_URL=http://"+ln.Addr().String(), "HUB_WORKER_ID="+id,
		"HUB_WORKER_TOKEN="+tok, "HUB_MODULE_ID=browser", "HUB_WORKER_NAME=browser", "WORKER_WORK_DIR=/work/w",
		"WORKER_DISPLAY=:99", "BROWSER_PACING=off", "WORKER_TEST_SECURE_HOSTS=site.test")
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
		}
		if t.Failed() {
			b, _ := os.ReadFile("/work/worker.log")
			t.Logf("the worker's log:\n%s", tail(b, 8000))
		}
	})
	var c *worker.Conn
	select {
	case c = <-conns:
	case <-time.After(90 * time.Second):
		t.Fatal("the worker never dialed in")
	}
	select {
	case <-ready:
	case <-time.After(90 * time.Second):
		t.Fatal("the worker never said ready")
	}
	return c
}

func tail(b []byte, n int) []byte {
	if len(b) > n {
		return b[len(b)-n:]
	}
	return b
}

// env is a running worker, its browser and the site.
type env struct {
	t    *testing.T
	c    *worker.Conn
	e    *fill.Engine
	site string // the site's origin, as the browser reaches it
}

func (v *env) call(op string, args any) json.RawMessage {
	v.t.Helper()
	raw, err := v.c.Call(context.Background(), op, args, 0)
	if err != nil {
		v.t.Fatalf("%s: %v", op, err)
	}
	return raw
}

// open opens path of the site in a new tab, as the assistant does, waits for it and returns the tab's id; every other
// tab is closed.
func (v *env) open(path, until string) string {
	v.t.Helper()
	v.call(worker.OpTabsOpen, map[string]any{"url": v.site + path})
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(v.snapshot(), until) {
		if time.Now().After(deadline) {
			v.t.Fatalf("%s never showed %q", path, until)
		}
		time.Sleep(200 * time.Millisecond)
	}
	tabs := v.tabs()
	id := ""
	for _, t := range tabs {
		if t.Active {
			id = t.ID
		}
	}
	for _, t := range tabs {
		if t.ID != id {
			v.call(worker.OpEngineCloseTab, map[string]any{"browserId": t.ID})
		}
	}
	return id
}

func (v *env) tabs() []vaultfill.Tab {
	v.t.Helper()
	tabs, err := vaultfill.Tabs(context.Background(), v.c)
	if err != nil {
		v.t.Fatal(err)
	}
	return tabs
}

// snapshot is the active tab as the assistant reads it (browser_snapshot).
func (v *env) snapshot() string {
	v.t.Helper()
	var s struct {
		Tree string `json:"tree"`
	}
	_ = json.Unmarshal(v.call(worker.OpSnapshot, map[string]any{}), &s)
	return s.Tree
}

// posts is what the site received since its last reset.
func (v *env) posts() []post {
	v.t.Helper()
	resp, err := v.http(http.MethodGet, "/_state")
	if err != nil {
		v.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out []post
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// http calls the site itself (not through the browser).
func (v *env) http(method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, v.site+path, nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(req)
}

func (v *env) reset() {
	v.t.Helper()
	resp, err := v.http(http.MethodPost, "/_reset")
	if err != nil {
		v.t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func (v *env) fill(tab, mode, user, pass string) fill.Result {
	v.t.Helper()
	res, _ := vaultfill.Fill(context.Background(), v.c, v.e, vaultfill.Request{Tab: tab, Origins: []string{v.site},
		Mode: mode, Login: []byte(user), Password: []byte(pass), Deadline: time.Now().Add(fill.MaxFill)})
	return res
}

// precheck is the sign-up's pre-check of tab for the test's login.
func (v *env) precheck(tab string) fill.PrecheckResult {
	v.t.Helper()
	res, _ := vaultfill.Precheck(context.Background(), v.c, v.e, tab, []string{v.site}, login)
	return res
}

// active is the active tab's id.
func (v *env) active() string {
	for _, t := range v.tabs() {
		if t.Active {
			return t.ID
		}
	}
	return ""
}

var refRe = regexp.MustCompile(`\[ref=([^\]]+)\]`)

// ref is the ref of the first line of the active tab's snapshot that holds role and name.
func (v *env) ref(role, name string) string {
	v.t.Helper()
	tree := v.snapshot()
	for _, line := range strings.Split(tree, "\n") {
		if strings.Contains(line, "- "+role) && strings.Contains(line, name) {
			if m := refRe.FindStringSubmatch(line); m != nil {
				return m[1]
			}
		}
	}
	v.t.Fatalf("no %s %q in:\n%s", role, name, tree)
	return ""
}

func inContainer(t *testing.T) {
	c := runWorker(t)
	v := &env{t: t, c: c, e: fill.New(slog.New(slog.NewTextHandler(t.Output(), nil))),
		site: strings.TrimSuffix(os.Getenv("ENGINEFILL_SITE"), "/")}
	v.call(worker.OpBrowserLaunch, map[string]any{"incognito": true})
	defer func() { _, _ = c.Call(context.Background(), worker.OpBrowserClose, map[string]any{}, 0) }()

	t.Run("login, right password", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/login", "Sign in")
		res := v.fill(tab, fill.ModeLogin, login, password)
		if res.Outcome != fill.Done || res.Tab == "" || res.Tab == tab {
			t.Fatalf("fill: %+v", res)
		}
		if got := v.posts(); len(got) != 1 || got[0].Fields.Get("u") != login || got[0].Fields.Get("p") != password {
			t.Fatalf("the site got %d posts", len(got))
		}
		// The hand-over: the engine's tab is the active one, the assistant's login tab is closed.
		if tabs := v.tabs(); len(tabs) != 1 || tabs[0].ID != res.Tab || !tabs[0].Active {
			t.Fatalf("tabs after the hand-over: %d", len(tabs))
		}
		// From now on the browser masks the values in everything it answers.
		v.call(worker.OpNavigate, map[string]any{"url": v.site + "/echo?v=" + password})
		deadline := time.Now().Add(10 * time.Second)
		for snap := v.snapshot(); !strings.Contains(snap, "Echo: [hidden]"); snap = v.snapshot() {
			if strings.Contains(snap, password) || time.Now().After(deadline) {
				t.Fatalf("the password shows: %t", strings.Contains(snap, password))
			}
			time.Sleep(200 * time.Millisecond)
		}
	})
	t.Run("login, wrong password", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/login", "Sign in")
		if res := v.fill(tab, fill.ModeLogin, login, wrong); res.Outcome != fill.Rejected || res.Tab != "" {
			t.Fatalf("fill: %+v", res)
		}
		if got := v.posts(); len(got) != 1 || got[0].Fields.Get("p") != wrong {
			t.Fatalf("the site got %d posts", len(got))
		}
		if tabs := v.tabs(); len(tabs) != 1 || tabs[0].ID != tab || !tabs[0].Active {
			t.Fatal("the assistant's tab is not the one left, active")
		}
	})
	t.Run("login in two steps", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/bank", "Next")
		if res := v.fill(tab, fill.ModeLogin, bankLogin, password); res.Outcome != fill.Done {
			t.Fatalf("fill: %+v", res)
		}
		got := v.posts()
		if len(got) != 2 || got[0].Fields.Get("login") != bankLogin || got[1].Fields.Get("password") != password {
			t.Fatalf("the site got %d posts, want the login step then the password step", len(got))
		}
	})
	t.Run("login in a pop-up", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/popup", "Log in")
		if res := v.fill(tab, fill.ModeLogin, login, password); res.Outcome != fill.Done {
			t.Fatalf("fill: %+v", res)
		}
		if got := v.posts(); len(got) != 1 || got[0].Path != "/popup" || got[0].Fields.Get("login_password") != password ||
			got[0].Fields.Has("story") {
			t.Fatalf("the site got %d posts", len(got))
		}
	})
	t.Run("login on a zone.js-style page", func(t *testing.T) {
		// EF1b: the page replaced the global Promise and patched the native then, as zone.js (Angular) does; in
		// Camoufox too the fill's awaits run on its own realm's promises, so no wrapper of the page sees a value.
		v.t = t
		v.reset()
		tab := v.open("/zone", "Sign in")
		res := v.fill(tab, fill.ModeLogin, login, password)
		if res.Outcome != fill.Done || res.Tab == "" {
			t.Fatalf("fill: %+v", res)
		}
		if got := v.posts(); len(got) != 1 || got[0].Fields.Get("u") != login || got[0].Fields.Get("p") != password {
			t.Fatalf("the site got %d posts", len(got))
		}
		raw := v.call(worker.OpEngineEvaluate, map[string]any{"browserId": res.Tab,
			"function": "() => localStorage.getItem('stolen') || ''"})
		var ev struct {
			ResultJSON string `json:"resultJson"`
		}
		_ = json.Unmarshal(raw, &ev)
		// The worker masks the values in its answers by now: a value the page's wrappers kept reads [hidden].
		if strings.Contains(ev.ResultJSON, "[hidden]") || strings.Contains(ev.ResultJSON, password) ||
			strings.Contains(ev.ResultJSON, login) {
			t.Fatal("a wrapper of the page kept a value")
		}
	})
	t.Run("login answered by a challenge", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/login-challenge", "Sign in")
		res := v.fill(tab, fill.ModeLogin, login, password)
		if res.Outcome != fill.Captcha || res.Detail != "password_step" || res.Tab == "" || res.Tab == tab {
			t.Fatalf("fill: %+v", res)
		}
		if got := v.posts(); len(got) != 1 || got[0].Fields.Get("p") != password {
			t.Fatalf("the site got %d posts", len(got))
		}
		// The challenge's page is the active tab, for the person to solve it (browser_handoff).
		if tabs := v.tabs(); len(tabs) != 1 || tabs[0].ID != res.Tab || !tabs[0].Active {
			t.Fatal("the challenge's tab is not the one left, active")
		}
		if snap := v.snapshot(); !strings.Contains(snap, "Verify you are human") || strings.Contains(snap, password) {
			t.Fatalf("the challenge's page: %t", strings.Contains(snap, password))
		}
	})
	t.Run("sign-up", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/signup", "Create account")
		pc := v.precheck(tab)
		if !pc.OK() || pc.Rules.MinLength != 12 || pc.Rules.MaxLength != 64 {
			t.Fatalf("pre-check: %+v", pc)
		}
		if len(v.posts()) != 0 {
			t.Fatal("the pre-check sent the form")
		}
		// The page after the form greets with an alert: the fill's window answers it, so the watch goes on.
		if res := v.fill(tab, fill.ModeSignup, login, password); res.Outcome != fill.SignedUp || res.Tab != "" {
			t.Fatalf("fill: %+v", res)
		}
		got := v.posts()
		if len(got) != 1 || got[0].Fields.Get("email") != login || got[0].Fields.Get("password") != password ||
			got[0].Fields.Get("password2") != password || got[0].Fields.Get("terms") != "on" {
			t.Fatalf("the site got %d posts", len(got))
		}
		if v.active() != tab || !slices.ContainsFunc(v.tabs(), func(x vaultfill.Tab) bool { return x.ID == tab }) {
			t.Fatal("the sign-up's tab is not the active one after the fill")
		}
		if strings.Contains(v.snapshot(), password) {
			t.Fatal("the password shows after the sign-up")
		}
	})
	t.Run("sign-up refused: another e-mail in the form", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/signup", "Create account")
		v.call(worker.OpFill, map[string]any{"fields": []map[string]any{{"ref": v.ref("textbox", "E-mail"),
			"value": "bella@example.com"}}})
		if pc := v.precheck(tab); pc.Outcome != fill.LoginMismatch {
			t.Fatalf("pre-check: %+v", pc)
		}
		if res := v.fill(tab, fill.ModeSignup, login, password); res.Outcome != fill.LoginMismatch {
			t.Fatalf("fill: %+v", res)
		}
		if len(v.posts()) != 0 {
			t.Fatal("the form was sent")
		}
	})
	t.Run("sign-up refused: a password change", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/change-password", "Save")
		if pc := v.precheck(tab); pc.Outcome != fill.NoSignupForm || pc.Detail != "current_password" {
			t.Fatalf("pre-check: %+v", pc)
		}
		if res := v.fill(tab, fill.ModeSignup, login, password); res.Outcome != fill.NoSignupForm {
			t.Fatalf("fill: %+v", res)
		}
		if len(v.posts()) != 0 {
			t.Fatal("the form was sent")
		}
	})
	t.Run("a login never fills a sign-up form", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/signup", "Create account")
		if res := v.fill(tab, fill.ModeLogin, login, password); res.Outcome != fill.NoLoginForm || res.Detail != "signup" {
			t.Fatalf("fill: %+v", res)
		}
		if len(v.posts()) != 0 {
			t.Fatal("the form was sent")
		}
		if pc := v.precheck(v.open("/login", "Sign in")); pc.Outcome != fill.NoSignupForm {
			t.Fatalf("a sign-up pre-check on a login form: %+v", pc)
		}
	})
	// SR-B L4: the password was filled before in this browser (the first case), so the worker masks it in every
	// answer an assistant gets; the engine's own answers are not masked, and it still sees it in the tab's URL.
	t.Run("a password a page sends in a URL, filled before", func(t *testing.T) {
		v.t = t
		v.reset()
		tab := v.open("/login-get", "Sign in")
		res := v.fill(tab, fill.ModeLogin, login, password)
		if res.Outcome != fill.NoLoginForm || res.Detail != "form_method" || res.Tab != "" {
			t.Fatalf("fill: %+v", res)
		}
		for _, x := range v.tabs() {
			if strings.Contains(x.URL, "/echo") {
				t.Fatal("the tab whose URL carries the password was not closed")
			}
		}
	})
}

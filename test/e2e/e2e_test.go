//go:build e2e

// Package e2e runs the real module image (main and its workers) against the fake hub (internal/fakehub) on the
// local Docker: the scripted scenario over MCP on a fixture site (TestScenario), and a no-login smoke on real sites
// (TestSites). Both need Docker and a built image:
//
//	go test -tags e2e -count 1 -timeout 30m ./test/e2e -run TestScenario -image brm-browser:camoufox -v
//	go test -tags e2e -count 1 -timeout 30m ./test/e2e -run TestSites -image brm-browser:camoufox -shots <dir> -v
package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/browser/internal/fakehub"
	"github.com/devXpro/browser/internal/tabwire"
)

var (
	image = flag.String("image", "", "the module image to run, e.g. brm-browser:camoufox")
	shots = flag.String("shots", "", "a directory outside the repo for screenshots and live frames (none: not kept)")
)

const account = "a-e2e"

// startStack brings the module up behind the fake hub; internet gives the workers internet egress instead of the
// internal network with the fixture site.
func startStack(t *testing.T, internet bool) *fakehub.Hub {
	t.Helper()
	if *image == "" {
		t.Skip("no -image")
	}
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	// The scenario restarts main (step 7c): its /data is a volume, as the deployer gives one.
	cfg := fakehub.Config{Image: *image, Repo: repo, Dir: t.TempDir(), Internet: internet, Volume: !internet,
		Log: slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}))}
	if !internet {
		cfg.FixtureBin = buildFixture(t, repo)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	started := time.Now()
	h, err := fakehub.Start(ctx, cfg)
	if h != nil {
		t.Cleanup(func() {
			if t.Failed() {
				for _, c := range []string{h.MainName()} {
					t.Logf("--- %s log tail ---\n%s", c, h.Logs(context.Background(), c, 60))
				}
			}
			if err := h.Close(); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		})
	}
	if err != nil {
		t.Fatalf("stack: %v", err)
	}
	t.Logf("stack %s up in %.1fs: main %s, gateway %s", h.Run(), time.Since(started).Seconds(), h.ModuleURL(),
		h.Issuer())
	return h
}

// buildFixture builds cmd/fakehub for the Docker host's architecture: the fixture site's server.
func buildFixture(t *testing.T, repo string) string {
	t.Helper()
	arch, err := exec.Command("docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker version: %v", err)
	}
	out := filepath.Join(t.TempDir(), "fakehub")
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, "./cmd/fakehub") //nolint:gosec // G204: the test builds its own tool
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the fixture server: %v\n%s", err, b)
	}
	return out
}

// ---- an assistant over MCP ----

type assistant struct {
	t  *testing.T
	cs *mcp.ClientSession
}

func connect(t *testing.T, h *fakehub.Hub, person string) *assistant {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "e2e-assistant", Version: "1"}, nil)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: h.Issuer() + "/as/" + account + "/" + person + "/mcp", DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &assistant{t: t, cs: cs}
}

// answer is a tool's answer with the page markers taken out.
type answer struct {
	Text    string
	Data    map[string]any
	IsError bool
	Images  [][]byte
}

var reMarker = regexp.MustCompile(`\[\[/?page [0-9a-f]{8}\]\]`)

func unwrap(s string) string { return reMarker.ReplaceAllString(s, "") }

func (a *assistant) call(name string, args map[string]any) (answer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	res, err := a.cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return answer{}, fmt.Errorf("%s: %w", name, err)
	}
	var ans answer
	ans.IsError = res.IsError
	var text strings.Builder
	for _, c := range res.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			text.WriteString(c.Text)
		case *mcp.ImageContent:
			ans.Images = append(ans.Images, c.Data)
		}
	}
	ans.Text = unwrap(text.String())
	if res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal([]byte(unwrap(string(raw))), &ans.Data)
	}
	if ans.IsError {
		return ans, fmt.Errorf("%s answered an error: %s", name, ans.Text)
	}
	return ans, nil
}

// waitRunning polls browser_status until the browser runs.
func (a *assistant) waitRunning(d time.Duration) (answer, error) {
	deadline := time.Now().Add(d)
	for {
		st, err := a.call("browser_status", nil)
		if err != nil {
			return st, err
		}
		if st.Data["state"] == "running" {
			return st, nil
		}
		if time.Now().After(deadline) {
			return st, fmt.Errorf("not running after %s: %s", d, st.Text)
		}
		time.Sleep(time.Second)
	}
}

func (a *assistant) start(incognito bool) (answer, time.Duration, error) {
	began := time.Now()
	args := map[string]any{}
	if incognito {
		args["incognito"] = true
	}
	if _, err := a.call("browser_start", args); err != nil {
		return answer{}, 0, err
	}
	st, err := a.waitRunning(2 * time.Minute)
	return st, time.Since(began), err
}

func (a *assistant) snapshot() (string, error) {
	r, err := a.call("browser_snapshot", nil)
	return r.Text, err
}

func (a *assistant) navigate(url string) (answer, error) {
	return a.call("browser_navigate", map[string]any{"url": url})
}

// ref finds the ref of an element of a role and an exact name in a snapshot.
func ref(snap, role, name string) (string, error) {
	re := regexp.MustCompile(`- ` + regexp.QuoteMeta(role) + ` "` + regexp.QuoteMeta(name) +
		`"[^\n]*?\[ref=((?:f\d+)?e\d+)\]`)
	m := re.FindStringSubmatch(snap)
	if m == nil {
		return "", fmt.Errorf("no %s %q in the snapshot", role, name)
	}
	return m[1], nil
}

// ---- the record of a run ----

type step struct {
	name string
	ok   bool
	took time.Duration
	note string
}

type record struct {
	t     *testing.T
	steps []step
}

func (r *record) step(name string, fn func() (string, error)) bool {
	began := time.Now()
	note, err := fn()
	s := step{name: name, ok: err == nil, took: time.Since(began), note: note}
	if err != nil {
		s.note = strings.TrimSpace(note + " " + err.Error())
		r.t.Errorf("FAIL %s (%.1fs): %s", name, s.took.Seconds(), s.note)
	} else {
		r.t.Logf("ok   %s (%.1fs): %s", name, s.took.Seconds(), note)
	}
	r.steps = append(r.steps, s)
	return err == nil
}

func (r *record) report(title string) {
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n| step | result | time | note |\n|---|---|---|---|\n", title)
	for _, s := range r.steps {
		res := "ok"
		if !s.ok {
			res = "FAIL"
		}
		fmt.Fprintf(&b, "| %s | %s | %.1fs | %s |\n", s.name, res, s.took.Seconds(), strings.ReplaceAll(s.note, "|", "/"))
	}
	r.t.Log(b.String())
}

func engineOf(img string) string {
	_, tag, _ := strings.Cut(img, ":")
	if tag == "" {
		return "engine"
	}
	return tag
}

func saveShot(name string, data []byte) string {
	if *shots == "" || len(data) == 0 {
		return ""
	}
	if err := os.MkdirAll(*shots, 0o700); err != nil {
		return ""
	}
	p := filepath.Join(*shots, name)
	if os.WriteFile(p, data, 0o600) != nil {
		return ""
	}
	return p
}

func httpGet(url string) (int, string, []byte, error) {
	resp, err := http.Get(url) //nolint:gosec,noctx // the fake hub's own gateway
	if err != nil {
		return 0, "", nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), b, err
}

func waitWorkers(h *fakehub.Hub, n int, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		names, err := h.Containers(context.Background(), "worker")
		if err == nil && len(names) == n {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d worker containers, want %d (%w)", len(names), n, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// ---- the live viewer ----

type viewer struct {
	c      *websocket.Conn
	mu     sync.Mutex
	states []string
	metas  int
	metaW  int
	metaH  int
	frames [][]byte
	code   websocket.StatusCode
	done   chan struct{}
}

func dialViewer(h *fakehub.Hub, person, session string) (*viewer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(h.Issuer(), "http") + "/as/" + account + "/" + person + "/live/" + session
	c, _, err := websocket.Dial(ctx, url, nil) //nolint:bodyclose // the conn owns the response
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(1 << 20)
	v := &viewer{c: c, done: make(chan struct{})}
	go v.read()
	return v, nil
}

func (v *viewer) read() {
	defer close(v.done)
	for {
		typ, data, err := v.c.Read(context.Background())
		if err != nil {
			v.mu.Lock()
			v.code = websocket.CloseStatus(err)
			v.mu.Unlock()
			return
		}
		v.mu.Lock()
		switch {
		case typ == websocket.MessageBinary && len(data) > 1 && data[0] == 0x01:
			v.frames = append(v.frames, data[1:])
		case typ == websocket.MessageText:
			var m struct {
				T     string `json:"t"`
				W     int    `json:"w"`
				H     int    `json:"h"`
				State string `json:"state"`
			}
			if json.Unmarshal(data, &m) == nil {
				switch m.T {
				case "meta":
					v.metas++
					v.metaW, v.metaH = m.W, m.H
				case "state":
					v.states = append(v.states, m.State)
				}
			}
		}
		v.mu.Unlock()
	}
}

func (v *viewer) send(m map[string]any) error {
	b, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return v.c.Write(ctx, websocket.MessageText, b)
}

// waitState waits until the viewer's state message number n (from 1) is want.
func (v *viewer) waitState(n int, want string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		v.mu.Lock()
		states := append([]string(nil), v.states...)
		v.mu.Unlock()
		if len(states) >= n && states[n-1] == want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the viewer's states %v, want %q as number %d", states, want, n)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (v *viewer) frameCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.frames)
}

func (v *viewer) waitFrames(n int, d time.Duration) error {
	deadline := time.Now().Add(d)
	for v.frameCount() < n {
		if time.Now().After(deadline) {
			return fmt.Errorf("%d frames after %s, want %d", v.frameCount(), d, n)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

func (v *viewer) frame(i int) []byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.frames) == 0 {
		return nil
	}
	if i < 0 {
		i = len(v.frames) + i
	}
	return v.frames[max(0, min(i, len(v.frames)-1))]
}

// ---- the scripted scenario ----

func fixture(path string) string {
	return fmt.Sprintf("http://%s:%d%s", fakehub.FixtureHost, fakehub.FixturePort, path)
}

// boxProbe runs inside a worker's container (docker exec, the container's user and box): what the box allows.
const boxProbe = `
import json, os, shutil, socket, subprocess, sys
main_host, gw_port = sys.argv[1], int(sys.argv[2])
out = {}
out["user"] = "%d:%d" % (os.getuid(), os.getgid())
status = dict(l.split(":", 1) for l in open("/proc/self/status").read().splitlines() if ":" in l)
out["cap_eff"] = status["CapEff"].strip()
out["no_new_privs"] = status["NoNewPrivs"].strip()
mounts = {}
for line in open("/proc/self/mounts").read().splitlines():
    f = line.split()
    mounts[f[1]] = f[3]
out["mount_root"] = mounts.get("/", "")
out["mount_work"] = mounts.get("/work", "")
out["mount_tmp"] = mounts.get("/tmp", "")
out["mount_shm"] = mounts.get("/dev/shm", "")
try:
    open("/probe", "w").close()
    out["root_write"] = "written"
except OSError as e:
    out["root_write"] = type(e).__name__
try:
    shutil.copy("/bin/true", "/work/probe-true")
    os.chmod("/work/probe-true", 0o755)
    subprocess.run(["/work/probe-true"], check=True)
    out["work_exec"] = "ran"
except OSError as e:
    out["work_exec"] = type(e).__name__
finally:
    try:
        os.remove("/work/probe-true")
    except OSError:
        pass
out["present"] = sorted(p for p in ("/run/secrets", "/run/hub", "/data") if os.path.exists(p))
out["hub_env"] = sorted(k for k in os.environ if k.startswith("HUB_"))
def tcp(host, port):
    try:
        socket.create_connection((host, port), timeout=3).close()
        return "open"
    except OSError as e:
        return type(e).__name__
out["reach"] = {"main": tcp(main_host, 8080), "fixture": tcp("shop.example.net", 8000),
                "hub_on_host": tcp("host.docker.internal", gw_port), "internet": tcp("1.1.1.1", 443)}
print(json.dumps(out, sort_keys=True))
`

func checkBox(h *fakehub.Hub, container string) (string, error) {
	port := h.Issuer()[strings.LastIndex(h.Issuer(), ":")+1:]
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := h.Exec(ctx, container, "/app/venv/bin/python", "-I", "-c", boxProbe, h.MainName(), port)
	if err != nil {
		return "", err
	}
	var p struct {
		User       string            `json:"user"`
		CapEff     string            `json:"cap_eff"`
		NoNewPrivs string            `json:"no_new_privs"`
		Root       string            `json:"mount_root"`
		Work       string            `json:"mount_work"`
		Tmp        string            `json:"mount_tmp"`
		Shm        string            `json:"mount_shm"`
		RootWrite  string            `json:"root_write"`
		WorkExec   string            `json:"work_exec"`
		Present    []string          `json:"present"`
		HubEnv     []string          `json:"hub_env"`
		Reach      map[string]string `json:"reach"`
	}
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		return out, err
	}
	var bad []string
	has := func(opts, o string) bool { return strings.Contains(","+opts+",", ","+o+",") }
	wantEnv := "HUB_MODULE_ID HUB_MODULE_URL HUB_WORKER_ID HUB_WORKER_NAME HUB_WORKER_TOKEN"
	switch {
	case p.User != "65532:65532":
		bad = append(bad, "user "+p.User)
	case p.CapEff != "0000000000000000":
		bad = append(bad, "capabilities "+p.CapEff)
	case p.NoNewPrivs != "1":
		bad = append(bad, "no_new_privs "+p.NoNewPrivs)
	}
	if !has(p.Root, "ro") || p.RootWrite == "written" {
		bad = append(bad, "root writable")
	}
	if !has(p.Work, "noexec") || !has(p.Tmp, "noexec") || p.WorkExec == "ran" {
		bad = append(bad, "exec from /work or /tmp")
	}
	if len(p.Present) > 0 {
		bad = append(bad, "present: "+strings.Join(p.Present, ","))
	}
	if strings.Join(p.HubEnv, " ") != wantEnv {
		bad = append(bad, "env "+strings.Join(p.HubEnv, ","))
	}
	if p.Reach["main"] != "open" || p.Reach["fixture"] != "open" || p.Reach["hub_on_host"] == "open" ||
		p.Reach["internet"] == "open" {
		bad = append(bad, fmt.Sprintf("reach %v", p.Reach))
	}
	note := fmt.Sprintf("user %s, caps %s, nnp %s, root %q, /work %q, /work exec %s, secrets/hub/data absent, env %d "+
		"HUB_* names, reach %v", p.User, p.CapEff, p.NoNewPrivs, firstOpt(p.Root), p.Work, p.WorkExec,
		len(p.HubEnv), p.Reach)
	if len(bad) > 0 {
		return note, fmt.Errorf("box: %s", strings.Join(bad, "; "))
	}
	return note, nil
}

func firstOpt(opts string) string {
	o, _, _ := strings.Cut(opts, ",")
	return o
}

func TestScenario(t *testing.T) {
	h := startStack(t, false)
	const person = "p-e2e-1"
	a := connect(t, h, person)
	r := &record{t: t}
	engine := engineOf(*image)
	defer r.report(fmt.Sprintf("scenario on %s (%s, %s)", *image, runtime.GOOS, time.Now().Format(time.RFC3339)))

	r.step("0 tools/list", func() (string, error) {
		res, err := a.cs.ListTools(context.Background(), nil)
		if err != nil {
			return "", err
		}
		read := 0
		for _, tl := range res.Tools {
			if tl.Annotations != nil && tl.Annotations.ReadOnlyHint {
				read++
			}
		}
		if len(res.Tools) != 36 {
			return "", fmt.Errorf("%d tools, want 36", len(res.Tools))
		}
		return fmt.Sprintf("%d tools (%d read-only hints)", len(res.Tools), read), nil
	})

	var worker fakehub.WorkerInfo
	if !r.step("1 browser_start", func() (string, error) {
		st, took, err := a.start(false)
		if err != nil {
			return "", err
		}
		ws := h.Workers()
		if len(ws) != 1 {
			return "", fmt.Errorf("%d workers run, want 1", len(ws))
		}
		worker = ws[0]
		return fmt.Sprintf("running after %.1fs (cold: container, Xvfb, launch); worker %s at %s; incognito %v",
			took.Seconds(), worker.ID, worker.IP, st.Data["incognito"]), nil
	}) {
		return
	}

	r.step("1b the worker's box", func() (string, error) { return checkBox(h, worker.Container) })

	r.step("2 navigate to the fixture", func() (string, error) {
		res, err := a.navigate(fixture("/form"))
		if err != nil {
			return "", err
		}
		if !strings.Contains(res.Text, "Fixture form") {
			return res.Text, fmt.Errorf("not on the form")
		}
		return res.Text, nil
	})

	var nameRef, colourRef, sendRef string
	r.step("3 snapshot", func() (string, error) {
		snap, err := a.snapshot()
		if err != nil {
			return "", err
		}
		if nameRef, err = ref(snap, "textbox", "Name"); err != nil {
			return snap, err
		}
		if colourRef, err = ref(snap, "combobox", "Colour"); err != nil {
			return snap, err
		}
		if sendRef, err = ref(snap, "button", "Send"); err != nil {
			return snap, err
		}
		return fmt.Sprintf("%d chars; refs Name=%s Colour=%s Send=%s", len(snap), nameRef, colourRef, sendRef), nil
	})

	r.step("4 type, select, click", func() (string, error) {
		if _, err := a.call("browser_type", map[string]any{"ref": nameRef, "text": "Ada"}); err != nil {
			return "", err
		}
		if _, err := a.call("browser_select", map[string]any{"ref": colourRef, "values": []string{"green"}}); err != nil {
			return "", err
		}
		if _, err := a.call("browser_click", map[string]any{"ref": sendRef}); err != nil {
			return "", err
		}
		snap, err := a.snapshot()
		if err != nil {
			return "", err
		}
		if !strings.Contains(snap, "sent: Ada / green") {
			return snap, fmt.Errorf("the page did not take the input")
		}
		return `the page shows "sent: Ada / green"`, nil
	})

	var fileID, link string
	r.step("5a download", func() (string, error) {
		if _, err := a.navigate(fixture("/download")); err != nil {
			return "", err
		}
		snap, err := a.snapshot()
		if err != nil {
			return "", err
		}
		getRef, err := ref(snap, "link", "Get the report")
		if err != nil {
			return snap, err
		}
		if _, err := a.call("browser_click", map[string]any{"ref": getRef}); err != nil {
			return "", err
		}
		deadline := time.Now().Add(45 * time.Second)
		for {
			fs, err := a.call("browser_files", nil)
			if err != nil {
				return "", err
			}
			if list, _ := fs.Data["files"].([]any); len(list) > 0 {
				f, _ := list[0].(map[string]any)
				fileID, _ = f["file"].(string)
				return fmt.Sprintf("kept as %s: %v, %v, %v bytes", fileID, f["name"], f["type"], f["size"]), nil
			}
			if time.Now().After(deadline) {
				return fs.Text, fmt.Errorf("no file after 45 s")
			}
			time.Sleep(time.Second)
		}
	})

	r.step("5b file read", func() (string, error) {
		res, err := a.call("browser_file_read", map[string]any{"file": fileID})
		if err != nil {
			return "", err
		}
		b64, _ := res.Data["base64"].(string)
		got, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || string(got) != fakehub.ReportCSV {
			return res.Text, fmt.Errorf("content %q is not the fixture's", got)
		}
		return fmt.Sprintf("%d bytes, the fixture's content", len(got)), nil
	})

	r.step("5c publish and fetch the link", func() (string, error) {
		res, err := a.call("browser_file_publish", map[string]any{"file": fileID})
		if err != nil {
			return "", err
		}
		link, _ = res.Data["link"].(string)
		if !strings.HasPrefix(link, h.Issuer()+"/api/browser/public/f/") {
			return res.Text, fmt.Errorf("link %q", link)
		}
		status, typ, body, err := httpGet(link)
		if err != nil {
			return "", err
		}
		if status != http.StatusOK || string(body) != fakehub.ReportCSV {
			return "", fmt.Errorf("GET the link: %d %q", status, body)
		}
		tok := strings.Split(strings.TrimPrefix(link, h.Issuer()+"/api/browser/public/f/"), "/")
		return fmt.Sprintf("link /api/browser/public/f/<%d-char token>/%s: 200, %s, %d bytes match, expires %v",
			len(tok[0]), tok[len(tok)-1], typ, len(body), res.Data["link_expires"]), nil
	})

	r.step("6 handoff, live frames, viewer input, done, resumed", func() (string, error) {
		return handoff(a, h, person, engine)
	})

	r.step("6b the tab: the document, a hold, the browser's screen opened by the person", func() (string, error) {
		return personScreen(a, h, person, worker.ID)
	})

	r.step("7 stop, profile saved, start, cookies kept", func() (string, error) {
		if _, err := a.navigate(fixture("/cookie?set=keep")); err != nil {
			return "", err
		}
		snap, err := a.snapshot()
		if err != nil {
			return "", err
		}
		if !strings.Contains(snap, "storage: keep=1") {
			return snap, fmt.Errorf("the cookie page did not set its storage")
		}
		stopped := time.Now()
		if _, err := a.call("browser_stop", nil); err != nil {
			return "", err
		}
		stopTook := time.Since(stopped)
		if err := waitWorkers(h, 0, 30*time.Second); err != nil {
			return "", err
		}
		_, took, err := a.start(false)
		if err != nil {
			return "", err
		}
		if _, err := a.navigate(fixture("/cookie")); err != nil {
			return "", err
		}
		snap, err = a.snapshot()
		if err != nil {
			return "", err
		}
		if !strings.Contains(snap, "server saw: keep=1") || !strings.Contains(snap, "storage: keep=1") {
			return snap, fmt.Errorf("the cookie or the storage did not survive the restart")
		}
		sites, err := a.call("browser_sites", nil)
		if err != nil {
			return "", err
		}
		if !strings.Contains(sites.Text, "example.net") {
			return sites.Text, fmt.Errorf("browser_sites lacks example.net")
		}
		return fmt.Sprintf("stop %.1fs (profile saved, worker gone), start %.1fs (profile in): cookie and "+
			"localStorage kept; browser_sites lists example.net", stopTook.Seconds(), took.Seconds()), nil
	})

	r.step("7b the hub releases the worker: its route would change", func() (string, error) {
		if _, err := a.navigate(fixture("/cookie?set=rel")); err != nil {
			return "", err
		}
		ws := h.Workers()
		if len(ws) != 1 {
			return "", fmt.Errorf("%d workers run, want 1", len(ws))
		}
		released := time.Now()
		status, err := h.Release(context.Background(), ws[0].ID, "route")
		if err != nil {
			return "", err
		}
		if status != http.StatusAccepted {
			return "", fmt.Errorf("release answered %d, want 202", status)
		}
		if err := waitWorkers(h, 0, 30*time.Second); err != nil {
			return "", err
		}
		gone := time.Since(released)
		st, err := a.call("browser_status", nil)
		if err != nil {
			return "", err
		}
		ended, _ := st.Data["ended"].(map[string]any)
		if st.Data["state"] != "stopped" || ended["reason"] != "route" ||
			!strings.Contains(st.Text, "sites would have seen another address") {
			return st.Text, fmt.Errorf("status after the release: %v %v", st.Data["state"], ended)
		}
		if _, _, err := a.start(false); err != nil {
			return "", err
		}
		if _, err := a.navigate(fixture("/cookie")); err != nil {
			return "", err
		}
		snap, err := a.snapshot()
		if err != nil {
			return "", err
		}
		if !strings.Contains(snap, "storage: keep=1 rel=1") {
			return snap, fmt.Errorf("the profile was not saved on the release")
		}
		return fmt.Sprintf("202; main saved and deleted the worker in %.1fs (forced removals: %d); status ended "+
			"route with its explanation; the next start has the storage set just before", gone.Seconds(),
			h.Stats().ForcedRemovals), nil
	})

	r.step("7c main restarts (SIGTERM) mid-session: the profile and «Сайты» survive", func() (string, error) {
		return restartMid(h, &a, person)
	})

	r.step("8 incognito leaves no trace", func() (string, error) {
		if _, err := a.call("browser_stop", nil); err != nil {
			return "", err
		}
		st, _, err := a.start(true)
		if err != nil {
			return "", err
		}
		if st.Data["incognito"] != true {
			return st.Text, fmt.Errorf("not incognito")
		}
		if _, err := a.navigate(fixture("/cookie?set=ghost")); err != nil {
			return "", err
		}
		snap, err := a.snapshot()
		if err != nil {
			return "", err
		}
		if !strings.Contains(snap, "server saw: none") || !strings.Contains(snap, "storage: ghost=1") {
			return snap, fmt.Errorf("the incognito profile was not clean")
		}
		if _, err := a.call("browser_stop", nil); err != nil {
			return "", err
		}
		if _, _, err := a.start(false); err != nil {
			return "", err
		}
		if _, err := a.navigate(fixture("/cookie")); err != nil {
			return "", err
		}
		snap, err = a.snapshot()
		if err != nil {
			return "", err
		}
		if !strings.Contains(snap, "server saw: keep=1") || !strings.Contains(snap, "storage: keep=1") ||
			strings.Contains(snap, "ghost") {
			return snap, fmt.Errorf("the incognito session left a trace, or the profile lost its own")
		}
		_, err = a.call("browser_stop", nil)
		return "incognito started clean (no keep cookie), set ghost; the next normal start has keep and no ghost", err
	})

	r.step("9 person_delete wipes", func() (string, error) {
		status, err := h.DeletePerson(context.Background(), account, person)
		if err != nil {
			return "", err
		}
		if status != http.StatusNoContent {
			return "", fmt.Errorf("DELETE /hub/v1/person answered %d", status)
		}
		got, _, _, err := httpGet(link)
		if err != nil {
			return "", err
		}
		if got != http.StatusNotFound {
			return "", fmt.Errorf("the share link answers %d after the delete", got)
		}
		files, err := a.call("browser_files", nil)
		if err != nil {
			return "", err
		}
		sites, err := a.call("browser_sites", nil)
		if err != nil {
			return "", err
		}
		if !strings.Contains(files.Text, "No downloaded files") || strings.Contains(sites.Text, "example.net") {
			return files.Text + " / " + sites.Text, fmt.Errorf("files or sites survived")
		}
		if _, _, err := a.start(false); err != nil {
			return "", err
		}
		if _, err := a.navigate(fixture("/cookie")); err != nil {
			return "", err
		}
		snap, err := a.snapshot()
		if err != nil {
			return "", err
		}
		if !strings.Contains(snap, "server saw: none") || !strings.Contains(snap, "storage: none") {
			return snap, fmt.Errorf("the profile survived the delete")
		}
		_, err = a.call("browser_stop", nil)
		return "204; the link 404; no files, no sites; the next start has a clean profile", err
	})

	r.step("10 nothing left running", func() (string, error) {
		if err := waitWorkers(h, 0, 30*time.Second); err != nil {
			return "", err
		}
		errs := strings.Count(h.Logs(context.Background(), h.MainName(), 2000), `"level":"ERROR"`)
		s := h.Stats()
		note := fmt.Sprintf("no worker container; hub: %d polls, requests %v, %d workers started, %d removed, %d live "+
			"sessions, %d frames relayed (%d dropped), %d inputs, %d alerts; main logged %d errors",
			s.Polls, s.Requests, s.WorkersStarted, s.WorkersRemoved, s.LiveCreated, s.FramesRelayed, s.FramesDropped,
			s.InputsRelayed, s.AlertsRead, errs)
		if errs > 0 {
			return note, fmt.Errorf("main logged errors")
		}
		return note, nil
	})
}

// pageOnlyFrame checks that the viewer's frames are the page and nothing of the browser's own window (I5: Camoufox's
// tabs and address bar showed): the frame is the size the meta announced, and its top band, where a tab strip and an
// address bar would be, is the fixture's own background (/live: #dde6f5 over the whole page, the note field at the
// top left).
func pageOnlyFrame(v *viewer) (string, error) {
	v.mu.Lock()
	w, h := v.metaW, v.metaH
	v.mu.Unlock()
	img, err := jpeg.Decode(bytes.NewReader(v.frame(-1)))
	if err != nil {
		return "", err
	}
	b := img.Bounds()
	if b.Dx() != w || b.Dy() != h {
		return "", fmt.Errorf("a frame of %dx%d, the meta said %dx%d", b.Dx(), b.Dy(), w, h)
	}
	off := 0
	for y := 0; y < max(4, h/30); y++ {
		for x := w * 2 / 5; x < w; x += 4 {
			r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			if d := absDiff(r>>8, 0xdd) + absDiff(g>>8, 0xe6) + absDiff(bl>>8, 0xf5); d > 40 {
				off++
			}
		}
	}
	if off > 0 {
		return "", fmt.Errorf("the frame's top band is not the page: %d pixels off its colour (the browser's window?)",
			off)
	}
	return fmt.Sprintf("frames %dx%d, the page only", w, h), nil
}

func absDiff(a uint32, b uint32) uint32 {
	if a > b {
		return a - b
	}
	return b - a
}

// handoff is step 6: browser_handoff, the alert with the live session, a viewer that gets frames and clicks and
// types into the page, the person's done, and the session resumed.
func handoff(a *assistant, h *fakehub.Hub, person, engine string) (string, error) {
	if _, err := a.navigate(fixture("/live")); err != nil {
		return "", err
	}
	res, err := a.call("browser_handoff", map[string]any{"reason": "e2e: tap the pad and type a note"})
	if err != nil {
		return "", err
	}
	if res.Data["state"] != "waiting_for_human" {
		return res.Text, fmt.Errorf("handoff state %v", res.Data["state"])
	}
	var session string
	deadline := time.Now().Add(20 * time.Second)
	for session == "" {
		for _, al := range h.AlertsOf(account, person) {
			if al.Live != nil {
				session = al.Live.Session
			}
		}
		if session == "" {
			if time.Now().After(deadline) {
				return "", fmt.Errorf("no alert with a live session")
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	if _, err := a.call("browser_snapshot", nil); err == nil {
		return "", fmt.Errorf("browser_snapshot answered during the hand-off")
	}
	v, err := dialViewer(h, person, session)
	if err != nil {
		return "", err
	}
	defer func() { _ = v.c.CloseNow() }()
	if err := v.waitFrames(1, 20*time.Second); err != nil { // a still page sends its first frame only
		return "", err
	}
	before := v.frameCount()
	first := saveShot(engine+"-live-1-before.jpg", v.frame(0))
	pageOnly, err := pageOnlyFrame(v)
	if err != nil {
		return pageOnly, err
	}
	if err := v.send(map[string]any{"t": "pointer", "phase": "down", "x": 0.5, "y": 0.6, "button": "left"}); err != nil {
		return "", err
	}
	if err := v.send(map[string]any{"t": "pointer", "phase": "up", "x": 0.5, "y": 0.6, "button": "left"}); err != nil {
		return "", err
	}
	time.Sleep(1500 * time.Millisecond)
	if err := v.send(map[string]any{"t": "text", "text": "hello"}); err != nil {
		return "", err
	}
	time.Sleep(2 * time.Second)
	after := saveShot(engine+"-live-2-after-input.jpg", v.frame(-1))
	framesDuring := v.frameCount() - before
	if framesDuring == 0 {
		return "", fmt.Errorf("no frame came after the person's input changed the page")
	}
	if err := v.send(map[string]any{"t": "done"}); err != nil {
		return "", err
	}
	select {
	case <-v.done:
	case <-time.After(15 * time.Second):
		return "", fmt.Errorf("the viewer was not closed after done")
	}
	v.mu.Lock()
	states, code, metas, total := append([]string(nil), v.states...), v.code, v.metas, len(v.frames)
	v.mu.Unlock()
	st, err := a.call("browser_status", nil)
	if err != nil {
		return "", err
	}
	ho, _ := st.Data["handoff"].(map[string]any)
	if ho["state"] != "resumed" {
		return st.Text, fmt.Errorf("handoff state after done: %v", ho["state"])
	}
	snap, err := a.snapshot()
	if err != nil {
		return "", err
	}
	if !strings.Contains(snap, "clicks 1 note hello") {
		return snap, fmt.Errorf("the viewer's click and text did not land")
	}
	note := fmt.Sprintf("alert opened live %s; viewer: %d meta, states %v, %d frames (%d while acting), close %d; "+
		"%s; the page shows \"clicks 1 note hello\"; status resumed", session, metas, states, total, framesDuring, code,
		pageOnly)
	if first != "" {
		note += "; frames saved as " + filepath.Base(first) + ", " + filepath.Base(after)
	}
	if code != 4000 {
		return note, fmt.Errorf("the viewer closed with %d, want 4000", code)
	}
	return note, nil
}

// personScreen is step 6b: the tab in Russian passes the contract's checks; a hold reaches the hub; the person opens
// the browser's screen from the tab (TabActionResult.live, no alert), the assistant's page tools wait while it is
// open, and go on after the person's Done.
func personScreen(a *assistant, h *fakehub.Hub, person, workerID string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status, body, err := h.Tab(ctx, account, person, "ru")
	if err != nil || status != http.StatusOK {
		return string(body), fmt.Errorf("tab: %d %w", status, err)
	}
	if err := tabwire.CheckDocument(body); err != nil {
		return string(body), fmt.Errorf("the tab: %w", err)
	}
	if !strings.Contains(string(body), `"title":"Браузер"`) || !strings.Contains(string(body), "Открыть экран браузера") {
		return string(body), errors.New("the tab is not in Russian")
	}
	if _, err := a.call("browser_hold", map[string]any{"minutes": 10}); err != nil {
		return "", err
	}
	deadline := time.Now().Add(10 * time.Second)
	for h.HoldOf(workerID).IsZero() {
		if time.Now().After(deadline) {
			return "", errors.New("the hold did not reach the hub")
		}
		time.Sleep(100 * time.Millisecond)
	}
	held := h.HoldOf(workerID)
	alerts := len(h.AlertsOf(account, person))
	status, body, err = h.TabAction(ctx, account, person, "ru", "session", "state", "open")
	var res tabwire.TabActionResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &res) != nil || res.Live == "" {
		return string(body), fmt.Errorf("open the screen: %d %w", status, err)
	}
	// The screen opens in watch (W0): the assistant works on while the person watches.
	if _, err := a.call("browser_snapshot", nil); err != nil {
		return "", fmt.Errorf("browser_snapshot while the person watches: %w", err)
	}
	v, err := dialViewer(h, person, res.Live)
	if err != nil {
		return "", err
	}
	defer func() { _ = v.c.CloseNow() }()
	if err := v.waitFrames(1, 20*time.Second); err != nil {
		return "", err
	}
	if err := v.waitState(1, "watching", 10*time.Second); err != nil {
		return "", err
	}
	if _, err := a.call("browser_snapshot", nil); err != nil {
		return "", fmt.Errorf("browser_snapshot while the person's viewer watches: %w", err)
	}
	// «Взять управление»: the page is the person's until their Done.
	if err := v.send(map[string]any{"t": "take"}); err != nil {
		return "", err
	}
	if err := v.waitState(2, "live", 10*time.Second); err != nil {
		return "", err
	}
	if _, err := a.call("browser_snapshot", nil); err == nil {
		return "", errors.New("browser_snapshot answered while the person has control")
	}
	if err := v.send(map[string]any{"t": "done"}); err != nil {
		return "", err
	}
	if err := v.waitState(3, "watching", 10*time.Second); err != nil {
		return "", err
	}
	select {
	case <-v.done:
		return "", errors.New("the viewer was closed after done: it stays in watch")
	default:
	}
	st, err := a.call("browser_status", nil)
	if err != nil {
		return "", err
	}
	if sc, _ := st.Data["screen"].(map[string]any); sc["state"] != "watching" {
		return st.Text, fmt.Errorf("the screen after done: %v", st.Data["screen"])
	}
	if _, err := a.snapshot(); err != nil {
		return "", fmt.Errorf("the page tools after done: %w", err)
	}
	if n := len(h.AlertsOf(account, person)); n != alerts {
		return "", fmt.Errorf("%d alerts for the person's own screen", n-alerts)
	}
	return fmt.Sprintf("the tab in Russian passes; hold until %s at the hub; screen %s opened from the tab in "+
		"watch, page tools went on, waited after take, back in watch after done, no alert",
		held.UTC().Format(time.RFC3339), res.Live), nil
}

// restartMid is step 7c (F2): main gets SIGTERM while the person's browser runs, as on a module update or a restart
// without the hub's release first. Main saves the profile within the stop grace and exits by itself; the next main
// on the same volume shows the same sites (browser_sites and the tab's «Сайты», never one the browser only opened),
// and the next browser has the cookies and the storage set before.
func restartMid(h *fakehub.Hub, a **assistant, person string) (string, error) {
	if _, err := (*a).navigate(fixture("/cookie?set=term")); err != nil {
		return "", err
	}
	// A site the browser opens that keeps no data never shows in «Сайты», running or after a save.
	other := fmt.Sprintf("http://%s:%d/live", fakehub.FixtureOtherHost, fakehub.FixturePort)
	if _, err := (*a).navigate(other); err != nil {
		return "", err
	}
	before, err := (*a).call("browser_sites", nil)
	if err != nil {
		return "", err
	}
	if !strings.Contains(before.Text, "example.net") || strings.Contains(before.Text, "example.org") {
		return before.Text, errors.New("browser_sites before the restart: want example.net (saved) and no example.org")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exit, err := h.RestartMain(ctx)
	if err != nil {
		*a = connect((*a).t, h, person) // the steps after this one talk to the main that runs now
		return "", err
	}
	if err := waitWorkers(h, 0, 30*time.Second); err != nil {
		return "", fmt.Errorf("main left its worker running: %w", err)
	}
	// A new MCP session: the old one belonged to the process that exited.
	*a = connect((*a).t, h, person)
	st, err := (*a).call("browser_status", nil)
	if err != nil {
		return "", err
	}
	if st.Data["state"] != "stopped" {
		return st.Text, fmt.Errorf("state after the restart: %v", st.Data["state"])
	}
	after, err := (*a).call("browser_sites", nil)
	if err != nil {
		return "", err
	}
	if !strings.Contains(after.Text, "example.net") || strings.Contains(after.Text, "example.org") {
		return after.Text, errors.New("browser_sites after the restart: want example.net and no example.org")
	}
	status, body, err := h.Tab(ctx, account, person, "ru")
	if err != nil || status != http.StatusOK {
		return string(body), fmt.Errorf("tab: %d %w", status, err)
	}
	var doc tabwire.TabDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return string(body), err
	}
	listed := false
	for _, s := range doc.Sections {
		for _, row := range s.Rows {
			listed = listed || s.ID == "sites" && row.Title == "example.net"
			if s.ID == "sites" && row.Title == "example.org" {
				return string(body), errors.New("the tab's «Сайты» lists example.org, a site that keeps no data")
			}
		}
	}
	if !listed {
		return string(body), errors.New("the tab's «Сайты» lost example.net in the restart")
	}
	if _, _, err := (*a).start(false); err != nil {
		return "", err
	}
	if err := waitWorkers(h, 1, 10*time.Second); err != nil { // the next main's own, nothing left of the last
		return "", err
	}
	if _, err := (*a).navigate(fixture("/cookie")); err != nil {
		return "", err
	}
	snap, err := (*a).snapshot()
	if err != nil {
		return "", err
	}
	if !strings.Contains(snap, "server saw: keep=1") || !strings.Contains(snap, "term=1") ||
		!strings.Contains(snap, "storage: keep=1 rel=1 term=1") {
		return snap, errors.New("the cookies or the storage did not survive main's restart")
	}
	return fmt.Sprintf("SIGTERM: main saved and exited in %.1fs (exit 0, within the 30 s grace), its worker gone; the "+
		"next main lists example.net in browser_sites and «Сайты», and not example.org (opened, no data); the next browser has the cookies keep, term and "+
		"the storage keep, rel, term", exit.Seconds()), nil
}

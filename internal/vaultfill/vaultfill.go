// Package vaultfill runs vault's fill engine (github.com/devXpro/vault/fill) in a person's browser: a fill.Driver over
// the worker's engine.* operations (worker/browser_worker/engine_ops.py), and what the module adds around the engine:
// the fill's window in the worker (page dialogs answered as Paseo answers them while it runs a command, so that no
// page function waits behind one), the check that the bound tab is still the active one, and the hand-over of the
// values to the worker's guards (engine.protect) once the engine is done.
//
// It keeps no state between calls. The caller (session.Manager) holds the person's session alone for the whole of a
// Fill or a Precheck, so that nothing else (an assistant's tool, the person's input) acts in the browser meanwhile,
// and uses none of the worker's page events of a Fill (their URLs may hold a value until engine.protect).
//
// What never leaves this package: a login or a password (only engine.protect carries them, in a secret frame), a page
// function's text (it holds the upload's one-time key) and anything a page function, a snapshot or a tab list
// returned. Nothing here logs.
package vaultfill

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/devXpro/vault/fill"

	"github.com/devXpro/browser/internal/origin"
	"github.com/devXpro/browser/internal/worker"
)

// Caller is the worker's connection (*worker.Conn).
type Caller interface {
	Call(ctx context.Context, op string, args any, timeout time.Duration) (json.RawMessage, error)
	CallSecret(ctx context.Context, op string, args []worker.Field, timeout time.Duration) (json.RawMessage, error)
}

// Tab is one of the session's tabs as engine.tabs lists it: its id (stable for the tab's life, fill.TabSyntax), its
// top document's URL as the page has it (it may hold a value a page put there: never show or log it) and whether it
// is the active tab.
type Tab struct {
	ID     string `json:"browserId"`
	URL    string `json:"url"`
	Active bool   `json:"isActive"`
}

// errAnswer is an answer of the worker that does not have its op's form.
var errAnswer = errors.New("vaultfill: the worker's answer has not the op's form")

// Tabs lists the session's tabs.
func Tabs(ctx context.Context, c Caller) ([]Tab, error) {
	raw, err := c.Call(ctx, worker.OpEngineTabs, map[string]any{}, 0)
	if err != nil {
		return nil, err
	}
	var lt struct {
		Tabs []Tab `json:"tabs"`
	}
	if json.Unmarshal(raw, &lt) != nil {
		return nil, errAnswer
	}
	return lt.Tabs, nil
}

// Request is one fill: the bound tab, the record's origins (from the opened bundle) and login page, the mode (from
// the phone-signed context) and the values, which stay the caller's (it wipes them after Fill returns).
type Request struct {
	Tab      string // the tab the target names (Tab.ID)
	Origins  []string
	URL      string
	Mode     string // fill.ModeLogin or fill.ModeSignup
	Login    []byte
	Password []byte
	Deadline time.Time
}

// Info is what the caller learns of a fill or a pre-check besides its outcome: the bound tab's origin ("" when it
// is on none of the request's), and whether the fill's window began (it then answered every dialog open in the
// browser, which no longer waits for the assistant).
type Info struct {
	Origin string
	Began  bool
}

// afterFill bounds each call after the engine is done (protect, end): they run even when the fill's deadline passed.
const afterFill = 3 * time.Second

// Fill runs the engine on the bound tab: a login in a tab of its own next to it, handed over after a login that went
// on (fill.Result.Tab); a sign-up in the bound tab itself (THREATS 4.20). The bound tab must still be the active one.
// Whatever the outcome, the values then go to the worker's guards (masked in every later answer and event of the
// browser, a password kept a password field), and the tab the person and the assistant go on in becomes the active
// one.
func Fill(ctx context.Context, c Caller, e *fill.Engine, req Request) (fill.Result, Info) {
	var info Info
	if _, err := c.Call(ctx, worker.OpEngineBegin, map[string]any{}, 0); err != nil {
		return failed(err, "begin"), info
	}
	info.Began = true
	active := req.Tab
	defer func() { end(ctx, c, active) }()
	t, res, ok := bound(ctx, c, req.Tab)
	if !ok {
		return res, info
	}
	if info.Origin = originOf(t, req.Origins); info.Origin == "" {
		// Not on the record's site: as the engine would end, before any value exists in the browser.
		return fill.Result{Outcome: fill.WrongSite, Detail: "tab_origin"}, info
	}
	res = e.Fill(ctx, NewDriver(c), fill.Request{Tab: req.Tab, Origins: req.Origins, URL: req.URL, Mode: req.Mode,
		Fields: fill.Fields{Login: req.Login, Password: req.Password}, Deadline: req.Deadline})
	// The values may have reached a page whatever the outcome: the worker masks them from now on. The tab they went
	// into is the handed-over one, or a sign-up's; a login's own tab that was closed leaves none (masked all the same).
	into := ""
	switch {
	case res.Tab != "":
		into, active = res.Tab, res.Tab
	case req.Mode == fill.ModeSignup:
		into = req.Tab
	}
	login := req.Login
	if req.Mode == fill.ModeSignup {
		login = nil // a sign-up's login is the assistant's own: not masked from it
	}
	protect(ctx, c, into, info.Origin, login, req.Password)
	return res, info
}

// Precheck is a sign-up's look at the bound tab before the receiver publishes its key (no value exists yet): the
// engine's Precheck, in the fill's window, while the tab is still the active one.
func Precheck(ctx context.Context, c Caller, e *fill.Engine, tab string, origins []string, login string) (
	fill.PrecheckResult, Info) {
	var info Info
	if _, err := c.Call(ctx, worker.OpEngineBegin, map[string]any{}, 0); err != nil {
		r := failed(err, "begin")
		return fill.PrecheckResult{Outcome: r.Outcome, Detail: r.Detail}, info
	}
	info.Began = true
	defer end(ctx, c, tab)
	t, res, ok := bound(ctx, c, tab)
	if !ok {
		return fill.PrecheckResult{Outcome: res.Outcome, Detail: res.Detail}, info
	}
	info.Origin = originOf(t, origins)
	return e.Precheck(ctx, NewDriver(c), fill.PrecheckRequest{Tab: tab, Origins: origins, Login: login}), info
}

// bound finds the bound tab among the session's tabs: it must be there and be the active one (the tab the
// assistant works in), as browser_login found it.
func bound(ctx context.Context, c Caller, id string) (Tab, fill.Result, bool) {
	tabs, err := Tabs(ctx, c)
	if err != nil {
		return Tab{}, failed(err, "list_tabs"), false
	}
	for _, t := range tabs {
		if t.ID == id && fill.TabSyntax.MatchString(id) {
			if !t.Active {
				break
			}
			return t, fill.Result{}, true
		}
	}
	return Tab{}, fill.Result{Outcome: fill.TargetGone, Detail: "tab_changed"}, false
}

// originOf is the tab's origin when it is one of origins, else "".
func originOf(t Tab, origins []string) string {
	if o := origin.Of(t.URL); o != "" && origin.Exact(o, origins) {
		return o
	}
	return ""
}

// protect hands the values to the worker's guards (engine.protect, a secret frame zeroed once sent): into is the tab
// they went into ("" for none left open). A failure is no outcome: the fill is over either way.
func protect(ctx context.Context, c Caller, into, site string, login, password []byte) {
	if len(password) == 0 || site == "" {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), afterFill)
	defer cancel()
	args := []worker.Field{{Name: "browserId", Value: []byte(into)}, {Name: "origin", Value: []byte(site)},
		{Name: "password", Value: password}}
	if len(login) > 0 {
		args = append(args, worker.Field{Name: "login", Value: login})
	}
	_, _ = c.CallSecret(cctx, worker.OpEngineProtect, args, afterFill)
}

// end closes the fill's window and makes tab the active one when it is still open.
func end(ctx context.Context, c Caller, tab string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), afterFill)
	defer cancel()
	_, _ = c.Call(cctx, worker.OpEngineEnd, map[string]any{"browserId": tab}, afterFill)
}

// failed is the outcome of a call of the module's own that failed before the engine ran.
func failed(err error, step string) fill.Result {
	switch kindOf(err) {
	case fill.KindGone:
		return fill.Result{Outcome: fill.TargetGone, Detail: step}
	case "":
		return fill.Result{Outcome: fill.Timeout, Detail: step}
	}
	return fill.Result{Outcome: fill.BackendUnavailable, Detail: "worker"}
}

// kindOf is the engine's kind of an error of the worker, "" for the context's.
func kindOf(err error) fill.ErrorKind {
	var fe *fill.Error
	if errors.As(driverError(err), &fe) {
		return fe.Kind
	}
	return ""
}

// Driver is fill.Driver over the worker's engine.* operations, for one fill of one session (the worker's tabs are
// that session's only). Its errors are *fill.Error values or the context's; nothing of an argument or an answer is
// kept or logged.
type Driver struct {
	c Caller
}

var _ fill.Driver = (*Driver)(nil)

// NewDriver is a driver over the worker's connection c.
func NewDriver(c Caller) *Driver { return &Driver{c: c} }

// call runs an engine op and maps its error to the engine's kinds.
func (d *Driver) call(ctx context.Context, op string, args map[string]any) (json.RawMessage, error) {
	raw, err := d.c.Call(ctx, op, args, 0)
	return raw, driverError(err)
}

// driverError maps an error of the worker to the engine's kinds (Paseo's codes, which the worker's engine ops answer,
// and the worker's own). The context's errors pass as they are.
func driverError(err error) error {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	var we *worker.Error
	if !errors.As(err, &we) {
		// No answer (worker.ErrTimeout), the connection gone (worker.ErrClosed): the browser does not answer.
		return &fill.Error{Kind: fill.KindUnavailable, Detail: "worker"}
	}
	switch we.Code {
	case "browser_tab_not_found", "browser_tab_closed", "no_browser", "crashed", "busy":
		// The tab is gone, or the browser with it (stopped, crashed, or being saved for a stop).
		return &fill.Error{Kind: fill.KindGone}
	case "browser_stale_ref":
		return &fill.Error{Kind: fill.KindStale}
	case "browser_timeout", "timeout":
		return &fill.Error{Kind: fill.KindUnavailable}
	}
	return &fill.Error{Kind: fill.KindFailed}
}

// Tabs lists the session's tabs.
func (d *Driver) Tabs(ctx context.Context) ([]fill.Tab, error) {
	tabs, err := Tabs(ctx, d.c)
	if errors.Is(err, errAnswer) {
		return nil, &fill.Error{Kind: fill.KindUnavailable}
	}
	if err != nil {
		return nil, driverError(err)
	}
	out := make([]fill.Tab, 0, len(tabs))
	for _, t := range tabs {
		out = append(out, fill.Tab{ID: t.ID, URL: t.URL})
	}
	return out, nil
}

// NewTab opens a tab in the session's browser context; it becomes the active one.
func (d *Driver) NewTab(ctx context.Context, url string) (string, error) {
	raw, err := d.call(ctx, worker.OpEngineNewTab, map[string]any{"url": url})
	if err != nil {
		return "", err
	}
	var nt struct {
		BrowserID string `json:"browserId"`
	}
	if json.Unmarshal(raw, &nt) != nil || nt.BrowserID == "" {
		return "", &fill.Error{Kind: fill.KindUnavailable}
	}
	return nt.BrowserID, nil
}

// CloseTab closes a tab; one the worker no longer knows is closed already.
func (d *Driver) CloseTab(ctx context.Context, tab string) error {
	_, err := d.c.Call(ctx, worker.OpEngineCloseTab, map[string]any{"browserId": tab}, 0)
	var we *worker.Error
	if errors.As(err, &we) && (we.Code == "browser_tab_not_found" || we.Code == "browser_tab_closed") {
		return nil
	}
	return driverError(err)
}

// Evaluate runs a page function in the tab's top document, in the page's own world, and returns its resultJson.
func (d *Driver) Evaluate(ctx context.Context, tab, fn, ref string) (json.RawMessage, error) {
	args := map[string]any{"browserId": tab, "function": fn}
	if ref != "" {
		args["ref"] = ref
	}
	raw, err := d.call(ctx, worker.OpEngineEvaluate, args)
	if err != nil {
		return nil, err
	}
	var ev struct {
		ResultJSON *string `json:"resultJson"`
	}
	if json.Unmarshal(raw, &ev) != nil || ev.ResultJSON == nil {
		return nil, &fill.Error{Kind: fill.KindFailed}
	}
	return json.RawMessage(*ev.ResultJSON), nil
}

// Reload reloads the tab.
func (d *Driver) Reload(ctx context.Context, tab string) error {
	_, err := d.call(ctx, worker.OpEngineReload, map[string]any{"browserId": tab})
	return err
}

// Snapshot is the tab's snapshot in Paseo's format.
func (d *Driver) Snapshot(ctx context.Context, tab string) (fill.Snapshot, error) {
	raw, err := d.call(ctx, worker.OpEngineSnapshot, map[string]any{"browserId": tab})
	if err != nil {
		return fill.Snapshot{}, err
	}
	var s struct {
		URL      string `json:"url"`
		Snapshot string `json:"snapshot"`
	}
	if json.Unmarshal(raw, &s) != nil {
		return fill.Snapshot{}, &fill.Error{Kind: fill.KindFailed}
	}
	return fill.Snapshot{URL: s.URL, Text: s.Snapshot}, nil
}

// Upload puts data, as one file named name, into the file input ref names: the bytes go in the call (the engine's
// ciphertext), so nothing is kept to release.
func (d *Driver) Upload(ctx context.Context, tab, ref, name string, data []byte) error {
	_, err := d.call(ctx, worker.OpEngineUpload, map[string]any{"browserId": tab, "ref": ref,
		"files": []map[string]string{{"name": name, "data": base64.StdEncoding.EncodeToString(data),
			"mime": "application/json"}}})
	return err
}

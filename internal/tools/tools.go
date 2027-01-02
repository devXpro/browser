package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/browser/internal/receiver"
	"github.com/devXpro/browser/internal/session"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/untrusted"
	"github.com/devXpro/browser/internal/worker"
)

// Service is what the tools act on.
type Service struct {
	Sessions *session.Manager
	Vault    *receiver.Manager
	Store    *store.Store
	// Issuer is the hub's public URL: share links are <Issuer>/api/<Module>/public/f/<token>/<name>.
	Issuer  string
	Module  string
	Version string
	Log     *slog.Logger
	Now     func() time.Time
	// HubReady, when set, says whether the hub polls the module's requests channel: without it no browser can
	// start, and browser_start answers at once instead of waiting for the channel's 60 s.
	HubReady func() bool
	// Self are main's own host name and addresses (SelfHosts): the browser does not open them.
	Self []string
	// Cap shortens CallCap in tests; zero takes CallCap.
	Cap time.Duration
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

// Handler is the MCP door, stateless: a tool runs with the context of its own request, so its caller is that
// request's identity, and nothing is kept per MCP session (every state is the person's).
func (s *Service) Handler() *mcp.StreamableHTTPHandler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.Server() },
		&mcp.StreamableHTTPOptions{Stateless: true})
}

// caller is the verified identity of a tool call.
func caller(ctx context.Context) (session.Caller, bool) {
	c, ok := contract.ClaimsFromContext(ctx)
	if !ok || c.Account == "" || c.Subject == "" {
		return session.Caller{}, false
	}
	return session.Caller{P: store.Person{Acc: c.Account, ID: c.Subject}, Client: c.Client}, true
}

// answer is a tool's result as it is built: the text the assistant reads, the data, pictures, and the wrapper of
// this one result.
type answer struct {
	w      *untrusted.Wrapper
	text   strings.Builder
	data   map[string]any
	extras []mcp.Content
	noData bool // the text alone (a snapshot: the data would repeat it)
}

func newAnswer() *answer { return &answer{w: untrusted.New(), data: map[string]any{}} }

// page wraps page-derived text.
func (a *answer) page(s string) string { return a.w.Wrap(s) }

// title, url and dialog wrap a page's title, address and dialog text, clipped to their caps (SR1 M2).
func (a *answer) title(s string) string  { return a.w.Wrap(untrusted.Title(s)) }
func (a *answer) url(s string) string    { return a.w.Wrap(untrusted.URL(s)) }
func (a *answer) dialog(s string) string { return a.w.Wrap(untrusted.Dialog(s)) }

func (a *answer) say(format string, args ...any) { fmt.Fprintf(&a.text, format, args...) }

func (a *answer) result() *mcp.CallToolResult {
	content := []mcp.Content{&mcp.TextContent{Text: strings.TrimSpace(a.text.String())}}
	content = append(content, a.extras...)
	r := &mcp.CallToolResult{Content: content}
	if !a.noData {
		r.StructuredContent = a.data
	}
	return r
}

// toolError is a refusal in words the assistant can pass on.
type toolError struct {
	code string
	text string
}

func (e *toolError) Error() string { return e.text }

func refuse(code, text string) error { return &toolError{code: code, text: text} }

// run is every tool: the caller, the work, and the error mapping. It never puts an argument's value into a log.
func (s *Service) run(ctx context.Context, name string, fn func(c session.Caller, a *answer) error) (*mcp.CallToolResult,
	any, error) {
	c, ok := caller(ctx)
	if !ok {
		return nil, nil, errors.New("no verified caller")
	}
	_ = s.Store.Confirm(c.P) // a call in the person's name: their links keep working (SR1 L12)
	a := newAnswer()
	err := fn(c, a)
	if err == nil {
		return a.result(), nil, nil
	}
	code, text := s.words(name, a, err)
	if code == "internal" && ctx.Err() == nil {
		s.log().Error("a tool failed", "tool", name, "error", err.Error())
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}},
		StructuredContent: map[string]string{"error": code, "message": text}}, nil, nil
}

// words is the code and the sentence of an error. A worker's own message may hold page text: it is wrapped.
func (s *Service) words(tool string, a *answer, err error) (string, string) {
	var te *toolError
	var inv *invalidError
	var we *worker.Error
	var un *session.UnavailableError
	switch {
	case errors.As(err, &te):
		return te.code, te.text
	case errors.As(err, &inv):
		return "invalid", inv.Error()
	case errors.Is(err, session.ErrNotRunning):
		return "not_running", "Your browser is not running. Start it with browser_start."
	case errors.Is(err, session.ErrStarting):
		return "starting", "Your browser is still starting. Call browser_status in a few seconds."
	case errors.Is(err, session.ErrStopping):
		return "stopping", "Your browser is stopping. Start it again with browser_start in a moment."
	case errors.Is(err, session.ErrShuttingDown):
		return "restarting", "The browser module is restarting (an update or a restart of the Family Hub). Start " +
			"the browser again with browser_start in a minute."
	case errors.Is(err, session.ErrReconnecting):
		return "reconnecting", "The browser's link dropped for a moment and is coming back. Try again in a few seconds."
	case errors.Is(err, session.ErrFilling):
		return "vault_filling", "A Vault login or sign-up is being filled in on this page right now. Try again when " +
			"vault_wait has its outcome."
	case errors.Is(err, session.ErrHoldLimit):
		return "hold_limit", "Your browser was held for 2 hours in all, the most a session may be: it now stops " +
			"after 5 minutes without a call. Stop it and start it again to hold it longer."
	case errors.Is(err, session.ErrHandedOver):
		return "waiting_for_human", "The person is acting on the browser's screen (a hand-off, or the screen they " +
			"opened): nothing reads or uses the page meanwhile. Wait until browser_status says resumed, the person " +
			"is watching again, or the screen closed, then look at the page and go on."
	case errors.Is(err, session.ErrNoAccess):
		return "no_access", "You may not use the browser: the family's owner did not switch it on for you."
	case errors.As(err, &un):
		return "unavailable", "The Family Hub cannot start a browser now (" + un.Reason + "). Try again later."
	case errors.Is(err, worker.ErrTimeout):
		return "timeout", "The browser did not answer in time. Look at the page with browser_snapshot and try again."
	case errors.Is(err, worker.ErrClosed):
		return "crashed", "The browser went away. Your last saved profile is kept: start it again with browser_start."
	case errors.Is(err, worker.ErrStream):
		return "failed", "The browser's data did not arrive whole. Try again."
	case errors.As(err, &we) && we.Code == "busy":
		// A save, a close or a site clear preempted the op (the worker's lifecycle goes first).
		return "busy", "The browser is saving or closing: try again in a moment."
	case errors.As(err, &we) && we.Code == "too_large" && tool == "browser_tab_open":
		return "too_many_tabs", "The browser has the most tabs it keeps open (20): close one with browser_tab_close " +
			"first."
	case errors.As(err, &we) && we.Code == "too_large":
		return "too_large", "The answer is too large to send. Ask for less: a smaller max_chars or interactive_only " +
			"for a snapshot, or browser_find for one thing on the page."
	case errors.As(err, &we):
		text := "The browser could not do it (" + safeCode(we.Code) + ")."
		if we.Message != "" {
			text += " It said: " + a.page(we.Message)
		}
		return "browser_" + safeCode(we.Code), text
	case errors.Is(err, store.ErrNotFound):
		return "file_unknown", "No such file. Call browser_files to see your files."
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "timeout", "The call took too long. Try again."
	}
	return "internal", "Something went wrong in the Family Hub. Try again."
}

// safeCode keeps a worker's error code to [a-z0-9_], at most 32 characters.
func safeCode(c string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(c) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 32 {
			break
		}
	}
	if b.Len() == 0 {
		return "error"
	}
	return b.String()
}

// Server is the MCP server with every tool of Defs.
func (s *Service) Server() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "browser", Version: s.Version},
		&mcp.ServerOptions{Instructions: Instructions})
	for _, d := range Defs {
		s.add(srv, d)
	}
	return srv
}

// annotations are a tool's hints. destructiveHint and openWorldHint are false on every tool, and said outright: left
// out they mean true (the MCP defaults), and Claude may then ask before a tool the person set to "Always allow". The
// owner's choice is that no browser tool asks. By the letter of the spec a browser does reach an open world: what
// guards against a page's text is its untrusted markers and the tools' own rules, not this hint.
func annotations(d Def) *mcp.ToolAnnotations {
	no := false
	return &mcp.ToolAnnotations{ReadOnlyHint: d.Access == Read, DestructiveHint: &no, OpenWorldHint: &no}
}

func tool(d Def) *mcp.Tool {
	return &mcp.Tool{Name: d.Name, Title: d.Title, Description: d.Describe + note, Annotations: annotations(d)}
}

// add registers one tool with its handler.
func (s *Service) add(srv *mcp.Server, d Def) {
	t := tool(d)
	switch d.Name {
	case "browser_status":
		addTool(srv, t, s, d.Name, s.status)
	case "browser_snapshot":
		addTool(srv, t, s, d.Name, s.snapshot)
	case "browser_screenshot":
		addTool(srv, t, s, d.Name, s.screenshot)
	case "browser_tabs":
		addTool(srv, t, s, d.Name, s.tabs)
	case "browser_find":
		addTool(srv, t, s, d.Name, s.find)
	case "browser_wait":
		addTool(srv, t, s, d.Name, s.wait)
	case "browser_files":
		addTool(srv, t, s, d.Name, s.files)
	case "browser_file_read":
		addTool(srv, t, s, d.Name, s.fileRead)
	case "browser_sites":
		addTool(srv, t, s, d.Name, s.sites)
	case "browser_start":
		addTool(srv, t, s, d.Name, s.start)
	case "browser_stop":
		addTool(srv, t, s, d.Name, s.stop)
	case "browser_hold":
		addTool(srv, t, s, d.Name, s.hold)
	case "browser_navigate":
		addTool(srv, t, s, d.Name, s.navigate)
	case "browser_back":
		addTool(srv, t, s, d.Name, s.simple(worker.OpBack))
	case "browser_forward":
		addTool(srv, t, s, d.Name, s.simple(worker.OpForward))
	case "browser_reload":
		addTool(srv, t, s, d.Name, s.simple(worker.OpReload))
	case "browser_click":
		addTool(srv, t, s, d.Name, s.click)
	case "browser_hover":
		addTool(srv, t, s, d.Name, s.hover)
	case "browser_drag":
		addTool(srv, t, s, d.Name, s.drag)
	case "browser_type":
		addTool(srv, t, s, d.Name, s.typeText)
	case "browser_fill":
		addTool(srv, t, s, d.Name, s.fill)
	case "browser_select":
		addTool(srv, t, s, d.Name, s.selectOptions)
	case "browser_press":
		addTool(srv, t, s, d.Name, s.press)
	case "browser_scroll":
		addTool(srv, t, s, d.Name, s.scroll)
	case "browser_dialog":
		addTool(srv, t, s, d.Name, s.dialog)
	case "browser_tab_open":
		addTool(srv, t, s, d.Name, s.tabOpen)
	case "browser_tab_select":
		addTool(srv, t, s, d.Name, s.tabIndexed(worker.OpTabsSelect))
	case "browser_tab_close":
		addTool(srv, t, s, d.Name, s.tabIndexed(worker.OpTabsClose))
	case "browser_login":
		addTool(srv, t, s, d.Name, s.login)
	case "browser_handoff":
		addTool(srv, t, s, d.Name, s.handoff)
	case "browser_upload":
		addTool(srv, t, s, d.Name, s.upload)
	case "browser_file_publish":
		addTool(srv, t, s, d.Name, s.publish)
	case "browser_file_unpublish":
		addTool(srv, t, s, d.Name, s.unpublish)
	case "browser_file_delete":
		addTool(srv, t, s, d.Name, s.deleteFile)
	case "browser_site_clear":
		addTool(srv, t, s, d.Name, s.siteClear)
	case "browser_profile_reset":
		addTool(srv, t, s, d.Name, s.profileReset)
	default:
		panic("tools: no handler for " + d.Name)
	}
}

// handler is a tool's work for one caller with its typed input.
type handler[In any] func(ctx context.Context, c session.Caller, a *answer, in In) error

func addTool[In any](srv *mcp.Server, t *mcp.Tool, s *Service, name string, h handler[In]) {
	mcp.AddTool(srv, t, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		ctx, cancel := context.WithTimeout(ctx, s.callCap())
		defer cancel()
		return s.run(ctx, name, func(c session.Caller, a *answer) error { return h(ctx, c, a, in) })
	})
}

// CallCap is the longest a tool call takes: the hub gives up on a module's answer whose headers have not started
// within 90 s, so every call answers well before (a stop that is still saving goes on by itself).
const CallCap = 75 * time.Second

func (s *Service) callCap() time.Duration {
	if s.Cap > 0 {
		return s.Cap
	}
	return CallCap
}

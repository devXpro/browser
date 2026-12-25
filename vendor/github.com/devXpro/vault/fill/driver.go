package fill

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
)

// Driver is the browser under a fill: the seven operations the engine needs, for one caller (an agent, a browser
// session) in one browser context. A fill gets its own Driver value or shares one that is safe for that; the engine
// calls it from one goroutine. Every operation takes a tab by its id (TabSyntax); the driver MUST answer only for tabs
// of the caller's own browser context (see the package documentation for the whole contract).
//
// Errors are *Error values (by Kind) or the context's error; any other error counts as KindUnavailable.
type Driver interface {
	// Tabs lists the caller's tabs: their ids and the URLs of their top documents, as the caller itself would see them.
	Tabs(ctx context.Context) ([]Tab, error)
	// NewTab opens a new tab at url in the caller's browser context (a new top-level browsing context no page of the
	// caller holds a reference to) and returns its id. It returns once the tab exists, not when its page has loaded.
	NewTab(ctx context.Context, url string) (string, error)
	// CloseTab closes a tab. A tab that is already gone is no error.
	CloseTab(ctx context.Context, tab string) error
	// Evaluate runs fn, the text of a JavaScript function expression, in the main world of the tab's top document, with
	// the element ref names (a ref of the tab's latest Snapshot) as its one argument, or with none when ref is "". It
	// awaits a promise the function returns and gives back the result as JSON.
	Evaluate(ctx context.Context, tab, fn, ref string) (json.RawMessage, error)
	// Reload reloads the tab's top document.
	Reload(ctx context.Context, tab string) error
	// Snapshot is the tab's accessibility snapshot in Paseo's text format (see Snapshot) and its top document's URL.
	Snapshot(ctx context.Context, tab string) (Snapshot, error)
	// Upload puts data, as one file named name, into the file input ref names, as a person picking that file would:
	// the input's files change and the page gets its input and change events. The driver decides how the bytes reach
	// the input; it never keeps them longer than the page needs them (Releaser) and never logs them.
	Upload(ctx context.Context, tab, ref, name string, data []byte) error
}

// Releaser is an optional Driver interface for a driver that keeps an upload's bytes somewhere outside the page until
// the browser has read them (the Paseo driver: a file in the agent's workspace, which the browser reads lazily). The
// engine calls Release after every Upload, once the page has read the bytes or the engine stopped waiting for that
// (Timings.UploadWait), whatever came of the Upload; the driver then deletes what it kept. A driver that hands the
// bytes to the browser in the call needs none.
type Releaser interface {
	Release()
}

// Tab is one of the caller's tabs.
type Tab struct {
	ID  string // TabSyntax
	URL string // its top document's URL
}

// Snapshot is a tab's accessibility snapshot. Text is in Paseo's text format: one line per node, an element line
// being `- <role> "<name>" [<attributes> ref=<ref>]` (the name JSON-quoted, optional; ref ^@?[A-Za-z0-9_-]{1,32}$),
// indented by depth. The engine reads only element lines with a ref: the text boxes (role "textbox"), whose refs it
// passes to arm.js, and the file input arm.js adds first in the body (off-screen, with a box), found by its name, its
// aria-label. Page text MUST NOT be able to pose as an element line (Paseo quotes it as `- text: "..."`).
type Snapshot struct {
	URL  string // the top document's URL
	Text string
}

// TabSyntax is the syntax of a tab id (and of Result.Tab, which a receiver reports).
var TabSyntax = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,96}$`)

// ErrorKind is the class of a Driver error; the engine decides by it alone.
type ErrorKind string

// Kinds of Driver errors.
const (
	// KindUnavailable: the browser did not answer, or gave no usable answer (the default for an error that is not an
	// *Error).
	KindUnavailable ErrorKind = "unavailable"
	// KindGone: the tab (or the caller) is gone, or the driver may not reach it.
	KindGone ErrorKind = "gone"
	// KindStale: the ref names no element of the tab's page any more.
	KindStale ErrorKind = "stale"
	// KindRefused: the driver's access to the browser was refused. The driver MUST then fail every later operation of
	// the fill the same way, without reaching the browser. A fill whose values never reached a page ends
	// backend_unavailable with the error's Detail.
	KindRefused ErrorKind = "refused"
	// KindFailed: the operation ran and failed (a function that threw, a navigation in between, an answer the driver
	// could not read).
	KindFailed ErrorKind = "failed"
)

// Error is a Driver error. Its text never holds page text, a URL or a value.
type Error struct {
	Kind ErrorKind
	// Detail is a short code (^[a-z_]{1,32}$) that becomes the detail of a backend_unavailable outcome caused by a
	// KindUnavailable or KindRefused error, in place of the failed step (e.g. "paseo_auth"); "" for the step.
	Detail string
	// Unsent: nothing of the operation reached the browser (an Upload whose bytes never left the driver).
	Unsent bool
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return "fill: browser " + string(e.Kind) + " (" + e.Detail + ")"
	}
	return "fill: browser " + string(e.Kind)
}

// kindDeadline is the kind of the context's error: the fill's deadline passed.
const kindDeadline ErrorKind = "deadline"

// kindOf is the kind of a Driver error.
func kindOf(err error) ErrorKind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return kindDeadline
	}
	return KindUnavailable
}

// detailOf is the Detail of a Driver error, "" when it has none or not the form of a code.
func detailOf(err error) string {
	var e *Error
	if errors.As(err, &e) && detailCode.MatchString(e.Detail) {
		return e.Detail
	}
	return ""
}

// unsent tells a Driver error after which nothing of the operation reached the browser.
func unsent(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Unsent
}

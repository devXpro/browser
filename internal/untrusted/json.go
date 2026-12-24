package untrusted

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
)

// Ref is the form of an element ref a worker's snapshot gives: e12, or f2e12 inside a frame. A "ref" of another form
// came from the page's own text.
var Ref = regexp.MustCompile(`^(?:f\d{1,4})?e\d{1,9}$`)

var (
	shortID = regexp.MustCompile(`^[a-z]{1,2}\d{1,9}$`) // a worker's ids: d1, e12
	number  = regexp.MustCompile(`^\d{1,6}$`)
	frame   = regexp.MustCompile(`^f\d{1,4}$`)
	mime    = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]{0,39}/[a-z0-9][a-z0-9.+-]{0,59}$`)
)

func oneOf(words ...string) func(string) bool {
	return func(s string) bool { return slices.Contains(words, s) }
}

// Structural are the keys of a worker's results whose string values main or the worker make, not the page (element
// refs, ids, states), each with the strict form such a value has. The key alone is never trusted: a value under one
// of them that has another form came from the page after all, and is wrapped like every other string.
var Structural = map[string]func(string) bool{
	"ref":    Ref.MatchString,
	"id":     shortID.MatchString,
	"index":  number.MatchString,
	"frame":  frame.MatchString,
	"mime":   mime.MatchString,
	"state":  oneOf("in_progress", "done", "finished", "completed", "failed", "cancelled", "interrupted"),
	"kind":   oneOf("download", "dialog", "popup", "tab", "frame"),
	"type":   oneOf("alert", "confirm", "prompt", "beforeunload"),
	"button": oneOf("left", "right", "middle"),
}

// WrapJSON decodes a worker's JSON result and wraps every string value at any depth, unless its key is one of keep
// (Structural when keep is nil) and the value has that key's form; strings inside an array are checked against the
// key of the array. Numbers keep their text. It never fails on a JSON value: a result that is not JSON comes back as
// one wrapped string.
func (w *Wrapper) WrapJSON(raw []byte, keep map[string]func(string) bool) any {
	if keep == nil {
		keep = Structural
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return w.Wrap(string(raw))
	}
	return w.walk(v, keep, nil)
}

func (w *Wrapper) walk(v any, keep map[string]func(string) bool, form func(string) bool) any {
	switch x := v.(type) {
	case string:
		if form != nil && form(x) {
			return x
		}
		return w.Wrap(x)
	case map[string]any:
		for k, val := range x {
			x[k] = w.walk(val, keep, keep[k])
		}
		return x
	case []any:
		for i, val := range x {
			x[i] = w.walk(val, keep, form)
		}
		return x
	default:
		return x
	}
}

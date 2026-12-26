package fill

import (
	"bytes"
	_ "embed" // the page functions
	"encoding/json"
	"regexp"
	"strings"
)

var (
	//go:embed js/arm.js
	armJS string
	//go:embed js/read.js
	readJS string
	//go:embed js/probe.js
	probeJS string
	//go:embed js/clear.js
	clearJS string
	//go:embed js/open.js
	openJS string
	//go:embed js/words.json
	wordsJSON []byte
)

// words are the shared word lists (js/words.json): regex sources the page functions compile with the flags "iu",
// passed as w in the CFG of open.js and arm.js. Read once; they marshal back to the same JSON object.
var words = mustWords(wordsJSON)

// wordKeys are the lists open.js, arm.js and a sign-up's probe.js read (the next eight arm.js's sign-up rule, which a
// login's check of the form runs too; a sign-up's probe.js reads some of them and logout, EF2 and EF3).
var wordKeys = []string{"triggerText", "triggerAttr", "stop", "loginField", "searchField",
	"signup", "signupPath", "signupStop", "currentPassword", "changePassword", "mailField", "userField", "forgotPassword",
	"logout"}

// mustWords reads the embedded word lists: a JSON object of strings with every list of wordKeys non-empty.
func mustWords(data []byte) map[string]string {
	var w map[string]string
	if err := json.Unmarshal(data, &w); err != nil {
		panic("fill: js/words.json: " + err.Error())
	}
	for _, k := range wordKeys {
		if w[k] == "" {
			panic("fill: js/words.json: no " + k)
		}
	}
	return w
}

// cfgSlot is where a page function's constants go.
const cfgSlot = "__VAULTD_CFG__"

// detailCode is the syntax of a detail code (the receiver API's, wire.DetailCode).
var detailCode = regexp.MustCompile(`^[a-z_]{1,32}$`)

// lineRe is an element line of a snapshot with a ref: role, JSON name (optional), ref.
var lineRe = regexp.MustCompile(`^\s*- ([a-z]+)(?: ("(?:[^"\\]|\\.)*"))? \[(?:[^\]]* )?ref=(@?[A-Za-z0-9_-]{1,32})\]$`)

// snapLine is one element line of a snapshot: `- <role> "<name>" [<attrs> ref=<ref>]`. Text lines (`- text: "..."`)
// never match, so page text cannot pose as an element.
type snapLine struct {
	role, name, ref string
}

func parseLines(snap string) []snapLine {
	var out []snapLine
	for line := range strings.SplitSeq(snap, "\n") {
		m := lineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		var name string
		if m[2] != "" && json.Unmarshal([]byte(m[2]), &name) != nil {
			continue
		}
		out = append(out, snapLine{role: m[1], name: name, ref: m[3]})
	}
	return out
}

// textboxRefs are the refs of the snapshot's text boxes, in order.
func textboxRefs(snap string) []string {
	var out []string
	for _, l := range parseLines(snap) {
		if l.role == "textbox" {
			out = append(out, l.ref)
		}
	}
	return out
}

// labelRef is the ref of the last element named exactly label.
func labelRef(snap, label string) string {
	ref := ""
	for _, l := range parseLines(snap) {
		if l.name == label {
			ref = l.ref
		}
	}
	return ref
}

// holds tells whether u contains v: as is, or after percent-decoding u, once with '+' read as a space (form and
// url.QueryEscape encoding) and once without (url.PathEscape, encodeURIComponent). An empty v is never held. The
// decoded copies are overwritten before it returns.
func holds(u string, v []byte) bool {
	if len(v) == 0 {
		return false
	}
	if bytes.Contains([]byte(u), v) { // the URL is copied, never the value
		return true
	}
	for _, plus := range []bool{true, false} {
		d := unescape(u, plus)
		found := bytes.Contains(d, v)
		clear(d)
		if found {
			return true
		}
	}
	return false
}

// unescape percent-decodes s leniently (a '%' not followed by two hex digits stays as it is); plus reads '+' as a
// space.
func unescape(s string, plus bool) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			out = append(out, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
		case c == '+' && plus:
			out = append(out, ' ')
		default:
			out = append(out, c)
		}
	}
	return out
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

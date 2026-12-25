package workertest

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// Page is the fake worker's browser for vault's fill engine (the engine.* ops): a site whose tabs each show a
// one-step form, a login form or (Signup) a sign-up form, which takes whatever the fill sends. It answers the
// engine's page functions as the real ones would there (told apart by their constants): open.js "ready"; arm.js
// armed with a password field (its drop input then in the snapshot); the upload decrypted as arm.js decrypts it and
// the form sent; the probe: the form gone after the send, or back asking for the password (Reject); clear.js done.
type Page struct {
	mu     sync.Mutex
	tabs   []*fakeTab
	active string
	next   int
	cfg    map[string]any // the armed round's constants
	slot   string         // the round's result slot

	// Signup: the tab shows a sign-up form (arm.js answers in sign-up mode).
	Signup bool
	// Reject: a sent form comes back asking for the password (a wrong password).
	Reject bool
	// Challenge: after the send the page asks nothing but shows a challenge ("verify you are human").
	Challenge bool
	// Check is arm.js's answer in check mode (a sign-up's pre-check).
	Check map[string]any
	// Sent are the login and the password of every form the page sent, as arm.js decrypted them.
	Sent [][2]string
	// Protected are engine.protect's arguments, Began and Ended the fill windows, EndActive the tabs end named.
	Protected []map[string]any
	Began     int
	Ended     int
	EndActive []string
}

type fakeTab struct {
	id, url string
	sent    bool
}

// FirstTab is the id of the tab a fake browser starts with.
const FirstTab = "1700000000000-000000000001"

func newPage() *Page {
	p := &Page{Check: map[string]any{"a": "ok", "r": map[string]any{"min": 0, "max": 0, "pattern": "", "rules": ""}}}
	p.tabs = []*fakeTab{{id: FirstTab, url: "https://example.com/"}}
	p.active = FirstTab
	p.next = 1
	return p
}

// Navigate puts the active tab at url, with its form not sent.
func (p *Page) Navigate(url string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t := p.tab(p.active); t != nil {
		t.url, t.sent = url, false
	}
}

// Active is the active tab's id and URL.
func (p *Page) Active() (string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t := p.tab(p.active); t != nil {
		return t.id, t.url
	}
	return "", ""
}

// Tabs are the open tabs' ids, in order.
func (p *Page) Tabs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, t := range p.tabs {
		out = append(out, t.id)
	}
	return out
}

// Values is everything the page got: the forms' values, for leak checks.
func (p *Page) Values() [][2]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][2]string(nil), p.Sent...)
}

func (p *Page) tab(id string) *fakeTab {
	for _, t := range p.tabs {
		if t.id == id {
			return t
		}
	}
	return nil
}

func gone(id string) Reply {
	return Reply{Code: "browser_tab_not_found", Msg: "No browser tab found for ID: " + id}
}

// engine answers one engine op.
func (p *Page) engine(r Req) Reply {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, _ := r.Args["browserId"].(string)
	t := p.tab(id)
	switch r.Op {
	case "engine.begin":
		p.Began++
		return Reply{Result: map[string]any{"command": "begin", "answered": 0}}
	case "engine.end":
		p.Ended++
		p.EndActive = append(p.EndActive, id)
		if t != nil {
			p.active = id
		}
		return Reply{Result: map[string]any{"command": "end", "active": t != nil}}
	case "engine.protect":
		args := map[string]any{}
		for k, v := range r.Args {
			args[k] = v
		}
		p.Protected = append(p.Protected, args)
		return Reply{Result: map[string]any{"command": "protect", "protected": 1, "guarded": t != nil}}
	case "engine.tabs":
		var tabs []map[string]any
		for _, t := range p.tabs {
			tabs = append(tabs, map[string]any{"browserId": t.id, "url": t.url, "title": "Log in",
				"isActive": t.id == p.active})
		}
		return Reply{Result: map[string]any{"command": "list_tabs", "tabs": tabs}}
	case "engine.new_tab":
		url, _ := r.Args["url"].(string)
		p.next++
		nt := &fakeTab{id: fmt.Sprintf("1700000000000-%012x", p.next), url: url}
		p.tabs = append(p.tabs, nt)
		p.active = nt.id
		return Reply{Result: map[string]any{"command": "new_tab", "browserId": nt.id, "url": url}}
	}
	if t == nil {
		return gone(id)
	}
	switch r.Op {
	case "engine.close_tab":
		for i, x := range p.tabs {
			if x == t {
				p.tabs = append(p.tabs[:i], p.tabs[i+1:]...)
				break
			}
		}
		if p.active == id && len(p.tabs) > 0 {
			p.active = p.tabs[len(p.tabs)-1].id
		}
		return Reply{Result: map[string]any{"command": "close_tab", "browserId": id}}
	case "engine.reload":
		return Reply{Result: map[string]any{"command": "reload", "browserId": id}}
	case "engine.snapshot":
		text := "- document \"Log in\""
		if p.cfg != nil && p.slot == "armed" {
			text += "\n  - textbox " + jsonText(p.cfg["l"]) + " [ref=@e9]"
		}
		if !t.sent || p.Reject {
			text += "\n  - textbox \"E-mail\" [ref=@e1]\n  - textbox \"Password\" [ref=@e2]"
		}
		return Reply{Result: map[string]any{"command": "snapshot", "browserId": id, "url": t.url, "title": "Log in",
			"format": "aria-yaml", "snapshot": text, "truncated": false}}
	case "engine.evaluate":
		fn, _ := r.Args["function"].(string)
		ans := p.evaluate(t, fn)
		b, _ := json.Marshal(ans)
		return Reply{Result: map[string]any{"command": "evaluate", "browserId": id, "resultJson": string(b),
			"truncated": false}}
	case "engine.upload":
		return p.upload(t, r)
	}
	return Reply{Code: "unknown_op", Msg: "unknown op"}
}

// evaluate answers a page function, told apart by its constants.
func (p *Page) evaluate(t *fakeTab, fn string) any {
	cfg := cfgOf(fn)
	has := func(k string) bool { _, ok := cfg[k]; return ok }
	switch {
	case has("c"): // open.js
		return "ready"
	case has("x"): // arm.js, a sign-up's pre-check
		return p.Check
	case has("k"): // arm.js
		p.cfg, p.slot = cfg, "armed"
		if cfg["v"] == "signup" {
			if !p.Signup {
				return map[string]any{"a": "no_signup_form", "d": "login_form"}
			}
			return map[string]any{"a": "armed_signup", "d": ""}
		}
		if p.Signup {
			return "signup"
		}
		return "armed_password"
	case has("peek"): // read.js
		return map[string]any{"s": p.slot, "d": ""}
	case has("o") && has("m"): // probe.js
		asked := !t.sent || p.Reject
		return map[string]any{"o": true, "pw": asked, "rs": true, "mv": t.sent && !p.Reject, "kept": false,
			"cap": t.sent && p.Challenge}
	case has("m"): // clear.js
		return 1
	}
	return nil
}

// upload decrypts the drop file as arm.js does and sends the form.
func (p *Page) upload(t *fakeTab, r Req) Reply {
	ref, _ := r.Args["ref"].(string)
	if p.cfg == nil || p.slot != "armed" || ref != "@e9" {
		return Reply{Code: "browser_stale_ref", Msg: "Browser element reference is stale."}
	}
	files, _ := r.Args["files"].([]any)
	if len(files) != 1 {
		return Reply{Code: "bad_request", Msg: "one file"}
	}
	f, _ := files[0].(map[string]any)
	data, _ := f["data"].(string)
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return Reply{Code: "bad_request", Msg: "base64"}
	}
	u, pw, err := openDrop(p.cfg, raw)
	if err != nil {
		p.slot = "error"
		return Reply{Result: map[string]any{"command": "upload"}}
	}
	p.Sent = append(p.Sent, [2]string{u, pw})
	p.slot, t.sent = "submitted", true
	return Reply{Result: map[string]any{"command": "upload", "browserId": t.id, "ref": ref}}
}

// cfgOf decodes the constants of a page function's text.
func cfgOf(fn string) map[string]any {
	i := strings.Index(fn, "const CFG = ")
	if i < 0 {
		return nil
	}
	var cfg map[string]any
	_ = json.NewDecoder(strings.NewReader(fn[i+len("const CFG = "):])).Decode(&cfg)
	return cfg
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// openDrop decrypts an upload as arm.js does: {"iv","ct"}, AES-256-GCM under the round's key, of {"u","p"}.
func openDrop(cfg map[string]any, data []byte) (login, password string, err error) {
	var file struct{ IV, CT string }
	if err := json.Unmarshal(data, &file); err != nil {
		return "", "", err
	}
	k, _ := cfg["k"].(string)
	key, err := base64.StdEncoding.DecodeString(k)
	if err != nil {
		return "", "", err
	}
	iv, err := base64.StdEncoding.DecodeString(file.IV)
	if err != nil {
		return "", "", err
	}
	ct, err := base64.StdEncoding.DecodeString(file.CT)
	if err != nil {
		return "", "", err
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return "", "", err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return "", "", err
	}
	plain, err := gcm.Open(nil, iv, ct, nil)
	if err != nil {
		return "", "", err
	}
	var v struct{ U, P string }
	if err := json.Unmarshal(plain, &v); err != nil {
		return "", "", err
	}
	u, _ := base64.StdEncoding.DecodeString(v.U)
	pw, _ := base64.StdEncoding.DecodeString(v.P)
	return string(u), string(pw), nil
}

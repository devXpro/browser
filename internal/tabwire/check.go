package tabwire

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/devXpro/family-hub/pkg/contract"
)

// Symbols are the icons v1.18.0 adds to contract.TabIcons (UI0 §1.7).
var Symbols = map[string]bool{
	"globe": true, "screen": true, "power": true, "moon": true, "download": true, "share": true, "copy": true,
	"file": true, "file-pdf": true, "file-image": true, "file-archive": true, "file-sheet": true, "file-doc": true,
	"file-text": true, "file-audio": true, "file-video": true,
}

// CheckDocument checks a tab document as a v1.18.0 hub does, as far as this module can without it: the vendored
// v1.16.0 parser checks every rule it knows (with the new symbols standing in for one it knows), and the rules of the
// new fields are checked here. Tests use it; hubctl against a v1.18.0 hub is the full check.
func CheckDocument(raw []byte) error {
	if _, err := contract.ParseTabDocument(oldSymbols(raw)); err != nil {
		return err
	}
	var doc TabDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if a := doc.Attention; a != nil {
		if err := text("attention.title", a.Title, 1, contract.TabMaxText); err != nil {
			return err
		}
		if err := text("attention.subtitle", a.Subtitle, 0, contract.TabMaxSubtitle); err != nil {
			return err
		}
		if a.Tone != "" && a.Tone != contract.ToneWarning && a.Tone != contract.ToneDanger {
			return fmt.Errorf("attention.tone %q", a.Tone)
		}
		if a.Action.Style == contract.ActionDestructive {
			return errors.New("attention.action is destructive")
		}
		if err := action("attention.action", a.Action); err != nil {
			return err
		}
		for _, d := range doc.Actions {
			if d.ID == a.Action.ID {
				return errors.New("attention.action repeats a document action")
			}
		}
	}
	for _, a := range doc.Actions {
		if err := action("action", a); err != nil {
			return err
		}
	}
	for _, s := range doc.Sections {
		if err := text("search", s.Search, 0, TabMaxSearch); err != nil {
			return err
		}
		if s.Phone != nil {
			if err := text("phone.footer", s.Phone.Footer, 0, contract.TabMaxFooter); err != nil {
				return err
			}
		}
		for _, r := range s.Rows {
			for _, a := range r.Actions {
				if err := action(s.ID+"/"+r.ID, a); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// CheckPage checks a row's page as CheckDocument checks a document.
func CheckPage(raw []byte) error {
	if _, err := contract.ParseTabPage(oldSymbols(raw)); err != nil {
		return err
	}
	var page TabPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return err
	}
	for _, a := range page.Actions {
		if err := action("page action", a); err != nil {
			return err
		}
	}
	for _, b := range page.Blocks {
		switch b.Type {
		case BlockQR:
			if len(b.Text) < 1 || len(b.Text) > TabMaxQRText || !utf8.ValidString(b.Text) {
				return errors.New("qr.text")
			}
			if err := text("qr.caption", b.Caption, 0, TabMaxCaption); err != nil {
				return err
			}
		case BlockSteps:
			if err := steps(b.Steps); err != nil {
				return err
			}
			if b.Phone != nil && b.Phone.Steps != nil {
				if err := steps(b.Phone.Steps); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func steps(list []string) error {
	if len(list) < 1 || len(list) > TabMaxSteps {
		return fmt.Errorf("%d steps", len(list))
	}
	for _, s := range list {
		if err := text("step", s, 1, TabMaxStep); err != nil {
			return err
		}
	}
	return nil
}

func text(what, s string, low, high int) error {
	if n := utf8.RuneCountInString(s); n < low || n > high || !utf8.ValidString(s) {
		return fmt.Errorf("%s: %d characters, want %d..%d", what, n, low, high)
	}
	return nil
}

// action checks the kinds of v1.18.0: at most one of form, copy, url and live; none of them with a confirmation.
func action(where string, a TabAction) error {
	kinds := 0
	for _, k := range []string{a.Form, a.Copy, a.URL, a.Live} {
		if k != "" {
			kinds++
		}
	}
	switch {
	case kinds > 1:
		return fmt.Errorf("%s: %s has more than one kind", where, a.ID)
	case a.Confirm != "" && (a.Copy != "" || a.URL != "" || a.Live != ""):
		return fmt.Errorf("%s: %s confirms a copy, url or live action", where, a.ID)
	case a.Live != "" && !LivePattern.MatchString(a.Live):
		return fmt.Errorf("%s: live %q", where, a.Live)
	case a.Copy != "" && utf8.RuneCountInString(a.Copy) > TabMaxCopy:
		return fmt.Errorf("%s: copy too long", where)
	}
	if a.URL != "" {
		u, err := url.Parse(a.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(a.URL) > contract.TabMaxURLBytes {
			return fmt.Errorf("%s: url %q", where, a.URL)
		}
	}
	return nil
}

// oldSymbols is raw with every v1.18.0 symbol replaced by one v1.16.0 knows ("doc").
func oldSymbols(raw []byte) []byte {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				if s, ok := val.(string); ok && (k == "symbol" || k == "icon") && Symbols[s] {
					t[k] = "doc"
					continue
				}
				walk(val)
			}
		case []any:
			for _, val := range t {
				walk(val)
			}
		}
	}
	walk(v)
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return []byte(strings.TrimSpace(string(out)))
}

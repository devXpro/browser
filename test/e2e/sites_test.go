//go:build e2e

package e2e

import (
	"flag"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/browser/internal/sitecheck"
)

// TestSites is the no-login smoke on real, strongly protected sites: one visit per site (its steps in one go, no
// retries, no solvers; a challenge only gets time to clear by itself), through the same tools an assistant has. The
// workers leave through the machine's own line. It records ok, challenge, block or unclear per step and keeps
// screenshots in -shots (outside the repo: they show real pages).

var only = flag.String("sites", "", "visit only these sites (comma-separated ids, e.g. allegro); none: all")

type siteStep struct {
	op     string // goto, consent, search, product
	url    string
	text   string
	expect string // a regexp the page must show (lower case)
}

type site struct {
	id, vendor string
	steps      []siteStep
}

var realSites = []site{
	{id: "allegro", vendor: "DataDome", steps: []siteStep{
		{op: "goto", url: "https://allegro.pl/", expect: "allegro"},
		{op: "consent"},
		{op: "search", text: "lego technic", url: "https://allegro.pl/listing?string=lego%20technic", expect: "lego"},
		{op: "product", expect: "zł|pln"},
	}},
	{id: "xkom", vendor: "Cloudflare", steps: []siteStep{
		{op: "goto", url: "https://www.x-kom.pl/", expect: "x-kom"},
		{op: "consent"},
		{op: "goto", url: "https://www.x-kom.pl/szukaj?q=klawiatura", expect: "klawiatur"},
	}},
	{id: "etsy", vendor: "DataDome", steps: []siteStep{
		{op: "goto", url: "https://www.etsy.com/", expect: "etsy"},
		{op: "consent"},
		{op: "goto", url: "https://www.etsy.com/search?q=wooden%20toy", expect: "wooden"},
	}},
	{id: "fiverr", vendor: "PerimeterX/HUMAN", steps: []siteStep{
		{op: "goto", url: "https://www.fiverr.com/", expect: "fiverr"},
		{op: "consent"},
		{op: "goto", url: "https://www.fiverr.com/search/gigs?query=logo%20design", expect: "logo"},
	}},
}

type visitStep struct {
	op, outcome, title, url, shot string
	signals                       []string
}

func (a *assistant) look(engine, siteID string, n int, op, expect string) (visitStep, error) {
	time.Sleep(4 * time.Second) // let the page settle
	snap, err := a.snapshot()
	if err != nil {
		return visitStep{op: op, outcome: "err"}, err
	}
	out, sig := sitecheck.Verdict(snap, expect)
	if out == sitecheck.Challenge {
		time.Sleep(8 * time.Second) // an interstitial may clear by itself; nothing is clicked or solved
		if again, err := a.snapshot(); err == nil {
			snap = again
			out, sig = sitecheck.Verdict(snap, expect)
		}
	}
	st := visitStep{op: op, outcome: out, signals: sig}
	st.title, st.url = sitecheck.TitleURL(snap)
	// The snapshot is kept with the screenshot, so a verdict can be checked by hand without visiting again. A page
	// that shows an IP address (block pages print the visitor's, which is the family's own line) keeps no
	// screenshot, and its snapshot keeps the address withheld.
	kept, hadIP := sitecheck.WithholdIPs(snap)
	saveShot(fmt.Sprintf("%s-%s-%d-%s.txt", engine, siteID, n, op), []byte(kept))
	if hadIP {
		st.signals = append(st.signals, "screenshot withheld: the page shows an IP address")
		return st, nil
	}
	if shot, err := a.call("browser_screenshot", nil); err == nil && len(shot.Images) > 0 {
		st.shot = saveShot(fmt.Sprintf("%s-%s-%d-%s.jpg", engine, siteID, n, op), shot.Images[0])
	}
	return st, nil
}

// visit runs a site's steps until one is not ok.
func (a *assistant) visit(engine string, s site) []visitStep {
	var out []visitStep
	for i, sp := range s.steps {
		var err error
		switch sp.op {
		case "goto":
			_, err = a.navigate(sp.url)
		case "consent":
			st := visitStep{op: "consent", outcome: "done"}
			if err := a.consent(); err != nil {
				st.outcome, st.signals = "skipped", []string{err.Error()}
			}
			out = append(out, st)
			continue
		case "search":
			err = a.search(sp)
		case "product":
			err = a.product()
		}
		if err != nil {
			out = append(out, visitStep{op: sp.op, outcome: "err", signals: []string{err.Error()}})
			return out
		}
		st, err := a.look(engine, s.id, i, sp.op, sp.expect)
		if err != nil {
			st.signals = append(st.signals, err.Error())
		}
		out = append(out, st)
		if st.outcome != sitecheck.OK {
			return out
		}
	}
	return out
}

// consent answers a cookie banner if one is a click away: the necessary-only choice first, else accept.
func (a *assistant) consent() error {
	time.Sleep(3 * time.Second)
	snap, err := a.snapshot()
	if err != nil {
		return err
	}
	if ref := sitecheck.ConsentRef(snap); ref != "" {
		_, err = a.call("browser_click", map[string]any{"ref": ref})
	}
	return err
}

// search types into the page's search field and submits; without a field it opens the search address.
func (a *assistant) search(sp siteStep) error {
	snap, err := a.snapshot()
	if err != nil {
		return err
	}
	if ref := sitecheck.SearchRef(snap); ref != "" {
		_, err := a.call("browser_type", map[string]any{"ref": ref, "text": sp.text, "submit": true})
		return err
	}
	_, err = a.navigate(sp.url)
	return err
}

// product opens the first offer of the listing, from the page's interactive elements over its whole length
// (sitecheck.OfferLink).
func (a *assistant) product() error {
	r, err := a.call("browser_snapshot", map[string]any{"interactive_only": true, "max_chars": 100000})
	if err != nil {
		return err
	}
	url := sitecheck.OfferLink(r.Text)
	if url == "" {
		return fmt.Errorf("no offer link in the listing")
	}
	_, err = a.navigate(url)
	return err
}

func TestSites(t *testing.T) {
	h := startStack(t, true)
	a := connect(t, h, "p-e2e-sites")
	engine := engineOf(*image)
	if _, took, err := a.start(false); err != nil {
		t.Fatalf("browser_start: %v", err)
	} else {
		t.Logf("browser running after %.1fs", took.Seconds())
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nreal sites on %s, %s\n| site (vendor) | verdict | steps |\n|---|---|---|\n", *image,
		time.Now().Format(time.RFC3339))
	for _, s := range realSites {
		if *only != "" && !slices.Contains(strings.Split(*only, ","), s.id) {
			continue
		}
		steps := a.visit(engine, s)
		final := "ok"
		var parts []string
		for _, st := range steps {
			if st.outcome != "ok" && st.outcome != "done" {
				final = st.outcome
			}
			p := st.op + ": " + st.outcome
			if len(st.signals) > 0 {
				p += " (" + strings.Join(st.signals, ", ") + ")"
			}
			if st.title != "" {
				p += fmt.Sprintf(" %q", truncate(st.title, 60))
			}
			parts = append(parts, p)
		}
		if len(steps) < len(s.steps) && final == "ok" {
			final = "unclear"
		}
		t.Logf("%s: %s: %s", s.id, final, strings.Join(parts, "; "))
		fmt.Fprintf(&b, "| %s (%s) | %s | %s |\n", s.id, s.vendor, final, strings.ReplaceAll(strings.Join(parts, "; "),
			"|", "/"))
	}
	if _, err := a.call("browser_stop", nil); err != nil {
		t.Errorf("browser_stop: %v", err)
	}
	t.Log(b.String())
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

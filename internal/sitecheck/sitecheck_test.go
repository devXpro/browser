package sitecheck_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/devXpro/browser/internal/sitecheck"
)

// page is a browser_snapshot answer as test/e2e reads it (markers taken out).
func page(title, addr, tree string) string {
	return "Page " + title + " at " + addr + ". Element refs like [ref=e12] are what the input tools take.\n" + tree
}

func TestOfferLink(t *testing.T) {
	organic := "- link \"LEGO Technic 42161\" [ref=e70] [cursor=pointer]\n" +
		"  - /url: https://allegro.pl/produkt/lego-technic-42161-1a2b?offerId=1\n"
	ad := "- link \"Sponsorowane\" [ref=e40]\n  - /url: https://allegro.pl/events/clicks?type=OFFER&" +
		"redirect=https%3A%2F%2Fallegro.pl%2Foferta%2F18090741212%3Fbi_s%3Dads&sig=x\n"
	for _, c := range []struct{ snap, want string }{
		{organic, "https://allegro.pl/produkt/lego-technic-42161-1a2b?offerId=1"},
		{ad + organic, "https://allegro.pl/produkt/lego-technic-42161-1a2b?offerId=1"},
		{ad, "https://allegro.pl/oferta/18090741212?bi_s=ads"},
		{"- link \"Oferta\" [ref=e9]\n  - /url: /oferta/123\n", "https://allegro.pl/oferta/123"},
		{"- link \"Strona główna\" [ref=e1]\n  - /url: /\n", ""},
	} {
		if got := sitecheck.OfferLink(c.snap); got != c.want {
			t.Errorf("OfferLink: %q, want %q", got, c.want)
		}
	}
}

func TestVerdict(t *testing.T) {
	long := strings.Repeat("- link \"Klocki LEGO Technic\" [ref=e5]\n", 20)
	for _, c := range []struct {
		name, snap, expect, want, signal string
	}{
		{"the site's own page", page("Lego Technic - Allegro", "https://allegro.pl/listing", long), "lego", sitecheck.OK, ""},
		{"without the expected text", page("Allegro", "https://allegro.pl/", long), "rower", sitecheck.Unclear,
			"expect-missing"},
		{"DataDome's block page", page("allegro.pl", "https://allegro.pl/", "- iframe [ref=e2]:\n"+
			"  - paragraph [ref=f1e9]: Zostałeś zablokowany.\n"), "allegro", sitecheck.Block, "forbidden"},
		{"a captcha frame on an empty page", page("allegro.pl", "https://allegro.pl/", "- iframe [ref=e2]\n"),
			"allegro", sitecheck.Challenge, "iframe-only-page"},
		{"a Cloudflare interstitial", page("Just a moment...", "https://www.example.net/", "- text: Checking your "+
			"browser before accessing"), "", sitecheck.Challenge, "challenge-title"},
		{"an empty page", page("x", "https://www.example.net/", ""), "", sitecheck.Unclear, "empty-page"},
	} {
		got, sig := sitecheck.Verdict(c.snap, c.expect)
		if got != c.want || c.signal != "" && !slices.Contains(sig, c.signal) {
			t.Errorf("%s: %s %v, want %s with %s", c.name, got, sig, c.want, c.signal)
		}
	}
}

func TestRefsAndTitle(t *testing.T) {
	banner := "- button \"Akceptuję wszystkie\" [ref=e7]\n- button \"Odrzucam\" [ref=e8]\n" +
		"- button \"Tylko niezbędne\" [ref=f1e3] [cursor=pointer]\n"
	if got := sitecheck.ConsentRef(banner); got != "f1e3" {
		t.Errorf("ConsentRef: %q, want the necessary-only choice", got)
	}
	if got := sitecheck.ConsentRef("- button \"Accept all\" [ref=e4]\n"); got != "e4" {
		t.Errorf("ConsentRef: %q, want accept when nothing else is offered", got)
	}
	if got := sitecheck.SearchRef("- combobox \"czego szukasz?\" [ref=e12]\n"); got != "e12" {
		t.Errorf("SearchRef: %q", got)
	}
	if got := sitecheck.SearchRef("- textbox \"E-mail\" [ref=e3]\n"); got != "" {
		t.Errorf("SearchRef took a field that is no search: %q", got)
	}
	title, addr := sitecheck.TitleURL(page("Fiverr | Find talent", "https://www.fiverr.com/", "- link \"x\" [ref=e1]"))
	if title != "Fiverr | Find talent" || addr != "https://www.fiverr.com/" {
		t.Errorf("TitleURL: %q %q", title, addr)
	}
	text, had := sitecheck.WithholdIPs("- listitem: w tej samej sieci (IP 192.0.2.17) operuje robot")
	if !had || strings.Contains(text, "192.0.2.17") || !strings.Contains(text, "<ip withheld>") {
		t.Errorf("WithholdIPs: %q %v", text, had)
	}
	if _, had := sitecheck.WithholdIPs("- text: LEGO Technic 42161"); had {
		t.Error("WithholdIPs found an address where none is")
	}
}

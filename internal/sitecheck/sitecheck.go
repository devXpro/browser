// Package sitecheck reads a real site's page from the text an assistant gets from browser_snapshot, for the
// module's real-site smoke (test tooling: test/e2e and any other e2e run reuse it; the module's binary never imports
// it). It tells a site's own page from a challenge or a block (after the bake-off's classify_page), finds the
// element refs of a cookie banner's choice and of a search field, the first offer of an Allegro listing, and keeps IP
// addresses out of what is saved. Nothing here clicks, solves or retries anything.
package sitecheck

import (
	"net/url"
	"regexp"
	"strings"
)

// Outcomes of Verdict.
const (
	OK        = "ok"        // the site's own page, with the expected text
	Challenge = "challenge" // a captcha, a slider or an interstitial
	Block     = "block"     // a block page
	Unclear   = "unclear"   // empty, or without the expected text: judge it by its screenshot
)

type signal struct {
	re   *regexp.Regexp
	name string
}

var (
	challengeText = []signal{
		{regexp.MustCompile(`press\s*(&|and)\s*hold|naciśnij i przytrzymaj`), "px-press-hold"},
		{regexp.MustCompile(`verify (that )?you are (a )?human|verify you are not a robot|confirm you are (a )?human`), "verify-human"},
		{regexp.MustCompile(`checking (if the site connection is secure|your browser)`), "cf-interstitial"},
		{regexp.MustCompile(`sprawdzamy, czy jeste[śs] cz[łl]owiekiem|potwierd[źz], [żz]e jeste[śs] cz[łl]owiekiem|weryfikacja bezpiecze`), "cf-interstitial-pl"},
		{regexp.MustCompile(`enable javascript and cookies to continue`), "cf-js"},
		{regexp.MustCompile(`unusual traffic from your computer|nietypowy ruch`), "google-sorry"},
		{regexp.MustCompile(`please complete the security check|complete the captcha|solve the captcha`), "captcha-generic"},
		{regexp.MustCompile(`slide to complete the puzzle|slide right to|drag the slider|ułóż puzzle|ułożyć puzzle`), "slider-captcha"},
		{regexp.MustCompile(`pardon our interruption|your request has been blocked by|bot detected|unusual activity`), "bot-wall"},
		{regexp.MustCompile(`we need to make sure you.re not a robot|are you a robot|jeste[śs] robotem|nie jeste[śs] robotem|nie jesteś botem`), "robot-check"},
		{regexp.MustCompile(`captcha-delivery\.com|datadome`), "datadome"},
		{regexp.MustCompile(`px-captcha|human challenge`), "px-captcha"},
		{regexp.MustCompile(`hcaptcha|recaptcha|turnstile`), "captcha-widget"},
	}
	blockText = []signal{
		{regexp.MustCompile(`access denied`), "access-denied"},
		{regexp.MustCompile(`you have been blocked|sorry, you have been blocked`), "cf-blocked"},
		{regexp.MustCompile(`request unsuccessful\.? incapsula|incapsula incident id`), "imperva-block"},
		{regexp.MustCompile(`error 10(20|15|10|06|05)`), "cf-error"},
		{regexp.MustCompile(`403 forbidden|zablokowano|zosta[łl]e[śs] zablokowany|brak dost[ęe]pu`), "forbidden"},
		{regexp.MustCompile(`reference #\d+\.\w+`), "akamai-ref"},
	}
	challengeTitles = regexp.MustCompile(`^(just a moment|attention required|verification|are you a robot|robot check|` +
		`human verification|security check|challenge validation|please wait|checking your browser|one moment)`)
	reTitle   = regexp.MustCompile(`(?m)^Page (.*?) at (\S+?)(?: \(cut at [^)]*\))?\. Element refs`)
	reAccept  = regexp.MustCompile(`(?i)^(ok|akceptuj[ęe]?( wszystkie)?|zgadzam si[ęe]|ok, zgadzam si[ęe]|accept( all)?( cookies)?|allow all|i agree|agree|zaakceptuj( wszystkie)?|przejd[źz] do serwisu|got it)$`)
	reReject  = regexp.MustCompile(`(?i)^(odrzu[ćc]( wszystkie)?|tylko niezb[ęe]dne|u[żz]yj tylko niezb[ęe]dnych|reject( all)?|decline( all)?|refuse( all)?|necessary only|only necessary|continue without accepting|nie zgadzam si[ęe]|odmawiam|deny)$`)
	reButtons = regexp.MustCompile(`- (button|link) "([^"]{1,60})"[^\n]*?\[ref=((?:f\d+)?e\d+)\]`)
	reSearch  = regexp.MustCompile(`- (searchbox|combobox|textbox) "([^"]*)"[^\n]*?\[ref=((?:f\d+)?e\d+)\]`)
	// An organic result of an Allegro listing: an offer or a product page (sponsored ones go through redirects).
	reOffer = regexp.MustCompile(`/url: (https://allegro\.pl/(?:oferta|produkt)/[^\s"]+|/(?:oferta|produkt)/[^\s"]+)`)
	// reAdTarget is the offer a sponsored result's redirect leads to (its redirect parameter, URL-encoded).
	reAdTarget = regexp.MustCompile(`redirect=(https%3A%2F%2Fallegro\.pl%2F(?:oferta|produkt)%2F[^&\s"]+)`)
	reIPv4     = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
)

// TitleURL are the page's title and address from a browser_snapshot answer (its markers taken out).
func TitleURL(snap string) (title, addr string) {
	if m := reTitle.FindStringSubmatch(snap); m != nil {
		return m[1], m[2]
	}
	return "", ""
}

// Verdict classifies the page of a browser_snapshot answer: Block, Challenge, Unclear or OK, with the signals that
// decided it. expect is a regular expression the site's own page shows (lower case); "" checks none.
func Verdict(snap, expect string) (string, []string) {
	low := strings.ToLower(snap)
	title, addr := TitleURL(snap)
	title, addr = strings.ToLower(title), strings.ToLower(addr)
	var sig []string
	ch, bl := false, false
	if challengeTitles.MatchString(title) {
		sig, ch = append(sig, "challenge-title"), true
	}
	if strings.Contains(addr, "captcha") || strings.Contains(addr, "/sorry/") {
		sig, ch = append(sig, "challenge-url"), true
	}
	for _, c := range challengeText {
		if c.re.MatchString(low) {
			sig, ch = append(sig, c.name), true
		}
	}
	for _, b := range blockText {
		if b.re.MatchString(low) && len(low) < 2500 { // block pages are short; footers of real pages are not blocks
			sig, bl = append(sig, b.name), true
		}
	}
	// DataDome's wall is an empty page around its captcha frame (the bake-off saw no page text at all on Allegro).
	if len(low) < 700 && strings.Contains(low, "- iframe") {
		sig, ch = append(sig, "iframe-only-page"), true
	}
	switch {
	case bl:
		return Block, sig
	case ch:
		return Challenge, sig
	case len(strings.TrimSpace(low)) < 300:
		return Unclear, append(sig, "empty-page")
	case expect != "" && !regexp.MustCompile(expect).MatchString(low):
		return Unclear, append(sig, "expect-missing")
	}
	return OK, sig
}

// ConsentRef is the ref of a cookie banner's choice one click away: the necessary-only one first, else accept; ""
// for none.
func ConsentRef(snap string) string {
	for _, rx := range []*regexp.Regexp{reReject, reAccept} {
		for _, m := range reButtons.FindAllStringSubmatch(snap, -1) {
			if rx.MatchString(strings.TrimSpace(m[2])) {
				return m[3]
			}
		}
	}
	return ""
}

// SearchRef is the ref of the page's search field; "" for none.
func SearchRef(snap string) string {
	for _, m := range reSearch.FindAllStringSubmatch(snap, -1) {
		name := strings.ToLower(m[2])
		if strings.Contains(name, "szuka") || strings.Contains(name, "search") || m[1] == "searchbox" {
			return m[3]
		}
	}
	return ""
}

// OfferLink is the first organic offer or product page of an Allegro listing's snapshot, else the offer a sponsored
// result leads to (to open directly, not through the ad's redirect); "" for none. Read it from
// browser_snapshot {interactive_only: true, max_chars: 100000}: a full snapshot is cut at 25,000 characters, before
// the organic results when sponsored ones lead.
func OfferLink(snap string) string {
	if m := reOffer.FindStringSubmatch(snap); m != nil {
		if strings.HasPrefix(m[1], "/") {
			return "https://allegro.pl" + m[1]
		}
		return m[1]
	}
	if m := reAdTarget.FindStringSubmatch(snap); m != nil {
		if u, err := url.QueryUnescape(m[1]); err == nil {
			return u
		}
	}
	return ""
}

// WithholdIPs is snap with every IPv4 address withheld, and whether it had one. A page that shows one (block pages
// print the visitor's, which is the family's own line) keeps no screenshot.
func WithholdIPs(snap string) (string, bool) {
	return reIPv4.ReplaceAllString(snap, "<ip withheld>"), reIPv4.MatchString(snap)
}

// Package origin turns the site text of a Vault record into the origins a login may be filled on (vault
// docs/PROTOCOL.md §4.4) and checks a page's origin against them.
//
// It is a copy of github.com/devXpro/vault internal/origin at 61c0fd2 (MIT, the same authors): vault keeps it
// internal, so a module cannot import it. testdata/vectors.json is vault's file, unchanged; the tests run the same
// vectors, so a drift from vault fails here. Keep the two equal (see the report: a pkg/origin in vault would end the
// copy).
package origin

import (
	"errors"
	"net"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// Limits of §4.4.
const (
	MaxParts   = 5
	MaxPartLen = 2048
)

// ErrInvalid is any site text that does not give 1..MaxParts origins.
var ErrInvalid = errors.New("origin: not a valid site")

// localHosts may use plain http (local and test sites).
var localHosts = []string{"localhost", "127.0.0.1", "[::1]"}

// separator splits the parts of a site text: commas and ASCII white space.
func separator(r rune) bool {
	return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f'
}

// Parse splits site on white space and commas and returns its origins, deduplicated, in order.
func Parse(site string) ([]string, error) {
	parts := strings.FieldsFunc(site, separator)
	if len(parts) == 0 || len(parts) > MaxParts {
		return nil, ErrInvalid
	}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		o, err := One(p)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out, nil
}

// One is the origin of a single address (steps 2-5 of §4.4): the scheme, the host and a port other than the
// scheme's default.
func One(part string) (string, error) {
	if part == "" || len(part) > MaxPartLen {
		return "", ErrInvalid
	}
	if !strings.Contains(part, "://") {
		part = "https://" + part
	}
	u, err := url.Parse(part)
	if err != nil || u.User != nil || u.Opaque != "" {
		return "", ErrInvalid
	}
	scheme := strings.ToLower(u.Scheme)
	hostname := u.Hostname()
	if hostname == "" {
		return "", ErrInvalid
	}
	host, err := normHost(hostname)
	if err != nil {
		return "", err
	}
	switch scheme {
	case "https":
	case "http":
		if !slices.Contains(localHosts, host) {
			return "", ErrInvalid
		}
	default:
		return "", ErrInvalid
	}
	port := u.Port()
	if port != "" && (scheme != "https" || port != "443") && (scheme != "http" || port != "80") {
		return scheme + "://" + host + ":" + port, nil
	}
	return scheme + "://" + host, nil
}

// normHost lower-cases a host and turns an IDN into punycode; an IPv6 address comes back in brackets.
func normHost(h string) (string, error) {
	if ip := net.ParseIP(h); ip != nil {
		if ip.To4() == nil {
			return "[" + ip.String() + "]", nil
		}
		return ip.String(), nil
	}
	a, err := idna.Lookup.ToASCII(strings.ToLower(h))
	if err != nil || a == "" {
		return "", ErrInvalid
	}
	return a, nil
}

// LoginURL is the login page the site text names: its first part as an absolute URL when that part has a path other
// than "/" or a query, else "" (the site text names only an origin). The fragment is dropped. A part Parse would
// refuse gives "".
func LoginURL(site string) string {
	parts := strings.FieldsFunc(site, separator)
	if len(parts) == 0 {
		return ""
	}
	part := parts[0]
	o, err := One(part)
	if err != nil {
		return ""
	}
	if !strings.Contains(part, "://") {
		part = "https://" + part
	}
	u, err := url.Parse(part)
	if err != nil || (u.Path == "" || u.Path == "/") && u.RawQuery == "" {
		return ""
	}
	out := o + u.EscapedPath()
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

// Host is the host of an origin Parse or One made (without the scheme and the port).
func Host(origin string) string {
	_, rest, ok := strings.Cut(origin, "://")
	if !ok {
		return ""
	}
	if strings.HasPrefix(rest, "[") {
		if i := strings.Index(rest, "]"); i > 0 {
			return rest[:i+1]
		}
		return rest
	}
	host, _, _ := strings.Cut(rest, ":")
	return host
}

// Registrable is the registrable domain (eTLD+1) of an origin's host; for an IP address, localhost or a public suffix
// itself, the host.
func Registrable(origin string) string {
	host := Host(origin)
	if host == "" || strings.HasPrefix(host, "[") || net.ParseIP(host) != nil {
		return host
	}
	d, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return host
	}
	return d
}

// DefaultAlias is a record's default alias: the registrable domain of its first origin (§4.3). It may not be a
// valid alias (an IPv6 address); the caller checks.
func DefaultAlias(origins []string) string {
	if len(origins) == 0 {
		return ""
	}
	return Registrable(origins[0])
}

// Exact reports whether the origin is one of origins.
func Exact(o string, origins []string) bool { return slices.Contains(origins, o) }

// Loose reports whether the registrable domain of o is that of one of origins (§4.4: it only orders the candidates
// the person picks from, never a fill).
func Loose(o string, origins []string) bool {
	r := Registrable(o)
	for _, x := range origins {
		if Registrable(x) == r {
			return true
		}
	}
	return false
}

// Of is the origin of a page URL as a browser reports it (http and https only, any host), "" when it has none.
// vaultd uses it on the tab's URL; it is not restricted to localHosts, because Allowed compares the result with the
// record's origins exactly.
func Of(pageURL string) string {
	u, err := url.Parse(pageURL)
	if err != nil || u.User != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return ""
	}
	if u.Hostname() == "" {
		return ""
	}
	host, err := normHost(u.Hostname())
	if err != nil {
		return ""
	}
	port := u.Port()
	if port != "" && (scheme != "https" || port != "443") && (scheme != "http" || port != "80") {
		return scheme + "://" + host + ":" + port
	}
	return scheme + "://" + host
}

// Allowed reports whether the origin of pageURL is exactly one of origins.
func Allowed(pageURL string, origins []string) bool {
	o := Of(pageURL)
	return o != "" && slices.Contains(origins, o)
}

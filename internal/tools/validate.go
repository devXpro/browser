package tools

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits of the tools' arguments. The module checks every argument itself (the JSON schema marks nothing required),
// so an assistant always gets the same sentence for a bad call.
const (
	maxURL        = 2048
	maxText       = 10000 // browser_type, a value of browser_fill
	maxFields     = 50
	maxValues     = 50
	maxValueLen   = 1000
	maxFindText   = 500
	maxFindLines  = 30 // the worker gives at most 30 lines
	maxReason     = 300
	maxKeys       = 64
	maxScroll     = 100000
	maxTabIndex   = 99
	maxDialogText = 2000
	maxSite       = 2048

	defaultSnapshot = 25000
	minSnapshot     = 1000
	maxSnapshot     = 100000
	defaultQuality  = 60
	defaultWaitMS   = 10000
	maxWaitMS       = 30000
	defaultTTLHours = 24
	maxTTLHours     = 720
	maxHoldMinutes  = 60
)

// invalidError is a bad argument: the fixed sentence names what.
type invalidError struct{ what string }

func (e *invalidError) Error() string { return "The arguments are not valid: " + e.what + "." }

func invalid(format string, args ...any) error {
	return &invalidError{what: fmt.Sprintf(format, args...)}
}

var refPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

func checkRef(name, ref string) error {
	if !refPattern.MatchString(ref) {
		return invalid("%s must be an element ref from browser_snapshot, e.g. e12", name)
	}
	return nil
}

// checkURL takes an http or https address without user info; it answers it as the worker gets it.
func checkURL(name, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxURL || !utf8.ValidString(raw) || strings.ContainsFunc(raw, unicode.IsControl) {
		return "", invalid("%s must be an http or https address of at most %d bytes", name, maxURL)
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", invalid("%s must be an http or https address", name)
	}
	if u.User != nil {
		return "", invalid("%s must not hold a user name or password", name)
	}
	return u.String(), nil
}

func checkText(name, s string, maxRunes int, required bool) error {
	switch {
	case required && s == "":
		return invalid("%s is required", name)
	case !utf8.ValidString(s):
		return invalid("%s must be text", name)
	case utf8.RuneCountInString(s) > maxRunes:
		return invalid("%s must be at most %d characters", name, maxRunes)
	}
	return nil
}

// keyPattern: Playwright key names and chords, printable ASCII.
var keyPattern = regexp.MustCompile(`^[\x21-\x7e]([\x20-\x7e]{0,62}[\x21-\x7e])?$`)

func checkKeys(keys string) error {
	if !keyPattern.MatchString(keys) || len(keys) > maxKeys {
		return invalid("keys must be key names such as Enter or Control+A")
	}
	return nil
}

func between(name string, v *int, lo, hi, def int) (int, error) {
	if v == nil {
		return def, nil
	}
	if *v < lo || *v > hi {
		return 0, invalid("%s must be %d to %d", name, lo, hi)
	}
	return *v, nil
}

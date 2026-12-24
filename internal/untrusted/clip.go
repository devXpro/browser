package untrusted

import (
	"strings"
	"unicode/utf8"
)

// Caps of the page-chosen strings that answers and the live view repeat (SR1 M2): a page that sets a huge title or
// address, or opens a huge dialog, floods neither an assistant's context nor the live view's 8 KiB meta.
const (
	MaxTitle  = 300  // characters
	MaxURL    = 2048 // bytes
	MaxDialog = 1024 // bytes
)

// Title is a page's title clipped to MaxTitle characters. Title, URL and Dialog give valid UTF-8, with control
// characters made spaces.
func Title(s string) string { return clipRunes(plain(s), MaxTitle) }

// URL is a page's address clipped to MaxURL bytes.
func URL(s string) string { return clipBytes(plain(s), MaxURL) }

// Dialog is a dialog's text clipped to MaxDialog bytes.
func Dialog(s string) string { return clipBytes(plain(s), MaxDialog) }

func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

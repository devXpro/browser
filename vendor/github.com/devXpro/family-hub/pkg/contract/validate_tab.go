package contract

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// reLang is a language key of a tab's title: a BCP 47 language with an optional script or region ("en", "ru", "pt-BR").
var reLang = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8})?$`)

// validateNotify checks the manifest's notify: a non-empty list of unique kinds, NotifyAlert and/or NotifyCall.
func validateNotify(ps *problems, notify []string) {
	if notify == nil {
		return
	}
	if len(notify) == 0 {
		ps.add("notify", "notify", "must not be empty: list %q, %q and/or %q, or leave the field out", NotifyAlert,
			NotifyCall, NotifyConfirm)
		return
	}
	seen := make(map[string]bool, len(notify))
	for i, kind := range notify {
		field := fmt.Sprintf("notify[%d]", i)
		switch {
		case kind != NotifyAlert && kind != NotifyCall && kind != NotifyConfirm:
			ps.add("notify", field, "must be %q, %q or %q, got %q", NotifyAlert, NotifyCall, NotifyConfirm, kind)
		case seen[kind]:
			ps.add("notify", field, "%q appears more than once", kind)
		}
		seen[kind] = true
	}
}

// validateTab checks the manifest's tab: a label of 1..TabMaxTitle characters per language with an "en" entry, and an
// icon from TabIcons.
func validateTab(ps *problems, tab *Tab) {
	if tab == nil {
		return
	}
	if strings.TrimSpace(tab.Title["en"]) == "" {
		ps.add("tab.title", "tab.title", "must have an \"en\" entry")
	}
	for _, lang := range slices.Sorted(maps.Keys(tab.Title)) {
		field := "tab.title." + lang
		if !reLang.MatchString(lang) {
			ps.add("tab.title", field, "the key must be a language code like en, ru or pt-BR (%s)", reLang)
			continue
		}
		// An empty "en" is already reported above.
		blank := strings.TrimSpace(tab.Title[lang]) == "" && lang != "en"
		if blank || utf8.RuneCountInString(tab.Title[lang]) > TabMaxTitle {
			ps.add("tab.title", field, "must have 1-%d characters", TabMaxTitle)
		}
	}
	if _, ok := TabIcons[tab.Icon]; !ok {
		ps.add("tab.icon", "tab.icon", "must be one of the names of contract.TabIcons (docs/CONTRACT.md, \"Tabs\"), got %q", tab.Icon)
	}
}

// Package i18n holds the texts a person reads: the tab, its pages, its toasts and refusals, and the hand-off's alert
// and screen title, in the 14 languages of the Family Hub. What an assistant reads (the tools' descriptions and
// answers) stays English and is not here.
package i18n

import (
	"fmt"
	"strings"
)

// Languages are the languages of the Family Hub, in the codes the hub uses. Every key of the English catalog exists
// in each of them (a test checks it); the plural keys in the forms the language's rule needs.
var Languages = []string{"en", "ru", "uk", "pl", "de", "fr", "es", "it", "nl", "pt-BR", "tr", "ar", "zh-Hans", "zh-Hant"}

// catalog is language code → key → text. A missing key falls back to English.
var catalog = map[string]map[string]string{
	"en": textsEN, "ru": textsRU, "uk": textsUK, "pl": textsPL, "de": textsDE, "fr": textsFR, "es": textsES,
	"it": textsIT, "nl": textsNL, "pt-BR": textsPTBR, "tr": textsTR, "ar": textsAR, "zh-Hans": textsZHHans,
	"zh-Hant": textsZHHant,
}

// Normalize turns an Accept-Language value (the hub sends one tag, e.g. "pl", "pt-BR" or "zh-Hant-TW") into one of
// Languages; English for anything else.
func Normalize(acceptLanguage string) string {
	tag, _, _ := strings.Cut(strings.TrimSpace(acceptLanguage), ",")
	tag, _, _ = strings.Cut(tag, ";")
	parts := strings.Split(strings.ToLower(strings.TrimSpace(tag)), "-")
	switch parts[0] {
	case "pt":
		return "pt-BR"
	case "zh":
		for _, p := range parts[1:] {
			switch p {
			case "hant", "tw", "hk", "mo":
				return "zh-Hant"
			}
		}
		return "zh-Hans"
	}
	for _, l := range Languages {
		if l == parts[0] {
			return l
		}
	}
	return "en"
}

// Known reports whether lang is one of Languages.
func Known(lang string) bool {
	_, ok := catalog[lang]
	return ok
}

// T is the text of key in lang, formatted with args; English when lang has no such key.
func T(lang, key string, args ...any) string {
	t, ok := catalog[lang][key]
	if !ok {
		t = textsEN[key]
	}
	if len(args) == 0 {
		return t
	}
	return fmt.Sprintf(t, args...)
}

// innerQuotes turns a language's outer quote marks (those of "alert.body") into its inner ones: «…„Готово“…»,
// “…‘Done’…”, „…‚Fertig‘…“.
var innerQuotes = map[string]*strings.Replacer{
	"en": strings.NewReplacer("“", "‘", "”", "’"), "nl": strings.NewReplacer("“", "‘", "”", "’"),
	"pt-BR": strings.NewReplacer("“", "‘", "”", "’"), "tr": strings.NewReplacer("“", "‘", "”", "’"),
	"zh-Hans": strings.NewReplacer("“", "‘", "”", "’"),
	"ru":      strings.NewReplacer("«", "„", "»", "“"), "uk": strings.NewReplacer("«", "„", "»", "“"),
	"es": strings.NewReplacer("«", "“", "»", "”"), "it": strings.NewReplacer("«", "“", "»", "”"),
	"ar": strings.NewReplacer("«", "“", "»", "”"), "fr": strings.NewReplacer("«", "“", "»", "”"),
	"de":      strings.NewReplacer("„", "‚", "“", "‘"),
	"pl":      strings.NewReplacer("„", "«", "”", "»"),
	"zh-Hant": strings.NewReplacer("「", "『", "」", "』"),
}

// Said is the assistant's words as the person reads them, «Ваш ассистент говорит: «…»» ("alert.body"): quote marks
// of the words that would nest in the frame's own become the language's inner ones (R6 #23: «…„Готово“»).
func Said(lang, words string) string {
	if r := innerQuotes[lang]; r != nil {
		words = r.Replace(words)
	} else if !Known(lang) {
		words = innerQuotes["en"].Replace(words)
	}
	return T(lang, "alert.body", words)
}

// N is the plural text of key for n in lang: the key's form for n's category (key.one, key.few, …), formatted with n
// and then args; a form without verbs is taken as it is. A form the language lacks falls back to its .other, then .many, then to English.
func N(lang, key string, n int, args ...any) string {
	a := append([]any{n}, args...)
	texts := catalog[lang]
	if texts == nil {
		texts, lang = textsEN, "en"
	}
	for _, cat := range []string{Category(lang, n), "other", "many"} {
		if t, ok := texts[key+"."+cat]; ok {
			if !strings.Contains(t, "%") {
				return t // a form that says the number in words ("One of your downloads")
			}
			return fmt.Sprintf(t, a...)
		}
	}
	if lang != "en" {
		return N("en", key, n, args...)
	}
	return ""
}

// Category is n's plural category in lang (CLDR cardinal rules for integers): zero, one, two, few, many or other.
func Category(lang string, n int) string {
	if n < 0 {
		n = -n
	}
	m10, m100 := n%10, n%100
	switch lang {
	case "ru", "uk":
		switch {
		case m10 == 1 && m100 != 11:
			return "one"
		case m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14):
			return "few"
		}
		return "many"
	case "pl":
		switch {
		case n == 1:
			return "one"
		case m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14):
			return "few"
		}
		return "many"
	case "ar":
		switch {
		case n == 0:
			return "zero"
		case n == 1:
			return "one"
		case n == 2:
			return "two"
		case m100 >= 3 && m100 <= 10:
			return "few"
		case m100 >= 11:
			return "many"
		}
		return "other"
	case "fr", "pt-BR":
		if n == 0 || n == 1 {
			return "one"
		}
		return "other"
	case "zh-Hans", "zh-Hant":
		return "other"
	}
	if n == 1 {
		return "one"
	}
	return "other"
}

// Categories are the plural categories lang's rule gives.
func Categories(lang string) []string {
	seen := map[string]bool{}
	var out []string
	for n := range 300 {
		if c := Category(lang, n); !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

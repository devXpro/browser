package i18n

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/browser/internal/vaultwire"
)

// plurals are the English catalog's plural keys, without their category.
func plurals() map[string]bool {
	out := map[string]bool{}
	for k := range textsEN {
		if base, ok := strings.CutSuffix(k, ".other"); ok {
			out[base] = true
		}
	}
	return out
}

func pluralBase(k string) (string, bool) {
	i := strings.LastIndex(k, ".")
	if i < 0 {
		return "", false
	}
	switch k[i+1:] {
	case "zero", "one", "two", "few", "many", "other":
		return k[:i], plurals()[k[:i]]
	}
	return "", false
}

// Every language has every key: each plain key, and each plural key in every category its rule gives; and no key
// English does not have.
func TestEveryLanguageHasEveryKey(t *testing.T) {
	ps := plurals()
	for _, lang := range Languages {
		texts := catalog[lang]
		for k := range textsEN {
			if _, ok := pluralBase(k); ok {
				continue
			}
			if _, ok := texts[k]; !ok {
				t.Errorf("%s: no %s", lang, k)
			}
		}
		for base := range ps {
			for _, cat := range Categories(lang) {
				if _, ok := texts[base+"."+cat]; !ok {
					t.Errorf("%s: no %s.%s", lang, base, cat)
				}
			}
		}
		for k := range texts {
			if base, ok := pluralBase(k); ok && ps[base] {
				continue
			}
			if _, ok := textsEN[k]; !ok {
				t.Errorf("%s: %s is not an English key", lang, k)
			}
		}
	}
}

// A translation takes the same arguments as English: formatted with markers, each marker shows and nothing is
// left over; and the texts the hub caps fit (action titles and badges 24 characters, the alert's title 100).
func TestTranslationsFormatAndFit(t *testing.T) {
	markers := []any{"⟦1⟧", "⟦2⟧", "⟦3⟧", "⟦4⟧"}
	for _, lang := range Languages {
		for k, v := range catalog[lang] {
			en, ok := textsEN[k]
			if base, plural := pluralBase(k); plural {
				en, ok = textsEN[base+".other"], true
			}
			if !ok {
				continue
			}
			n := strings.Count(en, "%")
			if _, plural := pluralBase(k); plural && !strings.Contains(v, "%") {
				continue // a form that says its number in words
			}
			if n == 0 {
				if strings.Contains(v, "%") {
					t.Errorf("%s %s: %q has a verb English does not", lang, k, v)
				}
				continue
			}
			args := markers[:n]
			if _, plural := pluralBase(k); plural || strings.Contains(en, "%d") {
				// The number goes first; files.footer.newest has %d then %s.
				args = append([]any{7}, markers[:n-1]...)
			}
			got := fmt.Sprintf(v, args...)
			want := fmt.Sprintf(en, args...)
			if strings.Contains(got, "%!") {
				t.Errorf("%s %s: %q", lang, k, got)
			}
			for _, a := range args {
				s := fmt.Sprint(a)
				if strings.Contains(want, s) && !strings.Contains(got, s) {
					t.Errorf("%s %s: %q drops %s", lang, k, v, s)
				}
			}
		}
		for k, v := range catalog[lang] {
			limit := 0
			switch {
			case strings.HasPrefix(k, "act."), strings.HasPrefix(k, "badge."):
				limit = 24
			case strings.HasPrefix(k, "alert.") && strings.HasSuffix(k, "title"):
				limit = contract.ItemMaxTitle
			case strings.HasPrefix(k, "alert."):
				limit = contract.ItemMaxBody
			}
			shown := v
			if strings.Contains(v, "%d") {
				shown = fmt.Sprintf(v, 30)
			}
			if limit > 0 && utf8.RuneCountInString(shown) > limit {
				t.Errorf("%s %s: %q is over %d characters", lang, k, v, limit)
			}
		}
	}
}

func TestNormalizeAndPlurals(t *testing.T) {
	for in, want := range map[string]string{"ru": "ru", "ru-RU": "ru", "pt": "pt-BR", "zh-TW": "zh-Hant",
		"zh-Hans-CN": "zh-Hans", "xx": "en", "": "en", "pl;q=0.9": "pl"} {
		if got := Normalize(in); got != want {
			t.Errorf("%q: %s", in, got)
		}
	}
	for _, c := range []struct {
		lang string
		n    int
		want string
	}{{"ru", 1, "ещё 1 день"}, {"ru", 3, "ещё 3 дня"}, {"ru", 5, "ещё 5 дней"}, {"ru", 21, "ещё 21 день"},
		{"ru", 12, "ещё 12 дней"}, {"en", 1, "1 day left"}, {"en", 3, "3 days left"}} {
		if got := N(c.lang, "badge.days_left", c.n); got != c.want {
			t.Errorf("%s %d: %q", c.lang, c.n, got)
		}
	}
}

// TestSaidNestsNoQuotes: the assistant's words inside the frame's quotes take the language's inner quotes (R6 #23).
func TestSaidNestsNoQuotes(t *testing.T) {
	for lang, want := range map[string]string{
		"ru": "Ваш ассистент говорит: «Нажмите на поле, затем „Готово“»",
		"en": "Your assistant says: “Tap the field, then ‘Done’”",
		"de": "Dein Assistent sagt: „Tippe aufs Feld, dann ‚Fertig‘“",
		"pl": "Twój asystent mówi: „Kliknij pole, potem «Gotowe»”",
	} {
		words := map[string]string{"ru": "Нажмите на поле, затем «Готово»", "en": "Tap the field, then “Done”",
			"de": "Tippe aufs Feld, dann „Fertig“", "pl": "Kliknij pole, potem „Gotowe”"}[lang]
		if got := Said(lang, words); got != want {
			t.Errorf("%s: %q", lang, got)
		}
	}
	for _, lang := range Languages {
		if innerQuotes[lang] == nil {
			t.Errorf("%s has no inner quotes", lang)
		}
		frame := []rune(T(lang, "alert.body", ""))
		closing := string(frame[len(frame)-1])
		if got := Said(lang, "a"+closing+"b"); strings.Count(got, closing) != 1 {
			t.Errorf("%s: %q nests the frame's closing quote", lang, got)
		}
	}
}

// The agent label Vault shows on a login request («Агент: Браузер, по просьбе Claude», I6) passes Vault's label
// syntax in every language: at most 48 characters, none of its refused ones. A label that does not pass is dropped
// by the receiver and Vault shows no agent at all.
func TestVaultAgentLabelFitsVault(t *testing.T) {
	for _, lang := range Languages {
		for _, client := range []string{"Claude", "ChatGPT"} {
			label := T(lang, "vault.agent.by", client)
			if !vaultwire.LabelSyntax.MatchString(label) || !strings.Contains(label, client) {
				t.Errorf("%s: %q", lang, label)
			}
		}
		if title := T(lang, "title"); !vaultwire.LabelSyntax.MatchString(title) {
			t.Errorf("%s title: %q", lang, title)
		}
	}
	if got := T("ru", "vault.agent.by", "Claude"); got != "Браузер, по просьбе Claude" {
		t.Errorf("ru: %q", got)
	}
}

// m6 (R7): Vault's button «Новое подключение», quoted in the pairing steps, never breaks across two lines on a phone:
// a no-break space joins its words in every language that has a space in it, and the hub's cleaning of tab texts
// (contract.CleanTabText) keeps it.
func TestVaultsButtonNameStaysOnOneLine(t *testing.T) {
	names := map[string]string{"en": "New connection", "ru": "Новое подключение", "uk": "Нове підключення",
		"pl": "Nowe połączenie", "de": "Neue Verbindung", "fr": "Nouvelle connexion", "es": "Nueva conexión",
		"it": "Nuova connessione", "nl": "Nieuwe verbinding", "pt-BR": "Nova conexão", "tr": "Yeni bağlantı",
		"ar": "اتصال جديد", "zh-Hans": "新连接", "zh-Hant": "新連線"}
	for _, lang := range Languages {
		name, ok := names[lang]
		if !ok {
			t.Errorf("%s: no name of Vault's button", lang)
			continue
		}
		joined := strings.ReplaceAll(name, " ", " ")
		for _, key := range []string{"pair.step2", "pair.phone2", "vault.code.footer.phone"} {
			text := T(lang, key)
			if !strings.Contains(text, joined) {
				t.Errorf("%s %s: %q does not hold %q", lang, key, text, joined)
			}
			if contract.CleanTabText(text) != text {
				t.Errorf("%s %s: the hub's cleaning changes %q", lang, key, text)
			}
		}
	}
}

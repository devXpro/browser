package store

import (
	"mime"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxNameRunes is the longest file name the store keeps.
const MaxNameRunes = 200

// CleanName is a file name a site chose, made safe to keep and show: the last path element only, without control
// and format characters, trimmed of spaces and dots, at most MaxNameRunes characters; "download" when nothing is
// left. It is still page-derived text: tool results wrap it as such.
func CleanName(name string) string {
	name = strings.ToValidUTF8(name, "")
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '�':
			return -1
		}
		return r
	}, name)
	name = strings.Trim(name, " .")
	if utf8.RuneCountInString(name) > MaxNameRunes {
		ext := path.Ext(name)
		if utf8.RuneCountInString(ext) > 16 {
			ext = ""
		}
		runes := []rune(strings.TrimSuffix(name, ext))
		name = string(runes[:MaxNameRunes-utf8.RuneCountInString(ext)]) + ext
	}
	if name == "" {
		return "download"
	}
	return name
}

// CleanMime is a media type to serve a file with: the worker's when it parses, else the one of the name's
// extension, else application/octet-stream. Parameters are dropped but charset.
func CleanMime(m, name string) string {
	if t, params, err := mime.ParseMediaType(m); err == nil && strings.Contains(t, "/") {
		if cs, ok := params["charset"]; ok && strings.HasPrefix(t, "text/") {
			return mime.FormatMediaType(t, map[string]string{"charset": cs})
		}
		return t
	}
	if t := mime.TypeByExtension(strings.ToLower(path.Ext(name))); t != "" {
		if base, _, err := mime.ParseMediaType(t); err == nil {
			return base
		}
	}
	return "application/octet-stream"
}

// translit maps the Latin letters with diacritics of the languages the hub speaks to ASCII, for link names.
var translit = map[rune]string{
	'ą': "a", 'ć': "c", 'ę': "e", 'ł': "l", 'ń': "n", 'ó': "o", 'ś': "s", 'ź': "z", 'ż': "z",
	'Ą': "A", 'Ć': "C", 'Ę': "E", 'Ł': "L", 'Ń': "N", 'Ó': "O", 'Ś': "S", 'Ź': "Z", 'Ż': "Z",
	'ä': "a", 'ö': "o", 'ü': "u", 'ß': "ss", 'Ä': "A", 'Ö': "O", 'Ü': "U",
	'á': "a", 'à': "a", 'â': "a", 'ã': "a", 'å': "a", 'é': "e", 'è': "e", 'ê': "e", 'ë': "e",
	'í': "i", 'ì': "i", 'î': "i", 'ï': "i", 'ñ': "n", 'ò': "o", 'ô': "o", 'õ': "o", 'ø': "o",
	'ú': "u", 'ù': "u", 'û': "u", 'ç': "c", 'č': "c", 'š': "s", 'ž': "z", 'ř': "r", 'ů': "u", 'ý': "y",
	'Á': "A", 'É': "E", 'Í': "I", 'Ú': "U", 'Ç': "C", 'Č': "C", 'Š': "S", 'Ž': "Z",
}

// Slug is the name a share link carries: the hub passes only plain path segments ([A-Za-z0-9._~-]), so every other
// character becomes "-" (letters with diacritics their ASCII letter), runs of "-" collapse, at most 100 characters;
// "file" when nothing is left. The link's file is found by its token; the name only names the download.
func Slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range name {
		var s string
		switch {
		case r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_' || r == '~'):
			s = string(r)
		case translit[r] != "":
			s = translit[r]
		default:
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = true
			continue
		}
		b.WriteString(s)
		dash = false
	}
	out := b.String()
	for strings.Contains(out, "-.") || strings.Contains(out, ".-") {
		out = strings.NewReplacer("-.", ".", ".-", ".").Replace(out) // "Faktura (2026).pdf": no dash at the dot
	}
	out = strings.TrimRight(strings.Trim(out, "-"), "-.")
	if strings.HasPrefix(out, ".") {
		out = "file" + out // a name of letters the link cannot carry keeps its extension
	}
	if len(out) > 100 {
		ext := path.Ext(out)
		if len(ext) > 12 {
			ext = ""
		}
		out = strings.TrimRight(out[:100-len(ext)], "-.") + ext
	}
	if out == "" || out == "." || out == ".." {
		return "file"
	}
	return out
}

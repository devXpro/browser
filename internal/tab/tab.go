// Package tab builds the module's tab (family-hub docs/CONTRACT.md, "Tabs", hub v1.18.0) from a View, the data of
// one person, as the approved mockups draw it (family-hub-browser mockups/FORKS.md, Part B; the picks BA1, BB2, BC1,
// BE1): the attention card of a hand-off, «Сессия», «Файлы», «Профиль» (only with a warning), «Сайты», the reset in a
// section of its own, «Сейф». Rows carry a short state; every explanation is the section's footer. Texts are in the
// person's language (package i18n).
package tab

import (
	"math"
	"net"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/browser/internal/i18n"
	"github.com/devXpro/browser/internal/tabwire"
)

// View is everything the tab shows to one person.
type View struct {
	Now  time.Time
	Lang string // one of i18n.Languages
	// PersonName is the person's display name, as the hub's identity names them: the Vault connection is
	// «Браузер (<name>)», as Vault shows it.
	PersonName string

	// The session.
	State     string // stopped, queued, starting, running, stopping
	Position  int
	Incognito bool
	StartedAt time.Time
	HoldUntil time.Time
	URL       string
	Ended     string // why the last session ended, "" for none
	EndedAt   time.Time
	EndedBy   string // the hub's reason of a release (admin, …), or who stopped it (assistant, person)
	// Notes are the session's notes as i18n keys (note.*).
	Notes []string
	// EndedUnsaved: the last session's profile could not be saved.
	EndedUnsaved bool
	// Restart is the browser's last restart in this session (memory, crash, other); NotReopened the tabs it lost.
	RestartReason string
	NotReopened   []string

	// TunnelChanging: queued because the family's tunnel is being changed, not for a slot.
	TunnelChanging bool

	// The live session: a hand-off (Kind "handoff") or the screen the person opened (Kind "person").
	LiveSession string
	LiveKind    string
	LiveState   string // waiting, viewing, resumed, ended, closed, "" for none
	LiveReason  string // the assistant's words of a hand-off
	LiveSince   time.Time

	// Vault.
	Vault Vault

	// Files.
	Files     []File
	FilesUsed int64
	FilesCap  int64

	// The profile.
	HasProfile    bool
	Sites         []string
	PendingClears []string
	Trimmed       []string // sites whose data the last save left out (SR2 N-M1)
}

// Vault is the person's Vault connection.
type Vault struct {
	State             string // unpaired, pairing, paired
	Code              string // while pairing, in groups of four
	Phase             string // scan, confirm
	ExpiresAt         time.Time
	Name              string
	Fingerprint       string
	DeviceFingerprint string
	LastError         string
	Online            bool
	CheckedAt         time.Time
}

// File is one file of the person's.
type File struct {
	ID       string
	Name     string
	Mime     string
	Size     int64
	Created  time.Time
	Link     string // the share link while it works
	LinkTill time.Time
	// Download is the person's own short-lived download link (DownloadTTL); empty: none.
	Download string
}

// Section and row ids, and action ids; the server authorizes an action by finding it in the document it builds now.
const (
	SectionSession = "session"
	SectionVault   = "vault"
	SectionFiles   = "files"
	SectionProfile = "profile"
	SectionSites   = "sites"
	SectionReset   = "reset"

	RowState   = "state"
	RowPair    = "pair"
	RowPairing = "pairing"
	RowPaired  = "paired"
	RowNoFiles = "none"
	RowNoSites = "none"
	RowReset   = "reset"
	RowTrimmed = "trimmed"
	sitePrefix = "site:"

	ActScreen    = "screen" // the attention card's: the hand-off's screen
	ActOpen      = "open"   // the session row's: the browser's screen
	ActEnd       = "end"
	ActLeave     = "leave"
	ActPair      = "pair"
	ActCancel    = "cancel"
	ActUnpair    = "unpair"
	ActDownload  = "download"
	ActCopyLink  = "copy-link"
	ActPublish   = "publish"
	ActUnpublish = "unpublish"
	ActDelete    = "delete"
	ActClear     = "clear"
	ActReset     = "reset"
)

// Kinds and states of a live session, as package session names them.
const (
	KindHandoff = "handoff"
	KindPerson  = "person"
)

// Limits of the document.
const (
	// MaxFileRows and MaxSiteRows: the hub takes at most 500 rows in a document of at most 256 KiB.
	MaxFileRows = 120
	MaxSiteRows = 80
	// maxFileTitle clips a file's name in its row.
	maxFileTitle = 100
	// DownloadTTL is how long a download link of the tab works at most; the tab refreshes well within it.
	DownloadTTL = time.Hour
	// DownloadBucket is the step of a download link's expiry: links made within one step are the same link, so the
	// tab reads the same while nothing changes. A link works between DownloadTTL-DownloadBucket and DownloadTTL.
	DownloadBucket = DownloadTTL / 4
	// expiryWarning is when a download nobody shares shows its days left (store.ExpiryWarning), fileKeep how long
	// it is kept (store.FileKeep).
	expiryWarning = 3 * 24 * time.Hour
	fileKeep      = 30 * 24 * time.Hour
	maxURLsShown  = 5
)

// DownloadExpires is the expiry of a download link made at now: now rounded down to DownloadBucket, plus
// DownloadTTL. Never later than now+DownloadTTL, never sooner than now+DownloadTTL-DownloadBucket.
func DownloadExpires(now time.Time) time.Time { return now.Truncate(DownloadBucket).Add(DownloadTTL) }

// SiteRow is the row id of a site.
func SiteRow(domain string) string { return sitePrefix + domain }

// SiteOf is the site of a site row id.
func SiteOf(row string) (string, bool) { return strings.CutPrefix(row, sitePrefix) }

// warsaw is the family's time zone: every clock time the person reads.
var warsaw = func() *time.Location {
	if l, err := time.LoadLocation("Europe/Warsaw"); err == nil {
		return l
	}
	return time.UTC
}()

// tr is a View's language at work.
type tr struct {
	lang string
	now  time.Time
}

func (t tr) s(key string, args ...any) string { return i18n.T(t.lang, key, args...) }
func (t tr) n(key string, n int) string       { return i18n.N(t.lang, key, n) }

// clock is a time as the person's clock shows it: 15:04, Warsaw.
func clock(at time.Time) string { return at.In(warsaw).Format("15:04") }

// day is the calendar day of at in Warsaw, as days since the epoch.
func day(at time.Time) int {
	y, m, d := at.In(warsaw).Date()
	return int(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400)
}

// ago is how long ago at was: minutes, hours the same day, «вчера», then days.
func (t tr) ago(at time.Time) string {
	d := t.now.Sub(at)
	switch days := day(t.now) - day(at); {
	case d < time.Minute:
		return t.s("ago.now")
	case d < time.Hour:
		return t.n("ago.min", int(d/time.Minute))
	case days <= 0:
		return t.n("ago.h", int(d/time.Hour))
	case days == 1:
		return t.s("ago.yesterday")
	default:
		return t.n("ago.days", days)
	}
}

// minutesLeft is the whole minutes until at, at least 1.
func (t tr) minutesLeft(at time.Time) int {
	return max(1, int(math.Ceil(at.Sub(t.now).Minutes())))
}

// size is a byte count in the person's units: whole kilobytes, megabytes and gigabytes with one decimal unless whole.
func (t tr) size(n int64) string {
	num := func(v float64) string {
		if v == math.Trunc(v) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strings.Replace(strconv.FormatFloat(v, 'f', 1, 64), ".", t.s("num.dec"), 1)
	}
	switch {
	case n >= 1<<30:
		return t.s("unit.gb", num(float64(n)/(1<<30)))
	case n >= 1<<20:
		return t.s("unit.mb", num(float64(n)/(1<<20)))
	case n >= 1<<10:
		return t.s("unit.kb", strconv.FormatInt((n+512)>>10, 10))
	}
	return t.s("unit.b", strconv.FormatInt(n, 10))
}

func host(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(p.Hostname(), "www.")
}

// clipped cuts s to n characters.
func clipped(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// meta joins the parts of a meta line with « · », the renderer's break points.
func meta(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}

// Document is the tab for v.
func Document(v View) tabwire.TabDocument {
	t := tr{lang: v.Lang, now: v.Now}
	doc := tabwire.TabDocument{Version: contract.TabDocumentVersion, Title: t.s("title"), Attention: attention(t, v)}
	doc.Sections = append(doc.Sections, session(t, v), files(t, v))
	if s, ok := profile(t, v); ok {
		doc.Sections = append(doc.Sections, s)
	}
	doc.Sections = append(doc.Sections, sites(t, v))
	if s, ok := reset(t, v); ok {
		doc.Sections = append(doc.Sections, s)
	}
	doc.Sections = append(doc.Sections, vault(t, v))
	liveOpen := v.LiveState == "waiting" || v.LiveState == "viewing"
	switch {
	case v.State == "queued" || v.State == "starting" || v.State == "stopping" || v.Vault.State == "pairing" ||
		liveOpen:
		doc.RefreshAfter = 15
	case v.State == "running":
		doc.RefreshAfter = 60
	case len(v.Files) > 0:
		doc.RefreshAfter = int(DownloadTTL/time.Second) / 2 // the download links stay fresh while it shows
	}
	return doc
}

// attention is the card of a hand-off that waits for the person (BA1): the assistant's words, marked as theirs.
func attention(t tr, v View) *tabwire.TabAttention {
	if v.LiveKind != KindHandoff || v.LiveState != "waiting" && v.LiveState != "viewing" || v.LiveSession == "" {
		return nil
	}
	title := clipped(strings.TrimSpace(v.LiveReason), contract.TabMaxText)
	if title == "" {
		title = t.s("alert.title")
	}
	return &tabwire.TabAttention{Title: title, Subtitle: t.s("attention.subtitle", clock(v.LiveSince)),
		Tone:   contract.ToneWarning,
		Action: tabwire.TabAction{ID: ActScreen, Title: t.s("act.screen"), Icon: "screen", Live: v.LiveSession}}
}

// session is «Сессия»: one row and always a footer, so that a browser that starts, stops or restarts changes words and
// moves nothing below it.
func session(t tr, v View) tabwire.TabSection {
	sec := tabwire.TabSection{ID: SectionSession, Title: t.s("sec.session")}
	row := tabwire.TabRow{ID: RowState}
	var footer []string
	switch v.State {
	case "queued":
		row.Title = t.s("queued")
		row.Subtitle = t.s("queued.place", v.Position)
		footer = append(footer, t.s("queued.footer"))
		if v.TunnelChanging {
			row.Title = t.s("queued.tunnel")
			footer = []string{t.s("queued.tunnel.footer")}
		}
		row.Lead = &contract.TabLead{Symbol: "clock", Tone: contract.ToneNeutral} // waiting is grey (D2)
		row.Actions = []tabwire.TabAction{{ID: ActLeave, Title: t.s("act.leave"), Style: contract.ActionDestructive,
			Icon: "disconnect"}}
	case "starting":
		row.Title = t.s("starting")
		row.Lead = &contract.TabLead{Symbol: "clock", Tone: contract.ToneNeutral}
		footer = append(footer, t.s("running.footer"))
	case "stopping":
		row.Title = t.s("stopping")
		row.Lead = &contract.TabLead{Symbol: "clock", Tone: contract.ToneNeutral}
		footer = append(footer, t.s("stopped.footer"))
	case "running":
		row.Title = t.s("running")
		if h := host(v.URL); h != "" {
			row.Title = clipped(t.s("running.on", h), contract.TabMaxText)
		}
		row.Lead = &contract.TabLead{Symbol: "play", Tone: contract.ToneSuccess}
		if v.RestartReason != "" {
			row.Lead.Tone = contract.ToneWarning
			footer = append(footer, restartWords(t, v))
		} else {
			footer = append(footer, t.s("running.footer"))
		}
		hold := ""
		if v.Now.Before(v.HoldUntil) {
			hold = t.s("hold.until", clock(v.HoldUntil))
		}
		row.Subtitle = meta(t.s("since", clock(v.StartedAt)), hold)
		if v.Incognito {
			row.Badge = &contract.TabBadge{Text: t.s("badge.incognito"), Tone: contract.ToneNeutral}
		}
		// Always posted, never the open screen's id: a screen nobody looks at closes after ScreenGrace, and an id the
		// tab drew before that is gone when the person taps it. The post gives the open screen (its grace anew) or a
		// new one (TabActionResult.live).
		open := tabwire.TabAction{ID: ActOpen, Title: t.s("act.screen"), Icon: "screen"}
		confirm := t.s("confirm.end")
		if v.Incognito {
			confirm = t.s("confirm.end.incognito")
		}
		row.Actions = []tabwire.TabAction{open, {ID: ActEnd, Title: t.s("act.end"), Icon: "power",
			Style: contract.ActionDestructive, Confirm: confirm}}
	default:
		row.Title = t.s("stopped")
		row.Lead = &contract.TabLead{Symbol: "moon", Tone: contract.ToneNeutral}
		footer = append(footer, t.s("stopped.footer"))
		if v.Ended != "" {
			row.Subtitle = t.s("stopped.at", clock(v.EndedAt))
			footer = []string{endedWords(t, v)}
		}
	}
	sec.Rows = append(sec.Rows, row)
	for _, key := range v.Notes {
		footer = append(footer, t.s(key))
	}
	sec.Footer = clipped(strings.Join(footer, " "), contract.TabMaxFooter)
	return sec
}

// restartWords is the footer of a browser that restarted: that it did, why, what came back, and the hosts of the tabs
// that did not.
func restartWords(t tr, v View) string {
	why := "restart.why.unknown"
	switch v.RestartReason {
	case "memory":
		why = "restart.why.memory"
	case "crash":
		why = "restart.why.crash"
	}
	words := t.s("restarted") + " " + t.s(why) + " " + t.s("restart.tabs")
	if len(v.NotReopened) > 0 {
		var urls []string
		for _, u := range v.NotReopened[:min(len(v.NotReopened), maxURLsShown)] {
			if h := shortURL(u); !slices.Contains(urls, h) {
				urls = append(urls, h)
			}
		}
		words += " " + t.s("restart.lost", strings.Join(urls, ", "))
	}
	return words
}

// shortURL is an address as the footer shows it: its host only, never the page-chosen path or query, which would
// speak in the module's voice (SR3 I5); a host shows once.
func shortURL(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Hostname() == "" {
		return "?"
	}
	return clipped(strings.TrimPrefix(p.Hostname(), "www."), 80)
}

func endedWords(t tr, v View) string {
	saved := t.s("saved")
	if v.EndedUnsaved {
		saved = t.s("unsaved")
	}
	switch v.Ended {
	case "idle":
		return t.s("end.idle") + " " + saved
	case "released":
		if v.EndedBy == "admin" {
			return t.s("end.admin") + " " + saved
		}
		return t.s("end.released") + " " + saved
	case "route":
		return t.s("end.route") + " " + saved
	case "memory":
		if !v.EndedUnsaved {
			return t.s("end.memory") + " " + t.s("saved.session")
		}
		return t.s("end.memory") + " " + saved
	case "crashed":
		return t.s("end.crashed")
	case "failed":
		return t.s("end.failed")
	case "reset":
		return t.s("end.reset")
	case "stopped":
		// Who stopped it (R7 m2): the row above already says «остановлен в 11:51».
		switch v.EndedBy {
		case "assistant", "person":
			return t.s("end."+v.EndedBy) + " " + saved
		}
	}
	return saved
}

func vault(t tr, v View) tabwire.TabSection {
	sec := tabwire.TabSection{ID: SectionVault, Title: t.s("sec.vault")}
	cancel := tabwire.TabAction{ID: ActCancel, Title: t.s("act.cancel"), Style: contract.ActionDestructive,
		Icon: "disconnect"}
	switch v.Vault.State {
	case "pairing":
		if v.Vault.Phase == "confirm" {
			sec.Rows = append(sec.Rows, tabwire.TabRow{ID: RowPairing, Title: t.s("vault.approve"),
				Lead: &contract.TabLead{Symbol: "faceid", Tone: contract.ToneAccent}, Actions: []tabwire.TabAction{cancel}})
			sec.Footer = t.s("vault.approve.footer")
			break
		}
		sec.Rows = append(sec.Rows, tabwire.TabRow{ID: RowPairing, Title: t.s("vault.code"),
			Subtitle: t.n("left.min", t.minutesLeft(v.Vault.ExpiresAt)),
			Lead:     &contract.TabLead{Symbol: "qrcode", Tone: contract.ToneAccent}, Page: true,
			Actions: []tabwire.TabAction{cancel}})
		// A phone never scans its own screen: it copies the code (iD6).
		sec.Footer = t.s("vault.code.footer")
		sec.Phone = &tabwire.TabSectionPhone{Footer: t.s("vault.code.footer.phone")}
	case "paired":
		row := tabwire.TabRow{ID: RowPaired, Title: t.s("vault.connected"),
			Lead: &contract.TabLead{Symbol: "done", Tone: contract.ToneSuccess}, Page: true,
			Actions: []tabwire.TabAction{unpair(t)}}
		if !v.Vault.CheckedAt.IsZero() {
			row.Subtitle = t.s("vault.checked", t.ago(v.Vault.CheckedAt))
		}
		// The connection's state is the one Vault shows for it (R7 M1): online while the receiver polls Vault, which
		// it does for as long as the module runs, browser or not.
		row.Badge = &contract.TabBadge{Text: t.s("badge.offline"), Tone: contract.ToneNeutral}
		if v.Vault.Online {
			row.Badge = &contract.TabBadge{Text: t.s("badge.online"), Tone: contract.ToneSuccess}
		}
		sec.Rows = append(sec.Rows, row)
		sec.Footer = vaultError(t, v.Vault.LastError)
	default:
		sec.Rows = append(sec.Rows, tabwire.TabRow{ID: RowPair, Title: t.s("vault.connect"),
			Lead: &contract.TabLead{Symbol: "link", Tone: contract.ToneAccent}, Tap: ActPair,
			Actions: []tabwire.TabAction{{ID: ActPair, Title: t.s("act.connect"), Icon: "link"}}})
		sec.Footer = t.s("vault.connect.footer")
		if w := vaultError(t, v.Vault.LastError); w != "" {
			sec.Footer = w
		}
	}
	return sec
}

func unpair(t tr) tabwire.TabAction {
	return tabwire.TabAction{ID: ActUnpair, Title: t.s("act.disconnect"), Style: contract.ActionDestructive,
		Confirm: t.s("confirm.disconnect"), Icon: "disconnect"}
}

func vaultError(t tr, code string) string {
	switch code {
	case "pair_expired", "pair_denied", "revoked", "device_changed":
		return t.s("vault.err." + code)
	case "pair_invalid", "store":
		return t.s("vault.err.pair_invalid")
	}
	return ""
}

func files(t tr, v View) tabwire.TabSection {
	sec := tabwire.TabSection{ID: SectionFiles, Title: t.s("sec.files"), Preview: 3}
	if len(v.Files) == 0 {
		sec.Rows = []tabwire.TabRow{{ID: RowNoFiles, Title: t.s("files.none"),
			Lead: &contract.TabLead{Symbol: "download", Tone: contract.ToneNeutral}}}
		sec.Footer = t.s("files.none.footer")
		return sec
	}
	sec.Search = t.s("files.search")
	for _, f := range v.Files[:min(len(v.Files), MaxFileRows)] {
		sec.Rows = append(sec.Rows, fileRow(t, f))
	}
	count, used, capacity := t.n("files.count", len(v.Files)), t.size(v.FilesUsed), t.size(v.FilesCap)
	sec.Footer = t.s("files.footer", count, used, capacity)
	if len(v.Files) > MaxFileRows {
		sec.Footer = t.s("files.footer.newest", MaxFileRows, count, used, capacity)
	}
	return sec
}

func fileRow(t tr, f File) tabwire.TabRow {
	row := tabwire.TabRow{ID: f.ID, Title: clipped(f.Name, maxFileTitle), Subtitle: meta(t.size(f.Size), t.ago(f.Created)),
		Lead: &contract.TabLead{Symbol: FileSymbol(f.Name, f.Mime)}}
	download := f.Download
	if f.Link != "" {
		row.Badge = &contract.TabBadge{Text: t.s("badge.shared"), Tone: contract.ToneAccent}
		download = f.Link
	} else if left := f.Created.Add(fileKeep).Sub(t.now); left <= expiryWarning {
		days := max(1, int(math.Ceil(left.Hours()/24)))
		row.Badge = &contract.TabBadge{Text: t.n("badge.days_left", days), Tone: contract.ToneWarning}
	}
	if strings.HasPrefix(download, "https://") { // the hub takes https links only (a hub on plain http gets none)
		row.Actions = append(row.Actions, tabwire.TabAction{ID: ActDownload, Title: t.s("act.download"),
			Icon: "download", URL: download})
	}
	if f.Link != "" {
		row.Actions = append(row.Actions,
			tabwire.TabAction{ID: ActCopyLink, Title: t.s("act.copy_link"), Icon: "copy", Copy: f.Link},
			tabwire.TabAction{ID: ActUnpublish, Title: t.s("act.unshare"), Icon: "disconnect"})
	} else {
		row.Actions = append(row.Actions, tabwire.TabAction{ID: ActPublish, Title: t.s("act.share"), Icon: "share"})
	}
	row.Actions = append(row.Actions, tabwire.TabAction{ID: ActDelete, Title: t.s("act.delete"), Icon: "trash",
		Style: contract.ActionDestructive, Confirm: t.s("confirm.delete")})
	return row
}

// FileSymbol is a file's lead symbol: its type, by the MIME type, else by the name's extension (BC1).
func FileSymbol(name, mime string) string {
	m, _, _ := strings.Cut(strings.ToLower(mime), ";")
	m = strings.TrimSpace(m)
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(m, s) {
				return true
			}
		}
		return false
	}
	is := func(exts ...string) bool {
		for _, e := range exts {
			if ext == e {
				return true
			}
		}
		return false
	}
	switch {
	case m == "application/pdf" || is("pdf"):
		return "file-pdf"
	case strings.HasPrefix(m, "image/") || is("png", "jpg", "jpeg", "gif", "webp", "heic", "avif", "bmp", "svg"):
		return "file-image"
	case strings.HasPrefix(m, "audio/") || is("mp3", "m4a", "wav", "ogg", "flac", "aac"):
		return "file-audio"
	case strings.HasPrefix(m, "video/") || is("mp4", "mov", "webm", "mkv", "avi"):
		return "file-video"
	case has("zip", "gzip", "x-7z", "x-rar", "x-tar", "compressed") || is("zip", "gz", "tgz", "7z", "rar", "tar"):
		return "file-archive"
	case m == "text/csv" || has("spreadsheet", "excel") || is("csv", "xls", "xlsx", "ods", "numbers"):
		return "file-sheet"
	case has("msword", "wordprocessing", "opendocument.text", "rtf") || is("doc", "docx", "odt", "rtf", "pages"):
		return "file-doc"
	case strings.HasPrefix(m, "text/") || is("txt", "md", "log", "json", "xml"):
		return "file-text"
	}
	return "file"
}

// profile is «Профиль»: only the warning of the last save.
func profile(t tr, v View) (tabwire.TabSection, bool) {
	if len(v.Trimmed) == 0 {
		return tabwire.TabSection{}, false
	}
	return tabwire.TabSection{ID: SectionProfile, Title: t.s("sec.profile"),
		Rows: []tabwire.TabRow{{ID: RowTrimmed, Title: t.s("profile.trimmed"),
			Lead: &contract.TabLead{Symbol: "attention", Tone: contract.ToneWarning}}},
		Footer: clipped(t.s("profile.trimmed.footer", strings.Join(v.Trimmed, ", ")), contract.TabMaxFooter)}, true
}

// sites is «Сайты»: the sites the profile keeps, with monograms, three and then «Показать все».
func sites(t tr, v View) tabwire.TabSection {
	sec := tabwire.TabSection{ID: SectionSites, Title: t.s("sec.sites"), Preview: 3}
	for _, d := range v.Sites[:min(len(v.Sites), MaxSiteRows)] {
		lead := &contract.TabLead{Monogram: Monogram(d), Key: clipped(d, contract.TabMaxLeadKey)}
		if !named(d) {
			lead = &contract.TabLead{Symbol: "globe", Tone: contract.ToneNeutral} // «19» says nothing of 192.0.2.80
		}
		sec.Rows = append(sec.Rows, tabwire.TabRow{ID: SiteRow(d), Title: d, Lead: lead,
			Actions: []tabwire.TabAction{{ID: ActClear, Title: t.s("act.clear"), Style: contract.ActionDestructive,
				Confirm: t.s("confirm.clear"), Icon: "trash"}}})
	}
	if len(sec.Rows) == 0 {
		sec.Rows = []tabwire.TabRow{{ID: RowNoSites, Title: t.s("sites.none"),
			Lead: &contract.TabLead{Symbol: "globe", Tone: contract.ToneNeutral}}}
		// The footer says what the list waits for now: the browser's first stop, the stop of the running one (sites
		// it opens show only once a save found their data), or, with a profile saved, that no site keeps anything.
		switch {
		case v.State == "running" || v.State == "stopping":
			sec.Footer = t.s("sites.none.running")
		case v.HasProfile:
			sec.Footer = t.s("sites.none.saved")
		default:
			sec.Footer = t.s("sites.none.footer")
		}
	}
	if len(v.PendingClears) > 0 {
		sec.Footer = clipped(t.s("sites.pending", strings.Join(v.PendingClears, ", ")), contract.TabMaxFooter)
	}
	return sec
}

// named says whether a site is a domain name a monogram can stand for: not an IP address, not localhost or another
// single-label local host.
func named(site string) bool {
	h := strings.Trim(site, "[]")
	return net.ParseIP(h) == nil && strings.Contains(h, ".") && !strings.HasSuffix(h, ".local") &&
		!strings.HasSuffix(h, ".localhost")
}

// Monogram is a site's monogram: the first two letters or digits of its first label, upper-cased ("SH" for
// shop.example.net); "?" for none.
func Monogram(domain string) string {
	label, _, _ := strings.Cut(strings.TrimPrefix(domain, "xn--"), ".")
	var out []rune
	for _, r := range label {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			out = append(out, unicode.ToUpper(r))
			if len(out) == 2 {
				break
			}
		}
	}
	if len(out) == 0 {
		return "?"
	}
	return string(out)
}

// reset is the reset in a section of its own, after «Сайты»: never hidden behind «Показать все». Without a profile
// there is nothing to reset.
func reset(t tr, v View) (tabwire.TabSection, bool) {
	if !v.HasProfile && len(v.Sites) == 0 {
		return tabwire.TabSection{}, false
	}
	return tabwire.TabSection{ID: SectionReset, Footer: t.s("reset.footer"), Rows: []tabwire.TabRow{{ID: RowReset,
		Title: t.s("reset"), Lead: &contract.TabLead{Symbol: "reset", Tone: contract.ToneDanger}, Tap: ActReset,
		Actions: []tabwire.TabAction{{ID: ActReset, Title: t.s("act.reset"), Style: contract.ActionDestructive,
			Confirm: t.s("confirm.reset"), Icon: "reset"}}}}}, true
}

// Page is the page of a row with page: true, or false when the row has none for v.
func Page(v View, section, row string) (tabwire.TabPage, bool) {
	t := tr{lang: v.Lang, now: v.Now}
	switch {
	case section == SectionVault && row == RowPairing && v.Vault.State == "pairing" && v.Vault.Phase != "confirm":
		code := strings.ReplaceAll(v.Vault.Code, " ", "")
		return tabwire.TabPage{Version: contract.TabDocumentVersion, Title: t.s("pair.title"),
			Subtitle: t.n("pair.valid", t.minutesLeft(v.Vault.ExpiresAt)),
			Lead:     &contract.TabLead{Symbol: "qrcode", Tone: contract.ToneAccent},
			Blocks: []tabwire.TabBlock{
				{Type: tabwire.BlockQR, Title: t.s("pair.qr"), Text: code, Caption: v.Vault.Code},
				{Type: tabwire.BlockSteps, Title: t.s("pair.steps"),
					Steps: []string{t.s("pair.step1"), t.s("pair.step2"), t.s("pair.step3")},
					Phone: &tabwire.TabBlockPhone{Steps: []string{t.s("pair.phone1"), t.s("pair.phone2"),
						t.s("pair.phone3")}}},
			},
			Actions: []tabwire.TabAction{{ID: ActCancel, Title: t.s("act.cancel"), Style: contract.ActionDestructive}}}, true
	case section == SectionVault && row == RowPaired && v.Vault.State == "paired":
		// The connection's name as Vault shows it, «Браузер (Alice)», never the receiver's id («browser»).
		name := t.s("title")
		if p := strings.TrimSpace(v.PersonName); p != "" {
			name = clipped(t.s("vault.receiver", p), contract.TabMaxFactValue)
		}
		facts := []tabwire.TabFact{{Label: t.s("fact.connection"), Value: name}}
		if v.Vault.Fingerprint != "" {
			facts = append(facts, tabwire.TabFact{Label: t.s("fact.browser_key"), Value: v.Vault.Fingerprint, Mono: true})
		}
		if v.Vault.DeviceFingerprint != "" {
			facts = append(facts, tabwire.TabFact{Label: t.s("fact.phone"), Value: v.Vault.DeviceFingerprint,
				Mono: true})
		}
		if !v.Vault.CheckedAt.IsZero() {
			facts = append(facts, tabwire.TabFact{Label: t.s("fact.checked"), Value: t.ago(v.Vault.CheckedAt)})
		}
		return tabwire.TabPage{Version: contract.TabDocumentVersion, Title: t.s("vault.connected"),
			Lead: &contract.TabLead{Symbol: "done", Tone: contract.ToneSuccess},
			Blocks: []tabwire.TabBlock{{Type: contract.BlockFacts, Facts: facts},
				{Type: contract.BlockText, Text: t.s("conn.text")}},
			Actions: []tabwire.TabAction{unpair(t)}}, true
	}
	return tabwire.TabPage{}, false
}

// Find gives the action the document (or page p) offers on (section, row): the server's authorization of a tab
// action. The attention card's action is a document action: section and row empty.
func Find(doc tabwire.TabDocument, section, row, action string) (tabwire.TabAction, bool) {
	if section == "" && row == "" {
		if a := doc.Attention; a != nil && a.Action.ID == action {
			return a.Action, true
		}
		for _, a := range doc.Actions {
			if a.ID == action {
				return a, true
			}
		}
		return tabwire.TabAction{}, false
	}
	for _, s := range doc.Sections {
		if s.ID != section {
			continue
		}
		for _, r := range s.Rows {
			if r.ID != row {
				continue
			}
			for _, a := range r.Actions {
				if a.ID == action {
					return a, true
				}
			}
		}
	}
	return tabwire.TabAction{}, false
}

// HasAction reports whether doc offers action on (section, row).
func HasAction(doc tabwire.TabDocument, section, row, action string) bool {
	_, ok := Find(doc, section, row, action)
	return ok
}

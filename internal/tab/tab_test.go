package tab_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/browser/internal/i18n"
	"github.com/devXpro/browser/internal/tab"
	"github.com/devXpro/browser/internal/tabwire"
)

// now is the mockups' «now»: Tue 22 Dec 2026, 12:20 Europe/Warsaw.
var now = time.Date(2026, 12, 22, 11, 20, 0, 0, time.UTC)

// at is a Warsaw clock time of the mockups' day.
func at(hh, mm int) time.Time { return time.Date(2026, 12, 22, hh-1, mm, 0, 0, time.UTC) }

const live = "l-4f1c9a2e7b3d6085"

func mockFiles() []tab.File {
	const kb, mb = 1 << 10, 1 << 20
	f := func(id, name, mime string, size int64, created time.Time) tab.File {
		return tab.File{ID: id, Name: name, Mime: mime, Size: size, Created: created,
			Download: "https://hub.example.net/api/browser/public/d/tok-" + id + "/f"}
	}
	shared := f("f-0000000000000001", "Билеты Wrocław–Kraków.pdf", "application/pdf", 248*kb, now.Add(-2*time.Hour))
	shared.Link = "https://hub.example.net/api/browser/public/f/QJ4mZ0pXQJ4mZ0pXQJ4mZ0/tickets.pdf"
	return []tab.File{shared,
		f("f-0000000000000002", "Счёт 12-2026.pdf", "application/pdf", 96*kb, now.Add(-22*time.Hour)),
		f("f-0000000000000003", "Витрина.png", "image/png", 1468006, now.Add(-21*time.Hour)),
		f("f-0000000000000004", "Выписка-ноябрь.csv", "text/csv", 18*kb, now.Add(-3*24*time.Hour)),
		f("f-0000000000000005", "Заказы-2026.zip", "application/zip", 3355443, now.Add(-27*24*time.Hour)),
		f("f-0000000000000006", "Договор аренды.docx",
			"application/vnd.openxmlformats-officedocument.wordprocessingml.document", 41*kb, now.Add(-5*24*time.Hour)),
		f("f-0000000000000007", "Чек.txt", "text/plain", 2*kb, now.Add(-6*24*time.Hour)),
	}
}

var mockSites = []string{"shop.example.net", "mail.example.net", "tickets.example.net", "bank.example.net",
	"maps.example.net", "news.example.net", "forum.example.net", "video.example.net", "cloud.example.net",
	"travel.example.net"}

// states are the mockups' screens (FORKS.md Part B) as views.
func states(lang string) map[string]tab.View {
	// Vault names the receiver "browser" (its id); the page shows «Браузер (Alice)» from the person's name.
	paired := tab.Vault{State: "paired", Name: "browser", Fingerprint: "YWKM KTLR HZN7 PWC2",
		DeviceFingerprint: "B3DF 6SAX B3X2 OPHT", Online: true, CheckedAt: now.Add(-2 * time.Minute)}
	running := tab.View{Now: now, Lang: lang, PersonName: "Alice", State: "running", StartedAt: at(12, 10),
		HoldUntil: at(13, 0), URL: "https://shop.example.net/login?next=/cart", Vault: paired, Files: mockFiles(),
		FilesUsed: 5243000, FilesCap: 1 << 30, HasProfile: true, Sites: mockSites,
		Trimmed: []string{"ads.example.net", "cdn.example.net"}}
	handoff := running
	handoff.LiveSession, handoff.LiveKind, handoff.LiveState, handoff.LiveSince = live, tab.KindHandoff, "waiting",
		at(12, 18)
	handoff.LiveReason = "Решите капчу на shop.example.net и нажмите „Готово“"
	plain := running
	plain.Trimmed = nil
	restarted := plain
	restarted.RestartReason = "memory"
	restarted.NotReopened = []string{"https://tickets.example.net/booking/step-3?x=1", "https://mail.example.net/inbox"}
	queued := tab.View{Now: now, Lang: lang, State: "queued", Position: 2, Vault: paired, Files: mockFiles(),
		FilesUsed: 5243000, FilesCap: 1 << 30, HasProfile: true, Sites: mockSites}
	empty := tab.View{Now: now, Lang: lang, State: "stopped", FilesCap: 1 << 30}
	ended := plain
	ended.State, ended.Ended, ended.EndedAt = "stopped", "idle", at(10, 20)
	pairing := plain
	pairing.Vault = tab.Vault{State: "pairing", Code: "K7QX M2PA R9TD W4HE", Phase: "scan",
		ExpiresAt: now.Add(9 * time.Minute)}
	approve := plain
	approve.Vault = tab.Vault{State: "pairing", Code: "K7QX M2PA R9TD W4HE", Phase: "confirm",
		ExpiresAt: now.Add(9 * time.Minute)}
	screen := plain
	screen.LiveSession, screen.LiveKind, screen.LiveState, screen.LiveSince = live, tab.KindPerson, "viewing", now
	incognito := plain
	incognito.Incognito = true
	tunnel := queued
	tunnel.TunnelChanging = true
	denied := empty
	denied.Vault = tab.Vault{State: "unpaired", LastError: "pair_denied"}
	starting := empty
	starting.State = "starting"
	stopping := plain
	stopping.State = "stopping"
	// R6 #11 and #6: sites on addresses and local hosts; a stopped browser whose saved profile keeps no site.
	addresses := plain
	addresses.Sites = []string{"192.0.2.80", "shop.example.net", "localhost", "printer.local"}
	nothingKept := ended
	nothingKept.Sites = nil
	return map[string]tab.View{
		"B01-handoff": handoff, "B02-running": plain, "B03-queued": queued, "B04-restarted": restarted,
		"B10-empty": empty, "B11-ended": ended, "B08-vault-pair": pairing, "vault-approve": approve,
		"screen-open": screen, "incognito": incognito, "queued-tunnel": tunnel, "vault-denied": denied,
		"starting": starting, "stopping": stopping, "sites-addresses": addresses, "sites-nothing-kept": nothingKept,
	}
}

// Every document and page the tab can build, in every language, passes the hub's checks as far as the module can
// make them (tabwire.CheckDocument); TAB_SHOTS=<dir> writes them there as JSON, for the renderers' screenshots.
func TestDocumentsFollowTheContract(t *testing.T) {
	shots := os.Getenv("TAB_SHOTS")
	for _, lang := range i18n.Languages {
		for name, v := range states(lang) {
			doc := tab.Document(v)
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := tabwire.CheckDocument(raw); err != nil {
				t.Errorf("%s %s: %v\n%s", lang, name, err, raw)
				continue
			}
			pages := map[string]tabwire.TabPage{}
			for _, s := range doc.Sections {
				for _, r := range s.Rows {
					if !r.Page {
						continue
					}
					page, ok := tab.Page(v, s.ID, r.ID)
					if !ok {
						t.Errorf("%s %s: row %s/%s says page but has none", lang, name, s.ID, r.ID)
						continue
					}
					praw, _ := json.Marshal(page)
					if err := tabwire.CheckPage(praw); err != nil {
						t.Errorf("%s %s: page %s/%s: %v", lang, name, s.ID, r.ID, err)
					}
					pages[s.ID+"-"+r.ID] = page
				}
			}
			if shots != "" && (lang == "ru" || lang == "en") {
				write(t, filepath.Join(shots, lang, name+".json"), doc)
				for id, p := range pages {
					write(t, filepath.Join(shots, lang, name+".page-"+id+".json"), p)
				}
			}
		}
	}
}

func write(t *testing.T, path string, v any) {
	t.Helper()
	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil { //nolint:gosec // G703: the test's own TAB_SHOTS dir
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: the test's own TAB_SHOTS dir
		t.Fatal(err)
	}
}

// plain is s with its no-break spaces and word joiners as the eye reads them.
func plain(s string) string { return strings.NewReplacer("\u00a0", " ", "\u2060", "").Replace(s) }

func section(t *testing.T, doc tabwire.TabDocument, id string) tabwire.TabSection {
	t.Helper()
	for _, s := range doc.Sections {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no section %s", id)
	return tabwire.TabSection{}
}

// B01, word for word as the mockup (FORKS.md Part B, the picks BA1, BB2, BC1).
func TestTheHandoffScreenReadsAsTheMockup(t *testing.T) {
	doc := tab.Document(states("ru")["B01-handoff"])
	a := doc.Attention
	if a == nil || a.Title != "Решите капчу на shop.example.net и нажмите „Готово“" ||
		plain(a.Subtitle) != "Просьба ассистента · с 12:18" || a.Tone != "warning" ||
		a.Action.Title != "Открыть экран браузера" || a.Action.Icon != "screen" || a.Action.Live != live {
		t.Fatalf("attention: %+v", a)
	}
	var ids []string
	for _, s := range doc.Sections {
		ids = append(ids, s.ID)
	}
	if got := strings.Join(ids, ","); got != "session,files,profile,sites,reset,vault" {
		t.Fatalf("sections: %s", got)
	}
	ses := section(t, doc, "session")
	r := ses.Rows[0]
	if ses.Title != "Сессия" || r.Title != "Работает · shop.example.net" ||
		plain(r.Subtitle) != "с 12:10 · не закроется до 13:00" || r.Badge != nil || r.Lead.Symbol != "play" ||
		r.Lead.Tone != "success" {
		t.Fatalf("session: %+v", ses)
	}
	if len(r.Actions) != 2 || r.Actions[0].Title != "Открыть экран браузера" || !r.Actions[0].Plain() ||
		r.Actions[1].Title != "Завершить" || r.Actions[1].Icon != "power" || r.Actions[1].Style != "destructive" ||
		r.Actions[1].Confirm != "Завершить сессию? Профиль сохранится." {
		t.Fatalf("session menu: %+v", r.Actions)
	}
	files := section(t, doc, "files")
	if files.Search != "Поиск по файлам" || files.Preview != 3 || len(files.Rows) != 7 ||
		plain(files.Footer) != "7 файлов · 5,0 МБ из 1 ГБ. Файлы без ссылки удаляются через 30 дней после загрузки." {
		t.Fatalf("files: %q %d %q", files.Search, files.Preview, files.Footer)
	}
	want := []struct{ meta, lead, badge string }{
		{"248 КБ · 2 ч назад", "file-pdf", "по ссылке"}, {"96 КБ · вчера", "file-pdf", ""},
		{"1,4 МБ · вчера", "file-image", ""}, {"18 КБ · 3 дня назад", "file-sheet", ""},
		{"3,2 МБ · 27 дней назад", "file-archive", "ещё 3 дня"}, {"41 КБ · 5 дней назад", "file-doc", ""},
		{"2 КБ · 6 дней назад", "file-text", ""},
	}
	for i, w := range want {
		r := files.Rows[i]
		badge := ""
		if r.Badge != nil {
			badge = r.Badge.Text
		}
		if plain(r.Subtitle) != w.meta || r.Lead.Symbol != w.lead || badge != w.badge {
			t.Errorf("file %d: %q %s %q", i, r.Subtitle, r.Lead.Symbol, badge)
		}
	}
	var menu []string
	for _, a := range files.Rows[0].Actions {
		menu = append(menu, a.Title)
	}
	if got := strings.Join(menu, ","); plain(got) != "Скачать,Скопировать ссылку,Закрыть доступ,Удалить" {
		t.Fatalf("the shared file's menu: %s", got)
	}
	if dl := files.Rows[0].Actions[0]; dl.URL != files.Rows[0].Actions[1].Copy || dl.Icon != "download" {
		t.Fatalf("a shared file downloads by its link: %+v", dl)
	}
	menu = nil
	for _, a := range files.Rows[1].Actions {
		menu = append(menu, a.Title)
	}
	if got := strings.Join(menu, ","); plain(got) != "Скачать,Поделиться на 24 ч,Удалить" ||
		!strings.Contains(files.Rows[1].Actions[0].URL, "/public/d/") {
		t.Fatalf("a file nobody shares: %s %+v", got, files.Rows[1].Actions)
	}
	prof := section(t, doc, "profile")
	if len(prof.Rows) != 1 || prof.Rows[0].Title != "Часть данных не сохранилась" ||
		prof.Footer != "Последнее сохранение пропустило ads.example.net, cdn.example.net: слишком много данных." {
		t.Fatalf("profile: %+v", prof)
	}
	sites := section(t, doc, "sites")
	if sites.Preview != 3 || len(sites.Rows) != 10 || sites.Rows[0].Lead.Monogram != "SH" ||
		sites.Rows[1].Lead.Monogram != "MA" || sites.Rows[0].Actions[0].Title != "Очистить данные" {
		t.Fatalf("sites: %+v", sites.Rows[:2])
	}
	reset := section(t, doc, "reset")
	if reset.Title != "" || reset.Rows[0].Title != "Сбросить профиль" || reset.Rows[0].Tap != "reset" ||
		reset.Rows[0].Lead.Tone != "danger" || reset.Footer != "Удалит все cookies, входы и данные сайтов браузера." {
		t.Fatalf("reset: %+v", reset)
	}
	vault := section(t, doc, "vault")
	v := vault.Rows[0]
	if v.Title != "Подключён к Сейфу" || plain(v.Subtitle) != "Проверено 2 мин назад" || v.Badge == nil ||
		v.Badge.Text != "на связи" || !v.Page {
		t.Fatalf("vault: %+v", v)
	}
}

// The other screens of Part B.
func TestTheOtherStatesReadAsTheMockups(t *testing.T) {
	st := states("ru")
	row := func(name, sec string) (tabwire.TabSection, tabwire.TabRow) {
		s := section(t, tab.Document(st[name]), sec)
		return s, s.Rows[0]
	}
	if doc := tab.Document(st["B02-running"]); doc.Attention != nil || doc.Sections[0].Rows[0].Actions[0].Live != "" {
		t.Fatal("no hand-off: no card, and «Открыть экран браузера» is a post that opens one")
	}
	s, r := row("B03-queued", "session")
	if r.Title != "Ждёт свободного браузера" || r.Subtitle != "№2 в очереди" || r.Lead.Symbol != "clock" ||
		r.Lead.Tone != "neutral" || s.Footer != "Все браузеры заняты. Ваш запустится, когда освободится место." {
		t.Fatalf("queued: %+v %q", r, s.Footer)
	}
	s, _ = row("B04-restarted", "session")
	if len(s.Rows) != 1 || s.Rows[0].Lead.Tone != "warning" ||
		plain(s.Footer) != "Браузер перезапускался. Не хватило памяти. Снова открыты только вкладки ассистента. Не открылись: "+
			"tickets.example.net, mail.example.net." { // hosts only, never a page's own path (SR3 I5)
		t.Fatalf("restarted: %+v %q", s.Rows, s.Footer)
	}
	s, r = row("B10-empty", "session")
	if r.Title != "Не запущен" || r.Lead.Symbol != "moon" || s.Footer != "Ассистент запустит его, когда понадобится браузер." {
		t.Fatalf("empty: %+v", r)
	}
	doc := tab.Document(st["B10-empty"])
	for _, id := range []string{"profile", "reset"} {
		for _, x := range doc.Sections {
			if x.ID == id {
				t.Fatalf("an empty tab has %s", id)
			}
		}
	}
	if f := section(t, doc, "files"); f.Rows[0].Title != "Загрузок пока нет" || f.Search != "" ||
		f.Footer != "Файлы, которые скачает браузер, видите только вы. Они хранятся 30 дней, если ими не поделиться." {
		t.Fatalf("no files: %+v", f)
	}
	if x := section(t, doc, "sites"); x.Rows[0].Title != "Пока ничего не сохранено" || x.Rows[0].Lead.Symbol != "globe" {
		t.Fatalf("no sites: %+v", x)
	}
	if x := section(t, doc, "vault"); x.Rows[0].Title != "Подключить к Сейфу" || x.Rows[0].Tap != "pair" ||
		x.Footer != "Ассистенты смогут входить на сайты с вашими логинами из Сейфа, не видя паролей." {
		t.Fatalf("vault not connected: %+v", x)
	}
	s, r = row("B11-ended", "session")
	if plain(r.Subtitle) != "остановлен в 10:20" || s.Footer != "Остановлен после 5 минут без дела. Профиль сохранён." {
		t.Fatalf("ended: %q %q", r.Subtitle, s.Footer)
	}
	s, r = row("B08-vault-pair", "vault")
	if r.Title != "Код для Сейфа" || plain(r.Subtitle) != "ещё 9 мин" || !r.Page ||
		s.Footer != "Откройте код и отсканируйте его в Сейфе на iPhone." || s.Phone == nil ||
		s.Phone.Footer != "Откройте код, скопируйте его и вставьте в Сейфе: «Новое подключение»." {
		t.Fatalf("pairing: %+v %q %+v", r, s.Footer, s.Phone)
	}
	page, ok := tab.Page(st["B08-vault-pair"], "vault", "pairing")
	if !ok || page.Title != "Подключение к Сейфу" || plain(page.Subtitle) != "Код действует ещё 9 мин" ||
		page.Blocks[0].Type != "qr" || page.Blocks[0].Text != "K7QXM2PAR9TDW4HE" ||
		page.Blocks[0].Caption != "K7QX M2PA R9TD W4HE" || page.Blocks[0].Title != "Введите или отсканируйте в Сейфе" ||
		page.Blocks[1].Type != "steps" || page.Blocks[1].Title != "Как подключить" || len(page.Blocks[1].Steps) != 3 ||
		page.Blocks[1].Phone == nil || page.Blocks[1].Phone.Steps[0] != "Скопируйте код." ||
		page.Actions[0].Title != "Отменить" {
		t.Fatalf("pairing page: %+v", page)
	}
	page, ok = tab.Page(st["B02-running"], "vault", "paired")
	if !ok || page.Title != "Подключён к Сейфу" || page.Subtitle != "" || page.Badge != nil ||
		len(page.Blocks[0].Facts) != 4 || !page.Blocks[0].Facts[1].Mono || page.Blocks[0].Facts[1].Label != "Ключ браузера" ||
		plain(page.Blocks[0].Facts[3].Value) != "2 мин назад" || page.Actions[0].Title != "Отключить" ||
		page.Blocks[0].Facts[0].Value != "Браузер (Alice)" {
		t.Fatalf("connected page: %+v", page)
	}
	_, r = row("vault-approve", "vault")
	if r.Title != "Подтвердите на iPhone" || r.Lead.Symbol != "faceid" {
		t.Fatalf("approve: %+v", r)
	}
	// The person's own screen: no card; the menu posts, and the post gives the same screen while it is open (never
	// an id drawn before it closed).
	if doc := tab.Document(st["screen-open"]); doc.Attention != nil || !doc.Sections[0].Rows[0].Actions[0].Plain() ||
		doc.RefreshAfter != 15 {
		t.Fatalf("screen open: %+v", doc.Sections[0].Rows[0].Actions)
	}
}

// The session section has one row and a footer in every state: what the browser does changes its words, and nothing
// below it moves but for the attention card, which alone comes in above the list.
func TestTheSessionSectionKeepsItsShape(t *testing.T) {
	for _, lang := range i18n.Languages {
		for name, v := range states(lang) {
			doc := tab.Document(v)
			if s := doc.Sections[0]; s.ID != "session" || len(s.Rows) != 1 || s.Footer == "" || s.Rows[0].Lead == nil {
				t.Errorf("%s %s: the first section %+v", lang, name, s)
			}
			if doc.Sections[1].ID != "files" {
				t.Errorf("%s %s: %s comes in under the session", lang, name, doc.Sections[1].ID)
			}
			if (doc.Attention != nil) != (name == "B01-handoff") {
				t.Errorf("%s %s: attention %+v", lang, name, doc.Attention)
			}
		}
	}
}

// The English copy of the same screens (FORKS.md "Copy", EN).
func TestTheEnglishCopy(t *testing.T) {
	doc := tab.Document(states("en")["B01-handoff"])
	r := section(t, doc, "session").Rows[0]
	if plain(doc.Attention.Subtitle) != "Your assistant's request · since 12:18" ||
		doc.Attention.Action.Title != "Open browser screen" || r.Title != "Running · shop.example.net" ||
		plain(r.Subtitle) != "since 12:10 · stays open until 13:00" {
		t.Fatalf("en: %+v %+v", doc.Attention, r)
	}
	files := section(t, doc, "files")
	if files.Search != "Search files" || files.Rows[0].Badge.Text != "shared" || files.Rows[4].Badge.Text != "3 days left" ||
		plain(files.Footer) != "7 files · 5.0 MB of 1 GB. Files without a link are deleted 30 days after the download." {
		t.Fatalf("en files: %q %q", files.Search, files.Footer)
	}
}

func TestActionsAreFoundOnlyWhereOffered(t *testing.T) {
	doc := tab.Document(states("en")["B01-handoff"])
	for _, c := range []struct {
		section, row, action string
		want                 bool
	}{
		{"", "", tab.ActScreen, true},
		{tab.SectionSession, tab.RowState, tab.ActEnd, true},
		{tab.SectionSession, tab.RowState, tab.ActOpen, true},
		{tab.SectionSession, tab.RowState, tab.ActLeave, false},
		{tab.SectionVault, tab.RowPaired, tab.ActUnpair, true},
		{tab.SectionVault, tab.RowPair, tab.ActPair, false},
		{tab.SectionFiles, "f-0000000000000001", tab.ActUnpublish, true},
		{tab.SectionFiles, "f-0000000000000001", tab.ActPublish, false},
		{tab.SectionFiles, "f-0000000000000002", tab.ActPublish, true},
		{tab.SectionFiles, "f-9999999999999999", tab.ActDelete, false},
		{tab.SectionSites, tab.SiteRow("shop.example.net"), tab.ActClear, true},
		{tab.SectionReset, tab.RowReset, tab.ActReset, true},
		{"", "", tab.ActEnd, false},
	} {
		if got := tab.HasAction(doc, c.section, c.row, c.action); got != c.want {
			t.Errorf("%s/%s/%s: %t", c.section, c.row, c.action, got)
		}
	}
	if a, _ := tab.Find(doc, "", "", tab.ActScreen); a.Plain() {
		t.Fatal("the card's action is a live action, never posted")
	}
	if _, ok := tab.Page(states("en")["B02-running"], tab.SectionVault, tab.RowPairing); ok {
		t.Fatal("a page for a pairing that is not in progress")
	}
	if d, ok := tab.SiteOf(tab.SiteRow("example.com")); !ok || d != "example.com" {
		t.Fatal("site rows")
	}
}

func TestTheLargestDocumentFits(t *testing.T) {
	v := tab.View{Now: now, Lang: "ru", State: "running", StartedAt: now, URL: "https://example.com/",
		LiveSession: live, LiveKind: tab.KindHandoff, LiveState: "waiting", LiveReason: strings.Repeat("字", 300),
		FilesCap: 1 << 30, RestartReason: "crash", Notes: []string{"note.quota", "note.too_large"}}
	for i := range 20 {
		v.NotReopened = append(v.NotReopened, "https://"+strings.Repeat("u", 60)+".example.com/"+strings.Repeat("p", 200))
		_ = i
	}
	for i := range 1000 {
		v.Files = append(v.Files, tab.File{ID: fmt.Sprintf("f-%016x", i), Name: strings.Repeat("字", 300) + ".pdf",
			Mime: "application/pdf", Created: now, Link: "https://hub.example.net/api/browser/public/f/" +
				strings.Repeat("A", 22) + "/" + strings.Repeat("x", 100) + ".pdf"})
	}
	for i := range 50 { // the most site clears that may wait (SR1 L8): the footer that lists them is clipped
		v.PendingClears = append(v.PendingClears, fmt.Sprintf("%s%03d.example.com", strings.Repeat("p", 60), i))
	}
	for i := range 200 {
		v.Sites = append(v.Sites, fmt.Sprintf("%s%03d.example.com", strings.Repeat("s", 60), i))
		v.Trimmed = append(v.Trimmed, v.Sites[i])
	}
	raw, _ := json.Marshal(tab.Document(v))
	if len(raw) > contract.TabMaxDocumentBytes {
		t.Fatalf("the document is %d bytes", len(raw))
	}
	if err := tabwire.CheckDocument(raw); err != nil {
		t.Fatal(err)
	}
	// Unshared files carry a download link of up to a few hundred characters each.
	for i := range v.Files {
		v.Files[i].Link, v.Files[i].Download = "", "https://hub.example.net/api/browser/public/d/"+
			strings.Repeat("A", 400)+"/"+strings.Repeat("x", 100)+".pdf"
	}
	raw, _ = json.Marshal(tab.Document(v))
	if len(raw) > contract.TabMaxDocumentBytes {
		t.Fatalf("the document with download links is %d bytes", len(raw))
	}
}

// The tab says how the last session ended, saved or not (R4-I2).
func TestEndedWords(t *testing.T) {
	for _, tc := range []struct {
		v    tab.View
		want string
	}{
		{tab.View{Now: now, Lang: "en", State: "stopped", Ended: "memory", EndedAt: now, FilesCap: 1 << 30},
			"The browser ran out of memory and was stopped. Session saved."},
		{tab.View{Now: now, Lang: "en", State: "stopped", Ended: "idle", EndedAt: now, EndedUnsaved: true,
			FilesCap: 1 << 30}, "could not be saved"},
		{tab.View{Now: now, Lang: "ru", State: "stopped", Ended: "released", EndedBy: "admin", EndedAt: now,
			FilesCap: 1 << 30}, "Администратор остановил браузер. Профиль сохранён."},
		// R7 m2: who stopped it, never «Остановлен.» under «остановлен в 11:51»; nobody known: the profile alone.
		{tab.View{Now: now, Lang: "ru", State: "stopped", Ended: "stopped", EndedBy: "assistant", EndedAt: now,
			FilesCap: 1 << 30}, `"footer":"Ассистент остановил браузер. Профиль сохранён."`},
		{tab.View{Now: now, Lang: "ru", State: "stopped", Ended: "stopped", EndedBy: "person", EndedAt: now,
			FilesCap: 1 << 30}, `"footer":"Вы остановили браузер. Профиль сохранён."`},
		{tab.View{Now: now, Lang: "ru", State: "stopped", Ended: "stopped", EndedAt: now, FilesCap: 1 << 30},
			`"footer":"Профиль сохранён."`},
		{tab.View{Now: now, Lang: "ru", State: "stopped", Ended: "deleted", EndedAt: now, FilesCap: 1 << 30},
			`"footer":"Профиль сохранён."`},
	} {
		raw, _ := json.Marshal(tab.Document(tc.v))
		if !strings.Contains(string(raw), tc.want) {
			t.Errorf("%s: %s", tc.v.Ended, raw)
		}
	}
}

func TestFileSymbolsAndMonograms(t *testing.T) {
	for _, c := range [][3]string{
		{"a.pdf", "application/octet-stream", "file-pdf"}, {"a", "image/jpeg", "file-image"},
		{"a.xlsx", "", "file-sheet"}, {"a.mp3", "", "file-audio"}, {"a.mov", "", "file-video"},
		{"a.tar.gz", "application/gzip", "file-archive"}, {"a.md", "", "file-text"}, {"a.bin", "", "file"},
	} {
		if got := tab.FileSymbol(c[0], c[1]); got != c[2] {
			t.Errorf("%s %s: %s", c[0], c[1], got)
		}
	}
	for d, want := range map[string]string{"shop.example.net": "SH", "1-2.example": "12", "-.x": "?",
		"żabka.pl": "ŻA"} {
		if got := tab.Monogram(d); got != want {
			t.Errorf("%s: %s", d, got)
		}
	}
}

// A hub on plain http (a developer's) gets no download action: the hub takes https links only, and would refuse the
// whole document.
func TestNoDownloadOverPlainHTTP(t *testing.T) {
	v := states("en")["B02-running"]
	for i := range v.Files {
		v.Files[i].Download = strings.Replace(v.Files[i].Download, "https://", "http://", 1)
		v.Files[i].Link = strings.Replace(v.Files[i].Link, "https://", "http://", 1)
	}
	doc := tab.Document(v)
	raw, _ := json.Marshal(doc)
	if err := tabwire.CheckDocument(raw); err != nil {
		t.Fatal(err)
	}
	if tab.HasAction(doc, tab.SectionFiles, v.Files[1].ID, tab.ActDownload) {
		t.Fatal("a download action over http")
	}
}

// TestR6Fixes: the built-UI review's module items (R6 #4, #6, #10, #11, #21).
func TestR6Fixes(t *testing.T) {
	st := states("ru")

	// #4: the connection page names the connection, never the receiver's id, and always says when it was checked;
	// without the person's name it is the module's own.
	v := st["B02-running"]
	v.Vault.Online = false // no browser running: nothing polls Vault now
	page, _ := tab.Page(v, "vault", "paired")
	facts := page.Blocks[0].Facts
	if facts[0].Label != "Подключение" || facts[0].Value != "Браузер (Alice)" || facts[len(facts)-1].Label != "Проверено" {
		t.Fatalf("connected page: %+v", facts)
	}
	v.PersonName = ""
	if page, _ := tab.Page(v, "vault", "paired"); page.Blocks[0].Facts[0].Value != "Браузер" {
		t.Fatalf("connection without a name: %+v", page.Blocks[0].Facts[0])
	}

	// #10, as R7 M1 has it: the meta line always carries the connection's state, the one Vault shows: «на связи»
	// while the receiver polls Vault, «не в сети» while it does not (it polls whenever the module runs).
	r := section(t, tab.Document(v), "vault").Rows[0]
	if r.Badge == nil || r.Badge.Text != "не в сети" || r.Badge.Tone != contract.ToneNeutral ||
		plain(r.Subtitle) != "Проверено 2 мин назад" {
		t.Fatalf("connected, not polling: %+v %+v", r, r.Badge)
	}
	v.Vault.Online = true
	if r := section(t, tab.Document(v), "vault").Rows[0]; r.Badge == nil || r.Badge.Text != "на связи" ||
		r.Badge.Tone != contract.ToneSuccess {
		t.Fatalf("polling: %+v", r.Badge)
	}

	// #11: an IP address or a local host gets the globe, a domain its monogram.
	v = st["B02-running"]
	v.Sites = []string{"192.0.2.80", "shop.example.net", "localhost", "[2001:db8::1]", "printer.local"}
	rows := section(t, tab.Document(v), "sites").Rows
	for i, want := range []string{"globe", "", "globe", "globe", "globe"} {
		if rows[i].Lead.Symbol != want || (want == "" && rows[i].Lead.Monogram != "SH") ||
			(want != "" && rows[i].Lead.Monogram != "") {
			t.Errorf("%s: %+v", rows[i].Title, rows[i].Lead)
		}
	}

	// #6: the empty list's footer follows the state: before the first stop, while running, after a save with nothing.
	for _, c := range []struct {
		state      string
		hasProfile bool
		want       string
	}{
		{"stopped", false, "Сайты появятся, когда браузер впервые остановится."},
		{"running", true, "Новые сайты появятся здесь после остановки браузера."},
		{"running", false, "Новые сайты появятся здесь после остановки браузера."},
		{"stopped", true, "Браузер не хранит данных ни одного сайта."},
	} {
		v := st["B11-ended"]
		v.State, v.HasProfile, v.Sites = c.state, c.hasProfile, nil
		if got := section(t, tab.Document(v), "sites").Footer; got != c.want {
			t.Errorf("%s, profile %v: %q", c.state, c.hasProfile, got)
		}
	}

	// #21: an unshared file's menu has no copy link and no stop sharing; a shared one has both.
	files := section(t, tab.Document(st["B02-running"]), "files").Rows
	ids := func(r tabwire.TabRow) string {
		var out []string
		for _, a := range r.Actions {
			out = append(out, a.ID)
		}
		return strings.Join(out, " ")
	}
	if got := ids(files[0]); got != "download copy-link unpublish delete" {
		t.Errorf("shared: %s", got)
	}
	if got := ids(files[1]); got != "download publish delete" {
		t.Errorf("unshared: %s", got)
	}
}

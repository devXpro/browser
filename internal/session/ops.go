package session

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/devXpro/browser/internal/i18n"
	"github.com/devXpro/browser/internal/origin"
	"github.com/devXpro/browser/internal/receiver"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/vaultfill"
	"github.com/devXpro/browser/internal/worker"
)

// handedOver reports whether the session's hand-off is open (the person has not pressed Done yet). While it is, no
// tool reads or acts on the page (SR1 M1): the person is acting in the live view, where they may type a card number
// or a one-time code, and an assistant's click or keystroke would get in their way. A screen the person only watches
// (KindWatch) leaves the page to the assistant.
func (m *Manager) handedOver(s *Session) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return s.Live.holds()
}

// Call runs op on the person's running browser and gives the worker's result. Navigation results and results that
// name the page update the session's URL and title.
func (m *Manager) Call(ctx context.Context, p store.Person, op string, args any) (json.RawMessage, error) {
	if strings.HasPrefix(op, worker.EnginePrefix) {
		// The fill engine's ops are the Vault fill's own (internal/vaultfill): their answers are not masked (SR-B L4).
		return nil, ErrEngineOp
	}
	s, conn, err := m.running(p)
	if err != nil {
		return nil, err
	}
	if m.handedOver(s) {
		return nil, ErrHandedOver
	}
	done, still, err := m.pageOp(ctx, s)
	if err != nil {
		return nil, err
	}
	defer done()
	res, err := conn.Call(ctx, op, args, 0)
	if serr := still(); serr != nil {
		return nil, serr // the person's screen opened meanwhile: nothing of the page they went to
	}
	if err != nil {
		return nil, err
	}
	switch op {
	case worker.OpNavigate, worker.OpBack, worker.OpForward, worker.OpReload, worker.OpTabsOpen, worker.OpTabsSelect,
		worker.OpSnapshot:
		m.notePage(s, res)
	case worker.OpDialog:
		m.mu.Lock()
		s.Dialog = nil
		m.mu.Unlock()
	}
	m.touch(s)
	return res, nil
}

func (m *Manager) touch(s *Session) {
	m.mu.Lock()
	s.LastCall = m.now()
	m.mu.Unlock()
}

// MaxScreenshot is the largest screenshot main takes from the worker.
const MaxScreenshot = 3 << 20 // base64 in an MCP answer stays well under a hub bundle's 8 MB

// Screenshot takes a JPEG of the page.
func (m *Manager) Screenshot(ctx context.Context, p store.Person, quality int) ([]byte, json.RawMessage, error) {
	s, conn, err := m.running(p)
	if err != nil {
		return nil, nil, err
	}
	if m.handedOver(s) {
		return nil, nil, ErrHandedOver
	}
	done, still, err := m.pageOp(ctx, s)
	if err != nil {
		return nil, nil, err
	}
	defer done()
	img, res, err := conn.FetchAll(ctx, worker.OpScreenshot, map[string]int{"quality": quality}, worker.KindScreenshot,
		MaxScreenshot)
	m.touch(s)
	if serr := still(); serr != nil {
		return nil, nil, serr
	}
	return img, res, err
}

// LoginPrep is what browser_login answers: the vault_login call to make.
type LoginPrep struct {
	Receiver string
	Site     string
	Target   string
}

// Errors of browser_login.
var (
	ErrNotPaired = errors.New("session: the person's browser is not connected to Vault")
	ErrWrongPage = errors.New("session: the page is not on that site")
	ErrNoTab     = errors.New("session: no tab is active")
	// ErrVaultStarting: the person's Vault connection did not poll within vaultReadyWait.
	ErrVaultStarting = errors.New("session: the browser's Vault connection is starting")
)

// Login prepares a Vault login or sign-up into the active tab of the person's browser, which must be on site's origin:
// it binds the target, the tab by its id (stable for the tab's life), for 30 minutes and gives the arguments of the
// vault_login or vault_signup call the assistant makes next.
func (m *Manager) Login(ctx context.Context, c Caller, site string) (LoginPrep, error) {
	o, err := origin.One(site)
	if err != nil {
		return LoginPrep{}, err
	}
	s, conn, err := m.running(c.P)
	if err != nil {
		return LoginPrep{}, err
	}
	if m.handedOver(s) {
		return LoginPrep{}, ErrHandedOver
	}
	done, still, err := m.pageOp(ctx, s)
	if err != nil {
		return LoginPrep{}, err
	}
	defer done()
	name, ok := m.cfg.Vault.Paired(c.P)
	if !ok {
		return LoginPrep{}, ErrNotPaired
	}
	tabs, err := vaultfill.Tabs(ctx, conn)
	if err != nil {
		return LoginPrep{}, err
	}
	i := slices.IndexFunc(tabs, func(t vaultfill.Tab) bool { return t.Active })
	if i < 0 {
		return LoginPrep{}, ErrNoTab
	}
	if origin.Of(tabs[i].URL) != o {
		return LoginPrep{}, ErrWrongPage
	}
	target := receiver.Target(s.ID, tabs[i].ID)
	if _, _, ok := receiver.ParseTarget(target); !ok {
		return LoginPrep{}, ErrNoTab
	}
	// Vault shows it as the request's agent («Агент: Браузер, по просьбе Claude»), in the language the person reads
	// the tab in.
	lang := m.lang(c.P)
	label := i18n.T(lang, "title")
	switch c.Client {
	case "claude":
		label = i18n.T(lang, "vault.agent.by", "Claude")
	case "chatgpt":
		label = i18n.T(lang, "vault.agent.by", "ChatGPT")
	}
	if err := still(); err != nil {
		return LoginPrep{}, err // the person's screen opened meanwhile: no Vault target on their page
	}
	if err := m.cfg.Vault.Bind(c.P, target, label); err != nil {
		return LoginPrep{}, err
	}
	if s.end.Err() != nil {
		// The browser began to stop meanwhile, and the stop's Deactivate may have come before this Bind: the target
		// goes again, or the always-on receiver would key it for a browser that is gone (SR4 L1). The stop ends s.end
		// before its Deactivate, so a Bind that comes after that always sees it.
		m.cfg.Vault.Deactivate(c.P)
		return LoginPrep{}, ErrStopping
	}
	m.cfg.Vault.Activate(c.P)
	// vault_login, which the assistant calls next, finds the receiver offline until its poll is up: wait for that.
	if !m.cfg.Vault.WaitReady(ctx, c.P, vaultReadyWait) {
		return LoginPrep{}, ErrVaultStarting
	}
	m.touch(s)
	return LoginPrep{Receiver: name, Site: o, Target: target}, nil
}

// Upload puts one of the person's files into a file input of the page.
func (m *Manager) Upload(ctx context.Context, p store.Person, ref, fileID string) (store.File, error) {
	s, conn, err := m.running(p)
	if err != nil {
		return store.File{}, err
	}
	if m.handedOver(s) {
		return store.File{}, ErrHandedOver
	}
	done, still, err := m.pageOp(ctx, s)
	if err != nil {
		return store.File{}, err
	}
	defer done()
	f, r, err := m.cfg.Store.OpenFile(p, fileID)
	if err != nil {
		return store.File{}, err
	}
	defer func() { _ = r.Close() }()
	var sum [32]byte
	if b, err := hex.DecodeString(f.SHA256); err == nil && len(b) == 32 {
		copy(sum[:], b)
	}
	_, err = conn.Put(ctx, worker.OpUpload, map[string]any{"ref": ref, "file": f.Name, "mime": f.Mime},
		worker.KindFile, r, f.Size, sum)
	m.touch(s)
	if serr := still(); serr != nil {
		return store.File{}, serr
	}
	return f, err
}

// MaxInline is the largest file browser_file_read gives in full.
const MaxInline = 100 << 10

// ReadFile gives a file's details and, when it is at most MaxInline, its content.
func (m *Manager) ReadFile(p store.Person, id string) (store.File, []byte, error) {
	f, err := m.cfg.Store.File(p, id)
	if err != nil {
		return store.File{}, nil, err
	}
	if f.Size > MaxInline {
		return f, nil, nil
	}
	_, r, err := m.cfg.Store.OpenFile(p, id)
	if err != nil {
		return store.File{}, nil, err
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(io.LimitReader(r, MaxInline+1))
	if err != nil {
		return store.File{}, nil, err
	}
	return f, b, nil
}

// Sites gives the sites the person's profile keeps data for (cookies, storage), as of its last save: «Сайты» is no
// browsing history, so a site the running browser opened shows only once a stop saved data of it. A clear waiting
// for the next start hides its site at once.
func (m *Manager) Sites(p store.Person) ([]store.Site, []string, error) {
	st, err := m.cfg.Store.State(p)
	if err != nil {
		return nil, nil, err
	}
	sites := slices.Clone(st.Sites)
	sites = slices.DeleteFunc(sites, func(x store.Site) bool { return slices.Contains(st.PendingClears, x.Domain) })
	slices.SortFunc(sites, func(a, b store.Site) int { return b.LastSeen.Compare(a.LastSeen) })
	return sites, st.PendingClears, nil
}

// MaxPendingClears is how many site clears may wait for the next start (SR1 L8).
const MaxPendingClears = 50

// ErrTooManyClears is a site clear when MaxPendingClears wait already.
var ErrTooManyClears = errors.New("session: too many site clears wait for the next start")

// siteDomain is the registrable domain site's origin is on (example.com for shop.example.com). A bare public suffix
// (com, co.uk, github.io) is refused: clearing it would clear every site under it (SR1 L7). An IP address and
// localhost stand for themselves.
func siteDomain(o string) (string, error) {
	host := origin.Host(o)
	if host == "localhost" || strings.HasPrefix(host, "[") || net.ParseIP(host) != nil {
		return host, nil
	}
	d, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil || d == "" {
		return "", origin.ErrInvalid
	}
	return d, nil
}

// SiteClear deletes a site's cookies and storage from the person's profile: the worker does it before the next
// launch (design §2, site.clear runs before launch). It answers the registrable domain and whether a browser runs
// now (then the clear waits for its next start).
func (m *Manager) SiteClear(p store.Person, site string) (string, bool, error) {
	o, err := origin.One(site)
	if err != nil {
		return "", false, err
	}
	d, err := siteDomain(o)
	if err != nil {
		return "", false, err
	}
	if st, err := m.cfg.Store.State(p); err == nil && len(st.PendingClears) >= MaxPendingClears &&
		!slices.Contains(st.PendingClears, d) {
		return "", false, ErrTooManyClears
	}
	m.mu.Lock()
	s := m.sessions[p]
	running := s != nil
	if s != nil {
		delete(s.sites, d)
	}
	m.mu.Unlock()
	err = m.cfg.Store.UpdateState(p, func(st *store.State) error {
		st.Sites = slices.DeleteFunc(st.Sites, func(x store.Site) bool { return x.Domain == d })
		if !slices.Contains(st.PendingClears, d) {
			st.PendingClears = append(st.PendingClears, d)
		}
		return nil
	})
	return d, running, err
}

// ProfileReset deletes the person's whole profile; a running browser is stopped first, without saving it.
func (m *Manager) ProfileReset(_ context.Context, p store.Person) (bool, error) {
	m.mu.Lock()
	s := m.sessions[p]
	m.mu.Unlock()
	if s != nil && m.handedOver(s) {
		// It would stop the browser without saving while the person acts in the live view (a payment, say).
		return true, ErrHandedOver
	}
	if s != nil {
		m.stop(context.Background(), s, EndReset, false) // its own StopWait (SR1 H2)
	}
	if err := m.cfg.Store.DeleteProfile(p); err != nil {
		return s != nil, err
	}
	return s != nil, m.cfg.Store.UpdateState(p, func(st *store.State) error {
		st.Sites, st.PendingClears = nil, nil
		return nil
	})
}

// HasProfile reports whether the person has a saved profile.
func (m *Manager) HasProfile(p store.Person) bool { return m.cfg.Store.HasProfile(p) }

// vaultReadyWait is how long browser_login waits for the person's Vault connection to poll.
const vaultReadyWait = 10 * time.Second

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/browser/internal/hubapi"
	"github.com/devXpro/browser/internal/i18n"
	"github.com/devXpro/browser/internal/receiver"
	"github.com/devXpro/browser/internal/session"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/tab"
	"github.com/devXpro/browser/internal/tabwire"
)

// noteKeys are the session's notes the tab words in the person's language; any other note is the tools' only.
var noteKeys = map[string]string{
	session.NoteTooLarge:     "note.too_large",
	session.NoteQuota:        "note.quota",
	session.NoteDiskFull:     "note.disk_full",
	session.NoteTooMany:      "note.too_many",
	session.NoteOlderProfile: "note.older",
	session.NoteNoProfile:    "note.no_profile",
}

// language is the language the hub asks the tab in (Accept-Language, one tag).
func language(r *http.Request) string { return i18n.Normalize(r.Header.Get("Accept-Language")) }

// view gathers the person's data for the tab, in lang.
func (s *server) view(p store.Person, lang string) (tab.View, error) {
	now := s.cfg.Now()
	st := s.cfg.Sessions.Status(p)
	v := tab.View{Now: now, Lang: lang, State: st.State, Position: st.Position, Incognito: st.Incognito,
		StartedAt: st.StartedAt, HoldUntil: st.HoldUntil, URL: st.URL, NotReopened: st.NotReopened,
		TunnelChanging: st.TunnelChanging}
	for _, n := range st.Notes {
		if key, ok := noteKeys[n]; ok {
			v.Notes = append(v.Notes, key)
		}
	}
	if r := st.Restart; r != nil {
		v.RestartReason = r.Reason
	}
	if e := st.Ended; e != nil {
		v.Ended, v.EndedAt, v.EndedBy = e.Reason, e.At, e.By
		v.EndedUnsaved = e.Detail == session.DetailNotSaved || e.Detail == session.DetailDiskFull
	}
	if l := st.Live; l != nil {
		v.LiveSession, v.LiveKind, v.LiveState, v.LiveReason, v.LiveSince = l.Session, l.Kind, l.State, l.Reason,
			l.Since
	}
	vs := s.cfg.Vault.Status(p)
	v.Vault = tab.Vault{State: vs.State, Code: vs.Code, Phase: vs.Phase, ExpiresAt: vs.ExpiresAt, Name: vs.Name,
		Fingerprint: vs.Fingerprint, DeviceFingerprint: vs.DeviceFingerprint, LastError: vs.LastError,
		Online: vs.Online || vs.WasOnline, CheckedAt: vs.CheckedAt}
	files, used, err := s.cfg.Store.Files(p)
	if err != nil {
		return tab.View{}, err
	}
	public := s.cfg.Tools.Issuer + "/api/" + s.cfg.Tools.Module + "/public/"
	for _, f := range files {
		tf := tab.File{ID: f.ID, Name: f.Name, Mime: f.Mime, Size: f.Size, Created: f.Created}
		if f.Link.Live(now) {
			tf.Link = public + "f/" + f.Link.Token + "/" + store.Slug(f.Name)
			tf.LinkTill = f.Link.Expires
		} else if tok, err := s.cfg.Store.DownloadToken(p, f.ID, tab.DownloadExpires(now)); err == nil {
			tf.Download = public + "d/" + tok + "/" + store.Slug(f.Name)
		}
		v.Files = append(v.Files, tf)
	}
	v.FilesUsed, v.FilesCap = used, s.cfg.Store.PersonMax()
	sites, pending, err := s.cfg.Sessions.Sites(p)
	if err != nil {
		return tab.View{}, err
	}
	for _, x := range sites {
		v.Sites = append(v.Sites, x.Domain)
	}
	v.PendingClears = pending
	if st, err := s.cfg.Store.State(p); err == nil {
		v.Trimmed = st.Trimmed
	}
	v.HasProfile = s.cfg.Sessions.HasProfile(p)
	return v, nil
}

func (s *server) document(p store.Person, lang string) (tabwire.TabDocument, error) {
	v, err := s.view(p, lang)
	if err != nil {
		return tabwire.TabDocument{}, err
	}
	return tab.Document(v), nil
}

// keepLanguage remembers the language the person reads the tab in: the hand-off's alert speaks it.
func (s *server) keepLanguage(p store.Person, lang string) {
	st, err := s.cfg.Store.State(p)
	if err != nil || st.Lang == lang {
		return
	}
	if err := s.cfg.Store.UpdateState(p, func(st *store.State) error {
		st.Lang = lang
		return nil
	}); err != nil {
		s.log.Warn("the person's language could not be kept", "error", err.Error())
	}
}

func (s *server) tab(w http.ResponseWriter, r *http.Request) {
	p, ok := person(r)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_ = s.cfg.Store.Confirm(p) // a call in the person's name: their links keep working (SR1 L12)
	lang := language(r)
	s.keepLanguage(p, lang)
	doc, err := s.document(p, lang)
	if err != nil {
		s.log.Error("the tab could not be built", "error", err.Error())
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *server) tabPage(w http.ResponseWriter, r *http.Request) {
	p, ok := person(r)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_ = s.cfg.Store.Confirm(p) // a call in the person's name: their links keep working (SR1 L12)
	lang := language(r)
	v, err := s.view(p, lang)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if c, ok := contract.ClaimsFromContext(r.Context()); ok {
		v.PersonName = c.Name // the connection page names the connection as Vault does: «Браузер (Alice)»
	}
	page, ok := tab.Page(v, r.URL.Query().Get("section"), r.URL.Query().Get("row"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "gone", "message": i18n.T(lang, "err.gone")})
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// outcome is what an action did: a toast, a live session to open, or a refusal's code and sentence.
type outcome struct {
	toast, live, code, msg string
}

func done(toast string) outcome { return outcome{toast: toast} }

func refused(code, msg string) outcome { return outcome{code: code, msg: msg} }

// tabAction runs an action of the person's tab, after finding it in the tab as it is now for them (the hub checks
// only the ids' shape).
func (s *server) tabAction(w http.ResponseWriter, r *http.Request) {
	p, ok := person(r)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_ = s.cfg.Store.Confirm(p) // a call in the person's name: their links keep working (SR1 L12)
	lang := language(r)
	var req contract.TabActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "Not an action."})
		return
	}
	doc, err := s.document(p, lang)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	a, found := tab.Find(doc, req.Section, req.Row, req.Action)
	switch {
	case !found:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "gone", "message": i18n.T(lang, "err.gone")})
		return
	case !a.Plain():
		// A copy, url or live action is the app's own: only an app that predates them posts it (UI0 §1.2).
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "update_app",
			"message": i18n.T(lang, "update_app")})
		return
	}
	// A tab action answers within the hub's 10 s: long work goes on in the background.
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	out := s.act(ctx, p, lang, req)
	if out.msg != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": out.code, "message": out.msg})
		return
	}
	doc, err = s.document(p, lang)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, tabwire.TabActionResult{Document: &doc, Toast: out.toast, Live: out.live})
}

// act runs one action.
func (s *server) act(ctx context.Context, p store.Person, lang string, req contract.TabActionRequest) outcome {
	t := func(key string) string { return i18n.T(lang, key) }
	switch req.Section {
	case tab.SectionSession:
		switch req.Action {
		case tab.ActOpen:
			return s.openScreen(ctx, p, lang)
		case tab.ActEnd:
			go func() { //nolint:gosec // G118: the stop outlives the request on purpose: the tab answers within 10 s
				sctx, cancel := context.WithTimeout(context.Background(), session.StopWait)
				defer cancel()
				_, _ = s.cfg.Sessions.Stop(sctx, p, session.StoppedByPerson)
			}()
			return done(t("toast.ending"))
		case tab.ActLeave:
			s.cfg.Sessions.LeaveQueue(p)
			return done(t("toast.left"))
		}
	case tab.SectionVault:
		switch req.Action {
		case tab.ActPair:
			err := s.cfg.Vault.StartPair(ctx, p)
			switch {
			case errors.Is(err, receiver.ErrAlreadyPaired):
				return done(t("toast.paired"))
			case errors.Is(err, receiver.ErrTooManyPairings):
				return refused("rate_limited", t("err.pair_limit"))
			case errors.Is(err, receiver.ErrBusy):
				return refused("rate_limited", t("err.vault_busy"))
			case err != nil:
				return refused("vault_unavailable", t("err.vault_unavailable"))
			}
			return done(t("toast.pair"))
		case tab.ActCancel:
			s.cfg.Vault.CancelPair(p)
			return done(t("toast.cancelled"))
		case tab.ActUnpair:
			if err := s.cfg.Vault.Unpair(ctx, p); err != nil && !errors.Is(err, receiver.ErrNotPaired) {
				return refused("failed", t("err.unpair"))
			}
			return done(t("toast.unpaired"))
		}
	case tab.SectionFiles:
		switch req.Action {
		case tab.ActPublish:
			if _, err := s.cfg.Store.Publish(p, req.Row, store.DefaultLinkTTL); err != nil {
				return refused("gone", t("err.file_gone"))
			}
			return done(t("toast.shared"))
		case tab.ActUnpublish:
			if _, err := s.cfg.Store.Unpublish(p, req.Row); err != nil {
				return refused("gone", t("err.file_gone"))
			}
			return done(t("toast.unshared"))
		case tab.ActDelete:
			if err := s.cfg.Store.DeleteFile(p, req.Row); err != nil {
				return refused("gone", t("err.file_gone"))
			}
			return done(t("toast.deleted"))
		}
	case tab.SectionSites:
		if req.Action == tab.ActClear {
			site, _ := tab.SiteOf(req.Row)
			_, _, err := s.cfg.Sessions.SiteClear(p, site)
			switch {
			case errors.Is(err, session.ErrTooManyClears):
				return refused("too_many_clears", t("err.too_many_clears"))
			case err != nil:
				return refused("failed", t("err.clear"))
			}
			return done(t("toast.cleared"))
		}
	case tab.SectionReset:
		if req.Action == tab.ActReset {
			// No profile to save: a running browser stops without it, which is quick.
			if _, err := s.cfg.Sessions.ProfileReset(ctx, p); errors.Is(err, session.ErrHandedOver) {
				return refused("waiting_for_human", t("err.reset_live"))
			} else if err != nil {
				s.log.Error("a profile reset failed", "error", err.Error())
				return refused("failed", t("err.reset"))
			}
			return done(t("toast.reset"))
		}
	}
	return refused("gone", t("err.gone"))
}

// openScreen opens the browser's screen for the person (design §7.1): the app opens the live session's viewer
// (TabActionResult.live). The toast is for an app that predates it.
func (s *server) openScreen(ctx context.Context, p store.Person, lang string) outcome {
	id, err := s.cfg.Sessions.OpenScreen(ctx, p)
	switch {
	case errors.Is(err, session.ErrTooManyLive):
		return refused("too_many", i18n.T(lang, "err.too_many_live"))
	case errors.Is(err, session.ErrNotRunning), errors.Is(err, session.ErrStarting),
		errors.Is(err, session.ErrStopping), errors.Is(err, session.ErrReconnecting):
		return refused("not_running", i18n.T(lang, "err.not_running"))
	case err != nil || !hubapi.ValidLiveID(id):
		return refused("unavailable", i18n.T(lang, "err.screen"))
	}
	return outcome{toast: i18n.T(lang, "update_app"), live: id}
}

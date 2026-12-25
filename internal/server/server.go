// Package server is the module over HTTP (family-hub docs/CONTRACT.md): health, the MCP door, the hub's /hub/v1
// endpoints (status, setup, delete, person delete, outbox, notify results, tab, usage), the hub-opened requests
// channel (amendment 1), the worker's release and the live view's WebSocket, the workers' own door, and the public sub-path
// that serves published files. Every door but health, the workers' and the public files checks the hub's signed
// identity first; the public sub-path checks X-Hub-Public.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/browser/internal/hubauth"
	"github.com/devXpro/browser/internal/hubreq"
	"github.com/devXpro/browser/internal/outbox"
	"github.com/devXpro/browser/internal/receiver"
	"github.com/devXpro/browser/internal/session"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/tools"
)

// PathRelease is the hub's release of a worker (P2).
const PathRelease = "/hub/v1/workers/{id}/release"

// PathUsage is the hub's GET of the module's bytes per account (manifest usage: true).
const PathUsage = "/hub/v1/usage"

// usageTTL is how long a usage answer is served from memory: a walk of /data at most this often.
const usageTTL = 5 * time.Minute

// Config is what the handler needs.
type Config struct {
	Verifier *contract.Verifier
	HubAuth  *hubauth.Verifier
	Requests *hubreq.Channel
	Sessions *session.Manager
	Vault    *receiver.Manager
	Store    *store.Store
	Outbox   *outbox.Store
	Tools    *tools.Service
	Log      *slog.Logger
	Now      func() time.Time
}

type server struct {
	cfg Config
	log *slog.Logger

	usageMu sync.Mutex
	usageAt time.Time
	usage   usageReport
}

// usageReport is the hub's contract.Usage (family-hub pkg/contract/usage.go), which the vendored pkg/contract does
// not have yet.
type usageReport struct {
	Accounts []accountUsage `json:"accounts"`
	Shared   int64          `json:"shared"`
}

type accountUsage struct {
	Account string `json:"account"`
	Bytes   int64  `json:"bytes"`
}

// New is the module's HTTP handler.
func New(cfg Config) http.Handler {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &server{cfg: cfg, log: cfg.Log}
	v := cfg.Verifier
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.Handle("/mcp", v.Middleware(contract.ScopeMCP)(cfg.Tools.Handler()))
	mux.Handle("GET "+contract.PathStatus, v.Middleware(contract.ScopeStatus)(http.HandlerFunc(s.status)))
	setup := v.Middleware(contract.ScopeSetup)(http.HandlerFunc(s.setup))
	mux.Handle("GET "+contract.PathSetup, setup)
	mux.Handle("PUT "+contract.PathSetup, setup)
	mux.Handle("DELETE "+contract.PathAccount, v.Middleware(contract.ScopeDelete)(http.HandlerFunc(s.deleteAccount)))
	mux.Handle("DELETE "+contract.PathPerson, v.Middleware(contract.ScopeDelete)(http.HandlerFunc(s.deletePerson)))
	ob := v.Middleware(contract.ScopeOutbox)
	mux.Handle("GET "+contract.PathOutbox, ob(http.HandlerFunc(cfg.Outbox.ServeGet)))
	mux.Handle("POST "+contract.PathOutboxAck, ob(http.HandlerFunc(cfg.Outbox.ServeAck)))
	mux.Handle("POST "+contract.PathNotifyResult, v.Middleware(contract.ScopeNotify)(http.HandlerFunc(s.notifyResult)))
	tabGuard := v.Middleware(contract.ScopeTab)
	mux.Handle("GET "+contract.PathTab, tabGuard(http.HandlerFunc(s.tab)))
	mux.Handle("POST "+contract.PathTabAction, tabGuard(http.HandlerFunc(s.tabAction)))
	mux.Handle("GET "+contract.PathTabPage, tabGuard(http.HandlerFunc(s.tabPage)))
	req := cfg.HubAuth.Middleware(hubauth.ScopeRequests)
	mux.Handle("GET "+hubreq.PathRequests, req(http.HandlerFunc(cfg.Requests.ServePoll)))
	mux.Handle("POST "+hubreq.PathResult, req(http.HandlerFunc(cfg.Requests.ServeResult)))
	mux.Handle("POST "+PathRelease, cfg.HubAuth.Middleware(hubauth.ScopeWorkers)(http.HandlerFunc(s.release)))
	mux.Handle("GET "+PathUsage, cfg.HubAuth.Middleware(hubauth.ScopeUsage)(http.HandlerFunc(s.serveUsage)))
	mux.Handle("GET "+session.PathLive, v.Middleware(session.ScopeLive)(http.HandlerFunc(cfg.Sessions.ServeLive)))
	mux.HandleFunc("GET "+session.PathWorkerConnect, cfg.Sessions.ServeWorker)
	// http.api is /api for the public sub-path only: everything else under it is verified, then 404.
	mux.Handle("/api/", v.Middleware(contract.ScopeApp)(http.HandlerFunc(notFound)))
	mux.Handle("/api/public/", v.PublicMiddleware()(http.HandlerFunc(s.public)))
	return s.guard(mux)
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "no such path"})
}

func (s *server) health(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }

// person is the verified identity's person.
func person(r *http.Request) (store.Person, bool) {
	c, ok := contract.ClaimsFromContext(r.Context())
	if !ok || c.Account == "" || c.Subject == "" {
		return store.Person{}, false
	}
	return store.Person{Acc: c.Account, ID: c.Subject}, true
}

// status is the account's (the module has no setup, so it is always configured): cheap, from memory, and about no
// person, since the hub also asks it in the background in an owner's name. healthy says whether the hub polls the
// module's requests channel, without which no browser can start.
func (s *server) status(w http.ResponseWriter, r *http.Request) {
	if _, ok := person(r); !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	polled := s.cfg.Requests.LastPoll()
	healthy := !polled.IsZero() && s.cfg.Now().Sub(polled) < 2*time.Minute
	detail := "ready"
	if !healthy {
		detail = "the hub does not run browsers for this module yet"
	}
	writeJSON(w, http.StatusOK, contract.Status{Configured: true, Healthy: healthy, Detail: detail})
}

// serveUsage is GET /hub/v1/usage: the bytes each account keeps here and the shared rest, sizes only, from memory
// for usageTTL after a walk of /data.
func (s *server) serveUsage(w http.ResponseWriter, _ *http.Request) {
	s.usageMu.Lock()
	if now := s.cfg.Now(); s.usageAt.IsZero() || now.Sub(s.usageAt) >= usageTTL {
		accounts, shared := s.cfg.Store.Usage()
		report := usageReport{Accounts: []accountUsage{}, Shared: shared}
		for _, acc := range slices.Sorted(maps.Keys(accounts)) {
			report.Accounts = append(report.Accounts, accountUsage{Account: acc, Bytes: accounts[acc]})
		}
		s.usage, s.usageAt = report, now
	}
	report := s.usage
	s.usageMu.Unlock()
	writeJSON(w, http.StatusOK, report)
}

// setup: the module has no setup fields (the Vault connection is made in the tab, where its code can show).
func (s *server) setup(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut {
		var req contract.SetupRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "not a setup request"})
			return
		}
		if len(req.Values) > 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "unknown setup key"})
			return
		}
	}
	writeJSON(w, http.StatusOK, contract.SetupState{Fields: map[string]bool{}, Configured: true})
}

// deletePerson wipes everything of one person: their session ends without saving, their queue place, profile,
// files, links, pairing (vault is told), and their outbox items.
func (s *server) deletePerson(w http.ResponseWriter, r *http.Request) {
	p, ok := person(r)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.PathValue("person") != p.ID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "the person is not sub"})
		return
	}
	if err := s.wipe(r.Context(), p); err != nil {
		s.log.Error("a person could not be deleted", "error", err.Error())
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	s.log.Info("person deleted")
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) wipe(ctx context.Context, p store.Person) error {
	ctx, cancel := context.WithTimeout(ctx, tools.CallCap) // under the hub's 90 s for the answer's headers
	defer cancel()
	s.cfg.Vault.Forget(ctx, p)
	s.cfg.Outbox.Remove(func(it outbox.Item) bool { return it.Account == p.Acc && it.Person == p.ID })
	return s.cfg.Sessions.DeletePerson(ctx, p)
}

func (s *server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	c, ok := contract.ClaimsFromContext(r.Context())
	if !ok || c.Account == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s.cfg.Vault.ForgetAccount(c.Account) // pairings in progress have no state for the loop below to find (SR1 L15)
	people, err := s.cfg.Store.People(c.Account)
	if err != nil {
		s.log.Error("an account could not be read for its delete", "error", err.Error())
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	for _, p := range s.cfg.Sessions.PeopleOf(c.Account) {
		if !contains(people, p) {
			people = append(people, p)
		}
	}
	for _, p := range people {
		if err := s.wipe(r.Context(), p); err != nil {
			s.log.Error("an account's person could not be deleted", "error", err.Error())
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	s.log.Info("account deleted", "people", len(people))
	w.WriteHeader(http.StatusNoContent)
}

func contains(list []store.Person, p store.Person) bool {
	for _, x := range list {
		if x == p {
			return true
		}
	}
	return false
}

// notifyResult takes the hub's result of an alert. A person the owner left out of the module ("refused",
// "no_access") loses the capabilities the module handed out: their share links.
func (s *server) notifyResult(w http.ResponseWriter, r *http.Request) {
	p, ok := person(r)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var res contract.NotifyResult
	if err := json.NewDecoder(io.LimitReader(r.Body, contract.MaxBodyBytes)).Decode(&res); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "not a result"})
		return
	}
	if res.State == contract.ResultRefused && res.Reason == contract.RefusedNoAccess {
		if err := s.cfg.Store.UnpublishAll(p); err != nil {
			s.log.Warn("the links of a person who lost access could not be removed", "error", err.Error())
		}
		s.log.Info("a person lost access: their share links were removed")
	}
	w.WriteHeader(http.StatusNoContent)
}

// release is the hub's release of a worker (P2): 202 at once; the profile is saved and the worker deleted in the
// background, within the hub's 30 s. The identity names the worker's account and person (hubauth requires both for
// scope workers): another person's worker is a 403. The body's reason (admin, module, access, route) only words the
// end: a release saves the profile whatever it says, so a body that cannot be read is no reason not to.
func (s *server) release(w http.ResponseWriter, r *http.Request) {
	c, _ := contract.ClaimsFromContext(r.Context())
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body)
	err := s.cfg.Sessions.Release(r.PathValue("id"), store.Person{Acc: c.Account, ID: c.Subject}, body.Reason)
	switch {
	case errors.Is(err, session.ErrUnknownWorker):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown_worker", "message": "no such worker"})
		return
	case errors.Is(err, session.ErrNotTheirs):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden",
			"message": "the worker is not this person's"})
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// public serves the public sub-path: GET /api/public/f/<token>/<name>, a published file, and GET
// /api/public/d/<token>/<name>, the person's own short-lived download of a file (the tab's «Скачать»), sent as an
// attachment. Anything else, an unknown or expired token, or a name that is not the file's, is the same 404.
func (s *server) public(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/public/")
	kind, rest, ok2 := strings.Cut(rest, "/")
	token, name, ok3 := strings.Cut(rest, "/")
	if r.Method != http.MethodGet || !ok || !ok2 || !ok3 || strings.Contains(name, "/") {
		notFound(w, r)
		return
	}
	var p store.Person
	var f store.File
	var err error
	switch kind {
	case "f":
		p, f, err = s.cfg.Store.ByToken(token)
	case "d":
		p, f, err = s.cfg.Store.ByDownloadToken(token)
	default:
		err = store.ErrNotFound
	}
	if err != nil || name != store.Slug(f.Name) {
		notFound(w, r)
		return
	}
	_, rc, err := s.cfg.Store.OpenFile(p, f.ID)
	if err != nil {
		notFound(w, r)
		return
	}
	defer func() { _ = rc.Close() }()
	w.Header().Set("Content-Type", servedType(f.Mime)) // never a type a browser runs (SR1 L10)
	w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if kind == "d" {
		cd := mime.FormatMediaType("attachment", map[string]string{"filename": f.Name})
		if cd == "" {
			cd = "attachment" // a name the header cannot carry
		}
		w.Header().Set("Content-Disposition", cd)
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	if _, err := io.Copy(w, rc); err != nil && r.Context().Err() == nil {
		s.log.Warn("a file was not served whole", "file", f.ID)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// bodyReadTimeout bounds the read of a request's body.
const bodyReadTimeout = 30 * time.Second

// guard is every door's first check (SR1 M4). A hub door's identity is checked as far as it can be without the body
// (hubauth.PreAuth), so nobody makes main read a body without the hub's signature; the body is then read within
// bodyReadTimeout and at most contract.MaxBodyBytes, and the door's own middleware checks the identity in full. The
// public sub-path takes no body at all; the WebSocket doors have no read deadline (their reads last).
func (s *server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/healthz" || path == session.PathWorkerConnect:
			next.ServeHTTP(w, r)
			return
		case strings.HasPrefix(path, "/api/public/"):
			if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if err := s.cfg.HubAuth.PreAuth(r); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasPrefix(path, "/hub/v1/live/") {
			next.ServeHTTP(w, r) // a WebSocket: no body, and reads that last
			return
		}
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout))
		if r.ContentLength > contract.MaxBodyBytes {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		var body []byte
		if r.Body != nil {
			b, err := io.ReadAll(io.LimitReader(r.Body, contract.MaxBodyBytes+1))
			switch {
			case err != nil:
				w.WriteHeader(http.StatusBadRequest)
				return
			case len(b) > contract.MaxBodyBytes:
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			body = b
		}
		_ = rc.SetReadDeadline(time.Time{}) // the body is in: a long poll or a stream may now take its time
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// passive are the file types a published link is served with as they are: types a browser shows but never runs.
// Everything else (HTML, XML, SVG, CSS, JavaScript and anything unknown) goes as application/octet-stream, so that a
// page-chosen file can never act in the hub's origin; the hub turns active types into downloads too.
var passive = map[string]bool{
	"application/pdf": true, "image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
	"image/avif": true, "image/bmp": true, "text/plain": true, "text/csv": true, "application/zip": true,
	"application/gzip": true, "application/json": true, "audio/mpeg": true, "audio/ogg": true, "audio/wav": true,
	"video/mp4": true, "video/webm": true, "application/msword": true, "application/vnd.ms-excel": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
	"application/vnd.oasis.opendocument.text":                                   true,
	"application/vnd.oasis.opendocument.spreadsheet":                            true,
}

// servedType is the Content-Type a published file goes out with.
func servedType(mime string) string {
	base, _, _ := strings.Cut(strings.ToLower(mime), ";")
	base = strings.TrimSpace(base)
	if passive[base] {
		if strings.HasPrefix(base, "text/") {
			return base + "; charset=utf-8"
		}
		return base
	}
	return "application/octet-stream"
}

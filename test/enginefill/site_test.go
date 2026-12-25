//go:build e2e

package enginefill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// The fixture site: made-up pages of one origin that exercise the fill engine, and what they received.

const (
	login     = "alice@example.com"
	password  = "FAKE-pass-E3-0001-xyz" //nolint:gosec // G101: a fake test password
	wrong     = "FAKE-wrong-E3-0004-xyz"
	bankLogin = "20481357" // the bank-like page takes an 8-digit customer number
)

// post is one form or fetch the site received: its path and its fields.
type post struct {
	Path   string     `json:"path"`
	Fields url.Values `json:"fields"`
}

type site struct {
	mu    sync.Mutex
	posts []post
}

func (s *site) record(r *http.Request) url.Values {
	_ = r.ParseForm()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.posts = append(s.posts, post{Path: r.URL.Path, Fields: r.PostForm})
	return r.PostForm
}

func page(title, inner string) string {
	return `<!doctype html><html><head><meta charset="utf-8"><title>` + title + `</title></head><body>` + inner +
		`</body></html>`
}

const loginForm = `<input name="u" autocomplete="username"><input name="p" type="password">` +
	`<button type="submit">Sign in</button>`

// The bank-like page: a controlled login field with an input mask, a login step of 8 digits sent by fetch, then a
// password step in the same document; a wrong password marks the field invalid.
const bankScript = `
  const record = (f, e) => { const d = f.dataset; d.previousValue = f.value;
    d.previousSelectionStart = String(f.selectionStart); d.previousSelectionEnd = String(f.selectionEnd); };
  const controlled = (f, sanitize) => {
    let model = '';
    const render = () => { f.value = model; f.setAttribute('value', model); };
    ['keydown', 'click', 'cut', 'drop', 'paste'].forEach((t) => f.addEventListener(t, (e) => record(f, e)));
    f.addEventListener('input', () => {
      try {
        const d = f.dataset; const prev = d.previousValue; const cur = f.value;
        const grown = cur.length - prev.length;
        if (grown <= 0) { model = sanitize(cur); return; }
        const s = Number(d.previousSelectionStart); const end = Number(d.previousSelectionEnd);
        model = sanitize(prev.substr(0, s) + cur.substr(s, grown + end - s) + prev.substr(end));
      } finally { render(); }
    });
    render();
    return () => model;
  };
  const app = document.getElementById('app');
  const fail = (f, text) => { f.setAttribute('aria-invalid', 'true');
    if (!document.getElementById('msg')) f.form.insertAdjacentHTML('beforeend', '<p id="msg" role="alert"></p>');
    document.getElementById('msg').textContent = text; };
  const login = document.getElementById('login');
  const loginModel = controlled(login, (v) => v.replace(/[^0-9]/g, '').slice(0, 8));
  let passwordModel = null;
  document.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (e.target.id === 'step1') {
      const v = loginModel();
      await fetch('/api/bank/login', { method: 'POST', body: new URLSearchParams({ login: v }) });
      if (!/^[0-9]{8}$/.test(v)) { fail(login, 'There are errors in the form'); return; }
      app.innerHTML = '<form id="step2"><input id="password" type="password" autocomplete="off">' +
        '<button type="submit">Log in</button></form>';
      passwordModel = controlled(document.getElementById('password'), (v) => v);
    } else if (e.target.id === 'step2') {
      const r = await fetch('/api/bank/password', { method: 'POST',
        body: new URLSearchParams({ password: passwordModel() }) });
      if ((await r.text()) === 'ok') { app.innerHTML = '<p>Welcome to your accounts</p>'; return; }
      fail(document.getElementById('password'), 'Wrong password');
    }
  });`

// The pop-up login: a header search form and a login control; a click renders the login form 300 ms later.
const popupBody = `<header><form id="sf" action="/search" method="get"><input name="story"
  placeholder="What are you looking for?"><button type="submit">Search</button></form>
  <div class="login guest" id="auth"><span class="open">Log in</span></div></header>
  <main><p>Films and series: new releases every day, the catalogue, top lists and reviews.</p></main>
  <div id="modal"></div><script>document.getElementById('auth').addEventListener('click', () => setTimeout(() => {
  document.getElementById('modal').innerHTML = '<form method="post" action="/popup"><input name="login_name">' +
    '<input name="login_password" type="password"><button type="submit">Sign in</button></form>'; }, 300));</script>`

// The sign-up form: the e-mail, a new password and its repeat (with the site's length rules), a consent the
// assistant ticked; the page after it greets with an alert, which no page function may wait behind.
const signupForm = `<h1>Create your account</h1><form action="/signup" method="post">
  <label>E-mail <input name="email" type="email" autocomplete="email"></label>
  <label>Password <input name="password" type="password" autocomplete="new-password" minlength="12" maxlength="64"></label>
  <label>Repeat the password <input name="password2" type="password" autocomplete="new-password"></label>
  <label><input type="checkbox" name="terms" checked> I accept the terms</label>
  <button type="submit">Create account</button></form>`

// A password change: the current password and a new one, which a sign-up never fills.
const changeForm = `<h1>Change your password</h1><form action="/change" method="post">
  <label>Current password <input name="old" type="password" autocomplete="current-password"></label>
  <label>New password <input name="new" type="password" autocomplete="new-password"></label>
  <button type="submit">Save</button></form>`

func (s *site) handler() http.Handler {
	mux := http.NewServeMux()
	html := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, body)
	}
	mux.HandleFunc("GET /_state", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.posts)
	})
	mux.HandleFunc("POST /_reset", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.posts = nil
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, _ *http.Request) {
		html(w, page("Example login", `<form action="/login" method="post">`+loginForm+`</form>`))
	})
	// A wrong password shows the login form again, as a classic site does.
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		if f := s.record(r); f.Get("u") == login && f.Get("p") == password {
			html(w, page("Welcome", `<h1>Welcome</h1><p>You are logged in.</p>`))
			return
		}
		html(w, page("Example login", `<p role="alert">Wrong e-mail or password.</p><form action="/login"
		  method="post">`+loginForm+`</form>`))
	})
	mux.HandleFunc("GET /bank", func(w http.ResponseWriter, _ *http.Request) {
		html(w, page("Example bank", `<div id="app"><form id="step1"><input id="login" autocomplete="off">
		<button type="submit">Next</button></form></div><script>`+bankScript+`</script>`))
	})
	mux.HandleFunc("POST /api/bank/{step}", func(w http.ResponseWriter, r *http.Request) {
		if f := s.record(r); r.PathValue("step") == "password" && f.Get("password") == password {
			_, _ = io.WriteString(w, "ok")
			return
		}
		_, _ = io.WriteString(w, "no")
	})
	mux.HandleFunc("GET /popup", func(w http.ResponseWriter, _ *http.Request) {
		html(w, page("Example films", popupBody))
	})
	mux.HandleFunc("POST /popup", func(w http.ResponseWriter, r *http.Request) {
		if f := s.record(r); f.Get("login_name") == login && f.Get("login_password") == password {
			html(w, page("Welcome", `<h1>Welcome</h1>`))
			return
		}
		html(w, page("Example films", `<p role="alert">Wrong password.</p>`))
	})
	mux.HandleFunc("GET /signup", func(w http.ResponseWriter, _ *http.Request) {
		html(w, page("Sign up", signupForm))
	})
	mux.HandleFunc("POST /signup", func(w http.ResponseWriter, r *http.Request) {
		s.record(r)
		html(w, page("Almost there", `<h1>Check your e-mail</h1><p>We sent you a link.</p>
		  <script>alert('Welcome! Check your e-mail.')</script>`))
	})
	mux.HandleFunc("GET /change-password", func(w http.ResponseWriter, _ *http.Request) {
		html(w, page("Change password", changeForm))
	})
	mux.HandleFunc("POST /change", func(w http.ResponseWriter, r *http.Request) {
		s.record(r)
		html(w, page("Saved", `<p>Saved.</p>`))
	})
	// A page that shows its query: what a site echoing a value would show.
	mux.HandleFunc("GET /echo", func(w http.ResponseWriter, _ *http.Request) {
		html(w, page("Echo", `<p id="echo"></p><script>document.getElementById('echo').textContent =
		  'Echo: ' + new URLSearchParams(location.search).get('v');</script>`))
	})
	return mux
}

// servePages serves the site on addr until SIGTERM: the site container's whole life.
func servePages(addr string) int {
	srv := &http.Server{Addr: addr, Handler: (&site{}).handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	fmt.Println("enginefill: pages on", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "enginefill:", err)
		return 1
	}
	return 0
}

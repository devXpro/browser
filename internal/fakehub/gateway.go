package fakehub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
)

// The gateway is the hub's side towards a test person, on the loopback (the hub's public URL as main knows it,
// HUB_ISSUER). Test tooling, so a person is named in the path instead of signing in:
//
//	/as/{acc}/{person}/mcp                an assistant's MCP door: each call goes to main's /mcp signed for the person
//	/as/{acc}/{person}/live/{session}     the person's live viewer (WebSocket), relayed to main
//	/as/{acc}/{person}/alerts             the alerts the module sent the person (JSON)
//	/as/{acc}/{person}/person-delete      POST: the person leaves the family (DELETE /hub/v1/person/{person})
//	/api/browser/public/...               the public sub-path, as the hub serves share links

func (h *Hub) gateway() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/as/{acc}/{person}/mcp", h.asPerson(h.serveMCP))
	mux.HandleFunc("GET /as/{acc}/{person}/live/{session}", h.asPerson(h.serveViewer))
	mux.HandleFunc("GET /as/{acc}/{person}/alerts", h.asPerson(func(w http.ResponseWriter, _ *http.Request, p person) {
		writeJSON(w, http.StatusOK, map[string]any{"alerts": h.AlertsOf(p.acc, p.id)})
	}))
	mux.HandleFunc("POST /as/{acc}/{person}/person-delete", h.asPerson(func(w http.ResponseWriter, r *http.Request, p person) {
		status, err := h.DeletePerson(r.Context(), p.acc, p.id)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]int{"module_status": status})
	}))
	mux.HandleFunc("GET /api/"+Module+"/public/{rest...}", h.servePublic)
	return mux
}

func (h *Hub) asPerson(next func(http.ResponseWriter, *http.Request, person)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := person{acc: r.PathValue("acc"), id: r.PathValue("person")}
		if p.acc == "" || p.id == "" {
			http.NotFound(w, r)
			return
		}
		next(w, r, p)
	}
}

// hopHeaders are not passed on by the proxy, nor any X-Hub-* header of the caller.
var hopHeaders = map[string]bool{"Connection": true, "Keep-Alive": true, "Proxy-Authorization": true,
	"Proxy-Connection": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	"Content-Length": true, "Host": true, "Authorization": true, "Cookie": true}

// serveMCP passes one MCP call to main with the hub's identity of the person (scope mcp, an assistant's client),
// body hash included, and streams the answer back (JSON or an SSE stream).
func (h *Hub) serveMCP(w http.ResponseWriter, r *http.Request, p person) {
	body, err := io.ReadAll(io.LimitReader(r.Body, contract.MaxBodyBytes+1))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(body) > contract.MaxBodyBytes {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	target := "/mcp"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, h.module+target, bytes.NewReader(body)) //nolint:gosec // G704: main, on the loopback
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for k, vs := range r.Header {
		if hopHeaders[k] || strings.HasPrefix(strings.ToLower(k), "x-hub-") {
			continue
		}
		req.Header[k] = vs
	}
	wh := p.who(contract.ScopeMCP)
	wh.client = contract.ClientClaude
	req.Header.Set(contract.IdentityHeader, h.token(r.Method, target, body, wh))
	resp, err := h.http.Do(req) //nolint:gosec // G704: main, on the loopback
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "module unavailable"})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for k, vs := range resp.Header {
		if !hopHeaders[k] {
			w.Header()[k] = vs
		}
	}
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if rerr != nil {
			return
		}
	}
}

// servePublic is the hub's public sub-path: GET /api/browser/public/<rest> goes to main's <http.api>/public/<rest>
// with an X-Hub-Public token (clt hub, scope public, no person) for this very request.
func (h *Hub) servePublic(w http.ResponseWriter, r *http.Request) {
	// The path goes on as the request line had it (escapes kept), so the identity's htu is what main receives.
	target := "/api/public/" + strings.TrimPrefix(r.URL.EscapedPath(), "/api/"+Module+"/public/")
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, h.module+target, nil) //nolint:gosec // G704: main, on the loopback
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	now := time.Now().Unix()
	tok, err := h.signer.Sign(contract.IdentityClaims{Issuer: h.issuer, Audience: Module, Client: contract.ClientHub,
		Scope: contract.ScopePublic, IssuedAt: now, ExpiresAt: now + contract.IdentityTTLSeconds, ID: randomHex(16),
		Method: http.MethodGet, Target: target, BodyHash: contract.BodyHash(nil)})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	req.Header.Set(contract.PublicHeader, tok)
	resp, err := h.http.Do(req) //nolint:gosec // G704: main, on the loopback
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for _, k := range []string{"Content-Type", "Content-Length", "X-Content-Type-Options"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// ---- the outbox (notifications) ----

// Alert is one item the module put in its outbox, as the hub took it.
type Alert struct {
	ID      string    `json:"id"`
	Account string    `json:"acc"`
	Person  string    `json:"person"`
	Kind    string    `json:"kind"`
	Title   string    `json:"title"`
	Body    string    `json:"body,omitempty"`
	Urgent  bool      `json:"urgent,omitempty"`
	Expires string    `json:"expires_at,omitempty"`
	Live    *LiveRef  `json:"live,omitempty"`
	Taken   time.Time `json:"taken"`
}

// LiveRef is the live session an alert opens (P3, "Notifications").
type LiveRef struct {
	Session string `json:"session"`
}

// readOutbox is the hub's outbox loop: long-poll GET /hub/v1/outbox (clt hub, scope outbox, nobody named), keep
// the items, acknowledge them, and report each one delivered (POST /hub/v1/notify/result as its person).
func (h *Hub) readOutbox(ctx context.Context) {
	for ctx.Err() == nil {
		pctx, cancel := context.WithTimeout(ctx, (contract.OutboxMaxWait+15)*time.Second)
		target := fmt.Sprintf("%s?wait=%d", contract.PathOutbox, contract.OutboxMaxWait)
		status, body, err := h.call(pctx, http.MethodGet, target, nil, who{scope: contract.ScopeOutbox})
		cancel()
		var box struct {
			Items []Alert `json:"items"`
		}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &box) != nil {
			_ = sleep(ctx, time.Second)
			continue
		}
		if len(box.Items) == 0 {
			continue
		}
		ids := make([]string, 0, len(box.Items))
		now := time.Now()
		h.mu.Lock()
		for _, it := range box.Items {
			it.Taken = now
			h.alerts = append(h.alerts, it)
			ids = append(ids, it.ID)
		}
		h.stats.AlertsRead += len(box.Items)
		h.mu.Unlock()
		ack, _ := json.Marshal(contract.OutboxAck{IDs: ids})
		_, _, _ = h.call(ctx, http.MethodPost, contract.PathOutboxAck, ack, who{scope: contract.ScopeOutbox})
		for _, it := range box.Items {
			res, _ := json.Marshal(contract.NotifyResult{ID: it.ID, State: contract.ResultDelivered,
				At: now.UTC().Format(time.RFC3339)})
			p := person{acc: it.Account, id: it.Person}
			_, _, _ = h.call(ctx, http.MethodPost, contract.PathNotifyResult, res, who{scope: contract.ScopeNotify,
				acc: p.acc, sub: p.id})
		}
	}
}

// AlertsOf are the alerts the module sent a person, oldest first.
func (h *Hub) AlertsOf(acc, id string) []Alert {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Alert
	for _, a := range h.alerts {
		if a.Account == acc && a.Person == id {
			out = append(out, a)
		}
	}
	return out
}

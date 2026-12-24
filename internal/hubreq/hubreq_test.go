package hubreq_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/browser/internal/hubapi"
	"github.com/devXpro/browser/internal/hubauth"
	"github.com/devXpro/browser/internal/hubreq"
	"github.com/devXpro/browser/internal/hubtest"
)

func serve(t *testing.T, ch *hubreq.Channel) (*hubtest.Hub, *httptest.Server) {
	t.Helper()
	hub := hubtest.New(t, "browser")
	v, err := hubauth.New(hub.VerifierConfig())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	guard := v.Middleware(hubauth.ScopeRequests)
	mux.Handle("GET "+hubreq.PathRequests, guard(http.HandlerFunc(ch.ServePoll)))
	mux.Handle("POST "+hubreq.PathResult, guard(http.HandlerFunc(ch.ServeResult)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return hub, srv
}

func TestChannelThroughTheFakeHub(t *testing.T) {
	ch := hubreq.New(nil)
	hub, srv := serve(t, ch)
	workers := &hubtest.Workers{Limit: 1}
	live := &hubtest.LiveService{}
	p := &hubtest.Poller{Hub: hub, Base: srv.URL, Services: &hubtest.Services{Workers: workers, Live: live}}
	p.Start()
	defer p.Stop()
	api := &hubapi.Client{D: ch, Kind: "browser"}
	ctx := context.Background()

	w, err := api.CreateWorker(ctx, "acc_one", "per_alice")
	if err != nil || !hubapi.ValidWorkerID(w.ID) {
		t.Fatalf("create: %+v %v", w, err)
	}
	_, err = api.CreateWorker(ctx, "acc_one", "per_bob")
	var busy *hubapi.BusyError
	if !errors.As(err, &busy) || busy.Running != 1 || busy.Limit != 1 {
		t.Fatalf("a second worker: %v", err)
	}
	limit, list, err := api.ListWorkers(ctx)
	if err != nil || limit != 1 || len(list) != 1 || list[0].ID != w.ID {
		t.Fatalf("list: %d %v %v", limit, list, err)
	}
	if err := api.DeleteWorker(ctx, w.ID); err != nil || workers.Running() != 0 {
		t.Fatalf("delete: %v", err)
	}
	l, err := api.CreateLive(ctx, "acc_one", "per_alice", 15*time.Minute, "Captcha")
	if err != nil || !hubapi.ValidLiveID(l.Session) || !strings.HasPrefix(l.Path, "/live/browser/") {
		t.Fatalf("live: %+v %v", l, err)
	}
	if err := api.DeleteLive(ctx, l.Session); err != nil {
		t.Fatal(err)
	}

	workers.Refuse = &hubtest.Result{Status: http.StatusForbidden, Error: "no_access"}
	if _, err := api.CreateWorker(ctx, "acc_one", "per_alice"); !errors.Is(err, hubapi.ErrNoAccess) {
		t.Fatalf("403: %v", err)
	}
	workers.Refuse = &hubtest.Result{Status: http.StatusServiceUnavailable, Error: "unavailable",
		Result: map[string]string{"reason": "deployer down"}}
	var un *hubapi.UnavailableError
	if _, err := api.CreateWorker(ctx, "acc_one", "per_alice"); !errors.As(err, &un) || un.Reason != "deployer down" {
		t.Fatalf("503: %v", err)
	}
}

func TestTimeoutAndReoffer(t *testing.T) {
	ch := hubreq.New(nil)
	ch.Timeout = 600 * time.Millisecond
	ch.Reoffer = 100 * time.Millisecond
	hub, srv := serve(t, ch)
	var dropped atomic.Int32
	p := &hubtest.Poller{Hub: hub, Base: srv.URL, Services: &hubtest.Services{
		Workers: &hubtest.Workers{Limit: 2},
		Hold: func(string) bool {
			n := dropped.Add(1)
			return n == 1 // the first hand-out is lost on the way, as in a reconnect
		},
	}}
	p.Start()
	defer p.Stop()
	api := &hubapi.Client{D: ch, Kind: "browser"}
	if _, err := api.CreateWorker(context.Background(), "acc", "per"); err != nil {
		t.Fatalf("a lost request was not handed out again: %v", err)
	}
	if p.Count("workers.create") < 2 {
		t.Fatalf("handed out %d times", p.Count("workers.create"))
	}
	p.Stop()
	var un *hubapi.UnavailableError
	start := time.Now()
	if _, err := api.CreateWorker(context.Background(), "acc", "per"); !errors.As(err, &un) {
		t.Fatalf("no hub: %v", err)
	}
	if d := time.Since(start); d < 500*time.Millisecond {
		t.Fatalf("gave up after %v", d)
	}
}

func TestPollDoors(t *testing.T) {
	ch := hubreq.New(nil)
	hub, srv := serve(t, ch)
	// No identity, another scope, a replay: refused.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/hub/v1/requests?wait_s=0", nil)
	if st, _, _ := hubtest.Do(nil, req); st != http.StatusUnauthorized {
		t.Fatalf("unsigned: %d", st)
	}
	req = hub.Request(http.MethodGet, srv.URL, "/hub/v1/requests?wait_s=0", nil, hubtest.Who{Scope: "outbox"})
	if st, _, _ := hubtest.Do(nil, req); st != http.StatusUnauthorized {
		t.Fatalf("outbox scope: %d", st)
	}
	req = hub.Request(http.MethodGet, srv.URL, "/hub/v1/requests?wait_s=0", nil,
		hubtest.Who{Scope: "requests", Client: contract.ClientClaude})
	if st, _, _ := hubtest.Do(nil, req); st != http.StatusUnauthorized {
		t.Fatalf("a client that is not the hub: %d", st)
	}
	req = hub.Request(http.MethodGet, srv.URL, "/hub/v1/requests?wait_s=0", nil, hubtest.Who{Scope: "requests"})
	tok := req.Header.Get(contract.IdentityHeader)
	if st, body, _ := hubtest.Do(nil, req); st != http.StatusOK || !strings.Contains(string(body), `"requests":[]`) {
		t.Fatalf("poll: %d %s", st, body)
	}
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/hub/v1/requests?wait_s=0", nil)
	req.Header.Set(contract.IdentityHeader, tok)
	if st, _, _ := hubtest.Do(nil, req); st != http.StatusUnauthorized {
		t.Fatalf("a replayed token: %d", st)
	}
	// Another hub's key.
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	req = hub.Request(http.MethodGet, srv.URL, "/hub/v1/requests?wait_s=0", nil, hubtest.Who{Scope: "requests"})
	bad, _ := contract.SignWith(other, hub.Signer.KeyID(), contract.IdentityClaims{Issuer: hubtest.Issuer,
		Audience: "browser", Client: "hub", Scope: "requests", IssuedAt: time.Now().Unix(),
		ExpiresAt: time.Now().Unix() + 60, ID: "x1", Method: "GET", Target: "/hub/v1/requests?wait_s=0",
		BodyHash: contract.BodyHash(nil)})
	req.Header.Set(contract.IdentityHeader, bad)
	if st, _, _ := hubtest.Do(nil, req); st != http.StatusUnauthorized {
		t.Fatalf("another key: %d", st)
	}
	// A result for an id nobody waits for is fine; a malformed one is not.
	body, _ := json.Marshal(map[string]any{"status": 204})
	req = hub.Request(http.MethodPost, srv.URL, "/hub/v1/requests/r-0123456789abcdef/result", body,
		hubtest.Who{Scope: "requests"})
	if st, _, _ := hubtest.Do(nil, req); st != http.StatusNoContent {
		t.Fatalf("unknown id: %d", st)
	}
	req = hub.Request(http.MethodPost, srv.URL, "/hub/v1/requests/r-0123456789abcdef/result", []byte(`{}`),
		hubtest.Who{Scope: "requests"})
	if st, _, _ := hubtest.Do(nil, req); st != http.StatusBadRequest {
		t.Fatalf("no status: %d", st)
	}
}

func TestLongPollWakes(t *testing.T) {
	ch := hubreq.New(nil)
	hub, srv := serve(t, ch)
	got := make(chan []byte, 1)
	go func() {
		req := hub.Request(http.MethodGet, srv.URL, "/hub/v1/requests?wait_s=5", nil, hubtest.Who{Scope: "requests"})
		_, body, _ := hubtest.Do(nil, req)
		got <- body
	}()
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	go func() { _, _ = ch.Do(ctx, "live.delete", map[string]string{"session": "l-0123456789abcdef"}) }()
	select {
	case body := <-got:
		var ans struct {
			Requests []hubreq.Request `json:"requests"`
		}
		if json.Unmarshal(body, &ans) != nil || len(ans.Requests) != 1 || ans.Requests[0].Op != "live.delete" ||
			!strings.HasPrefix(ans.Requests[0].ID, "r-") {
			t.Fatalf("poll answer: %s", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the held poll did not answer when a request was queued")
	}
	if !ch.LastPoll().After(time.Now().Add(-time.Minute)) {
		t.Fatal("the last poll is not recorded")
	}
}

// Close answers a held poll at once, and every poll after it: main's stop never waits out the hub's long poll (an
// update's SIGTERM ended main with "context deadline exceeded" and exit 1, 5 s after the profiles were saved).
func TestCloseAnswersHeldPolls(t *testing.T) {
	ch := hubreq.New(nil)
	hub, srv := serve(t, ch)
	poll := func() <-chan []byte {
		got := make(chan []byte, 1)
		go func() {
			req := hub.Request(http.MethodGet, srv.URL, "/hub/v1/requests?wait_s=25", nil, hubtest.Who{Scope: "requests"})
			_, body, _ := hubtest.Do(nil, req)
			got <- body
		}()
		return got
	}
	held := poll()
	time.Sleep(100 * time.Millisecond)
	ch.Close()
	ch.Close() // twice is fine
	for _, got := range []<-chan []byte{held, poll()} {
		select {
		case body := <-got:
			if strings.TrimSpace(string(body)) != `{"requests":[]}` {
				t.Fatalf("poll answer: %s", body)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a poll waited after Close")
		}
	}
}

// One person's requests and one family's never crowd out the others (SR1 M3): a person has at most MaxPerPerson in
// the queue, give-backs have room of their own and go first, and a poll takes one request of each family in turn.
func TestFairShares(t *testing.T) {
	ch := hubreq.New(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	alice := hubreq.WithOwner(ctx, "acc_one", "per_alice")
	bob := hubreq.WithOwner(ctx, "acc_one", "per_bob")
	carol := hubreq.WithOwner(ctx, "acc_two", "per_carol")
	queue := func(c context.Context, op, tag string) {
		go func() { _, _ = ch.Do(c, op, map[string]string{"tag": tag}) }()
		time.Sleep(20 * time.Millisecond) // queued in this order
	}
	for i := range hubreq.MaxPerPerson {
		queue(alice, "workers.create", "alice-"+string(rune('a'+i)))
	}
	if _, err := ch.Do(alice, "live.create", map[string]string{"tag": "alice-more"}); !errors.Is(err, hubreq.ErrBusy) {
		t.Fatalf("a fifth request of one person: %v", err)
	}
	queue(bob, "workers.create", "bob")
	queue(carol, "workers.create", "carol")
	queue(alice, "workers.delete", "alice-delete") // a give-back finds room although alice has 4 queued
	rr := httptest.NewRecorder()
	ch.ServePoll(rr, httptest.NewRequest(http.MethodGet, hubreq.PathRequests+"?wait_s=0", nil))
	var got struct {
		Requests []hubreq.Request `json:"requests"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var tags []string
	for _, r := range got.Requests {
		var a map[string]string
		_ = json.Unmarshal(r.Args, &a)
		tags = append(tags, a["tag"])
	}
	want := "alice-delete alice-a carol alice-b alice-c alice-d bob"
	if strings.Join(tags, " ") != want {
		t.Fatalf("handed out %v, want %s", tags, want)
	}
}

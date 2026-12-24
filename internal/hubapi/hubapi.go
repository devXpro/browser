// Package hubapi is what the module asks of the hub: workers (P2) and live sessions (P3). Every op travels over the
// hub-opened requests channel (package hubreq, amendment 1) and has exactly the arguments, statuses and bodies the
// interface files define for its HTTP form.
package hubapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/devXpro/browser/internal/hubreq"
)

// Ops of the requests channel.
const (
	OpWorkersCreate = "workers.create"
	OpWorkersList   = "workers.list"
	OpWorkersDelete = "workers.delete"
	OpWorkersHold   = "workers.hold"
	OpLiveCreate    = "live.create"
	OpLiveDelete    = "live.delete"
)

// Doer sends one request to the hub: hubreq.Channel, or a fake in tests.
type Doer interface {
	Do(ctx context.Context, op string, args any) (hubreq.Result, error)
}

// Errors.
var (
	ErrNoAccess      = errors.New("hubapi: the family does not have the module on, or the person may not use it")
	ErrUnknownWorker = errors.New("hubapi: the hub does not know this worker kind")
	ErrInvalid       = errors.New("hubapi: the hub refused the request as invalid")
)

// BusyError is a 429 of workers.create: every slot is taken.
type BusyError struct{ Running, Limit int }

func (e *BusyError) Error() string {
	return fmt.Sprintf("hubapi: busy (%d of %d running)", e.Running, e.Limit)
}

// TooManyError is a 429 of live.create: the person (4) or the module (64) has as many live sessions as it may.
type TooManyError struct{ Limit int }

func (e *TooManyError) Error() string {
	return fmt.Sprintf("hubapi: too many live sessions (limit %d)", e.Limit)
}

// UnavailableError is a 503, or no answer at all: the module is not running for the hub, the deployer is down, or
// the hub does not poll this module (a hub without the feature).
type UnavailableError struct{ Reason string }

func (e *UnavailableError) Error() string { return "hubapi: unavailable: " + e.Reason }

// ReasonTunnelChanging is the reason of the hub's 503 to workers.create while the tunnel a worker would leave through
// is being changed (the hub drains it): it passes within moments.
const ReasonTunnelChanging = "the worker's tunnel is being changed"

// Temporary reports whether the hub can start a worker again in a moment: the worker's tunnel is being changed.
func (e *UnavailableError) Temporary() bool {
	return strings.Contains(strings.ToLower(e.Reason), "tunnel is being changed")
}

// Client asks the hub.
type Client struct {
	D Doer
	// Kind is the worker kind of the manifest ("browser").
	Kind string
}

// Worker is a started worker: its id and the token it shows main.
type Worker struct {
	ID        string    `json:"id"`
	Token     string    `json:"token"`
	StartedAt time.Time `json:"started_at"`
}

// WorkerInfo is a running worker as workers.list gives it.
type WorkerInfo struct {
	ID        string    `json:"id"`
	Worker    string    `json:"worker"`
	Account   string    `json:"account"`
	Person    string    `json:"person"`
	StartedAt time.Time `json:"started_at"`
	State     string    `json:"state"`
}

// Live is a created live session.
type Live struct {
	Session   string    `json:"session"`
	ExpiresAt time.Time `json:"expires_at"`
	Path      string    `json:"path"`
}

var (
	workerID  = regexp.MustCompile(`^w-[0-9a-f]{16}$`)
	sessionID = regexp.MustCompile(`^l-[0-9a-f]{16}$`)
)

// ValidWorkerID reports whether id has the form the hub gives worker ids.
func ValidWorkerID(id string) bool { return workerID.MatchString(id) }

// ValidLiveID reports whether id has the form the hub gives live sessions.
func ValidLiveID(id string) bool { return sessionID.MatchString(id) }

func (c *Client) do(ctx context.Context, op string, args any) (hubreq.Result, error) {
	res, err := c.D.Do(ctx, op, args)
	switch {
	case errors.Is(err, hubreq.ErrUnavailable):
		return res, &UnavailableError{Reason: "the hub did not answer"}
	case err != nil:
		return res, err
	}
	if res.Error == "" && len(res.Result) > 0 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(res.Result, &e) == nil {
			res.Error = e.Error
		}
	}
	return res, nil
}

func refusal(res hubreq.Result) error {
	switch res.Status {
	case http.StatusForbidden:
		return ErrNoAccess
	case http.StatusServiceUnavailable:
		var r struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(res.Result, &r)
		if r.Reason == "" {
			r.Reason = res.Error
		}
		return &UnavailableError{Reason: r.Reason}
	case http.StatusBadRequest:
		if res.Error == "unknown_worker" {
			return ErrUnknownWorker
		}
		return ErrInvalid
	}
	return fmt.Errorf("hubapi: the hub answered %d %s", res.Status, res.Error)
}

// CreateWorker asks for a worker of the module's kind for a person: a *BusyError when every slot is taken.
func (c *Client) CreateWorker(ctx context.Context, account, person string) (Worker, error) {
	res, err := c.do(hubreq.WithOwner(ctx, account, person), OpWorkersCreate,
		map[string]string{"worker": c.Kind, "account": account, "person": person})
	if err != nil {
		return Worker{}, err
	}
	switch res.Status {
	case http.StatusCreated:
		var w Worker
		if err := json.Unmarshal(res.Result, &w); err != nil || !ValidWorkerID(w.ID) || !validToken(w.Token) {
			return Worker{}, errors.New("hubapi: the hub's worker answer is not valid")
		}
		return w, nil
	case http.StatusTooManyRequests:
		var b struct {
			Running int `json:"running"`
			Limit   int `json:"limit"`
		}
		_ = json.Unmarshal(res.Result, &b)
		return Worker{}, &BusyError{Running: b.Running, Limit: b.Limit}
	}
	return Worker{}, refusal(res)
}

// validToken: base64url of 32 bytes.
func validToken(t string) bool {
	b, err := base64.RawURLEncoding.Strict().DecodeString(t)
	return err == nil && len(b) == 32
}

// ListWorkers gives the module's limit and its running workers.
func (c *Client) ListWorkers(ctx context.Context) (int, []WorkerInfo, error) {
	res, err := c.do(ctx, OpWorkersList, map[string]any{})
	if err != nil {
		return 0, nil, err
	}
	if res.Status != http.StatusOK {
		return 0, nil, refusal(res)
	}
	var b struct {
		Limit   int          `json:"limit"`
		Workers []WorkerInfo `json:"workers"`
	}
	if err := json.Unmarshal(res.Result, &b); err != nil {
		return 0, nil, errors.New("hubapi: the hub's worker list is not valid")
	}
	return b.Limit, b.Workers, nil
}

// DeleteWorker stops and removes a worker; a worker the hub no longer has is fine.
func (c *Client) DeleteWorker(ctx context.Context, id string) error {
	res, err := c.do(ctx, OpWorkersDelete, map[string]string{"id": id})
	if err != nil {
		return err
	}
	if res.Status == http.StatusNoContent || res.Status == http.StatusOK || res.Status == http.StatusNotFound {
		return nil
	}
	return refusal(res)
}

// MaxLiveTTL is the longest a live session may live.
const MaxLiveTTL = time.Hour

// CreateLive opens a live session for a person, for ttl (at most MaxLiveTTL), with a title the viewer shows.
func (c *Client) CreateLive(ctx context.Context, account, person string, ttl time.Duration, title string) (Live, error) {
	ttl = min(ttl, MaxLiveTTL)
	res, err := c.do(hubreq.WithOwner(ctx, account, person), OpLiveCreate, map[string]any{"account": account,
		"person": person, "ttl_s": int(ttl / time.Second), "title": title})
	if err != nil {
		return Live{}, err
	}
	switch res.Status {
	case http.StatusCreated:
		var l Live
		if err := json.Unmarshal(res.Result, &l); err != nil || !ValidLiveID(l.Session) {
			return Live{}, errors.New("hubapi: the hub's live answer is not valid")
		}
		return l, nil
	case http.StatusTooManyRequests:
		var b struct {
			Limit int `json:"limit"`
		}
		_ = json.Unmarshal(res.Result, &b)
		return Live{}, &TooManyError{Limit: b.Limit}
	}
	return Live{}, refusal(res)
}

// DeleteLive ends a live session; an unknown one is fine.
func (c *Client) DeleteLive(ctx context.Context, session string) error {
	res, err := c.do(ctx, OpLiveDelete, map[string]string{"session": session})
	if err != nil {
		return err
	}
	if res.Status == http.StatusNoContent || res.Status == http.StatusOK || res.Status == http.StatusNotFound {
		return nil
	}
	return refusal(res)
}

// HoldWorker tells the hub until when the module holds a worker (UI0 §2.2, display only: the superadmin's stop works
// on a held worker as before); a zero until clears the hold. A worker the hub no longer has, or another module's, is
// fine (204).
func (c *Client) HoldWorker(ctx context.Context, id string, until time.Time) error {
	args := map[string]any{"id": id, "until": nil}
	if !until.IsZero() {
		args["until"] = until.UTC().Format(time.RFC3339)
	}
	res, err := c.do(ctx, OpWorkersHold, args)
	if err != nil {
		return err
	}
	if res.Status == http.StatusNoContent || res.Status == http.StatusOK {
		return nil
	}
	return refusal(res)
}

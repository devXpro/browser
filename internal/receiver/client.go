package receiver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/devXpro/browser/internal/store"
	wire "github.com/devXpro/browser/internal/vaultwire"
)

// The client of Vault's receiver API on the hub's public sub-path (vault docs/PROTOCOL.md §8.1): every call is a
// POST of a signed body to <hub>/api/vault/public/v1/<op>. Adapted from vault's internal/vaultd/api.

const maxAnswer = 256 << 10

// apiError is a refusal by vault (or the hub in front of it). Its text is the code only.
type apiError struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

func (e *apiError) Error() string { return "vault answered " + e.Code }

var errUnreachable = errors.New("vault unreachable")

func code(err error) string {
	var e *apiError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &e):
		return e.Code
	case errors.Is(err, errUnreachable):
		return "unreachable"
	default:
		return "internal"
	}
}

func isCode(err error, c string) bool {
	var e *apiError
	return errors.As(err, &e) && e.Code == c
}

func retryAfter(err error) time.Duration {
	var e *apiError
	if errors.As(err, &e) {
		return e.RetryAfter
	}
	return 0
}

type client struct {
	hub   string
	http  *http.Client
	limit *limiter
}

func newHTTP() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     90 * time.Second,
			MaxIdleConnsPerHost: 4,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// call signs payload for op with priv and POSTs it; out (may be nil) receives the JSON answer.
func (c *client) call(ctx context.Context, priv *ecdsa.PrivateKey, op string, payload, out any) error {
	if c.limit != nil {
		if err := c.limit.wait(ctx); err != nil {
			return err
		}
	}
	body, err := wire.Sign(priv, op, payload)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.hub+"/api/vault/public/v1/"+op, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "family-hub-browser")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ue *url.Error
		if errors.As(err, &ue) && ue.Timeout() {
			return fmt.Errorf("%w: timeout", errUnreachable)
		}
		return fmt.Errorf("%w: network", errUnreachable)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil || len(data) > maxAnswer {
		return fmt.Errorf("%w: read", errUnreachable)
	}
	if resp.StatusCode != http.StatusOK {
		e := &apiError{Status: resp.StatusCode, Code: "http_" + strconv.Itoa(resp.StatusCode)}
		var ea wire.ErrorAnswer
		if json.Unmarshal(data, &ea) == nil && ea.Error != "" && wire.DetailCode.MatchString(ea.Error) {
			e.Code = ea.Error
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			e.Code = wire.ErrRateLimited
		}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 && s <= 3600 {
			e.RetryAfter = time.Duration(s) * time.Second
		}
		if e.Code == wire.ErrRateLimited && c.limit != nil {
			c.limit.pause(e.RetryAfter)
		}
		return e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: answer is not JSON", errUnreachable)
	}
	return nil
}

// limits space every receiver's calls together: the hub limits a module's public sub-path per client address (30
// a minute, burst 10), and all of this module's receivers call from the server's one address. A burst of 9, then
// one every 2.2 s; the last two tokens are for the calls a person waits on (the poll that brings an envelope, a
// report). As vault's vaultd does (api.DefaultLimits).
type limits struct {
	Every   time.Duration
	Burst   int
	Reserve int
	// ShareEvery: one of a person's own calls that are not urgent per ShareEvery, after a burst of personBurst.
	ShareEvery time.Duration
}

var defaultLimits = limits{Every: 2200 * time.Millisecond, Burst: 9, Reserve: 2, ShareEvery: 6 * time.Second}

const minPause = 2 * time.Second

type urgentKey struct{}

func urgent(ctx context.Context) context.Context { return context.WithValue(ctx, urgentKey{}, true) }

type personKey struct{}

// forPerson marks the calls made with ctx as one person's, for their share of the limits.
func forPerson(ctx context.Context, p store.Person) context.Context {
	return context.WithValue(ctx, personKey{}, p.Acc+"/"+p.ID)
}

type limiter struct {
	l      limits
	mu     sync.Mutex
	tokens float64
	filled time.Time
	until  time.Time
	shares map[string]*bucket // each person's share (takeFor)
}

func newLimiter(l limits) *limiter {
	return &limiter{l: l, tokens: float64(l.Burst), filled: time.Now()}
}

func (l *limiter) wait(ctx context.Context) error {
	isUrgent := ctx.Value(urgentKey{}) != nil
	for {
		who, _ := ctx.Value(personKey{}).(string)
		d := l.takeFor(time.Now(), isUrgent, who)
		if d <= 0 {
			return nil
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// takeFor takes a token for one person's call, or says how long to wait. A call that is not urgent needs a token of
// the person's own share too (SR1 M5), so that one person's pairing and polls never spend every family's calls;
// urgent calls (the poll that brings an envelope, a key, a report) take only the module's tokens, reserve included.
func (l *limiter) takeFor(now time.Time, isUrgent bool, who string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	wait := l.until.Sub(now)
	var share *bucket
	if who != "" && !isUrgent && l.l.ShareEvery > 0 {
		if l.shares == nil {
			l.shares = map[string]*bucket{}
		}
		share = l.shares[who]
		if share == nil {
			share = &bucket{tokens: personBurst, filled: now}
			l.shares[who] = share
		}
		share.tokens = min(personBurst, share.tokens+float64(now.Sub(share.filled))/float64(l.l.ShareEvery))
		share.filled = now
		if share.tokens < 1 {
			wait = max(wait, time.Duration((1-share.tokens)*float64(l.l.ShareEvery)))
		}
	}
	if l.l.Every > 0 {
		l.tokens = min(float64(l.l.Burst), l.tokens+float64(now.Sub(l.filled))/float64(l.l.Every))
		l.filled = now
		need := 1.0
		if !isUrgent {
			need += float64(l.l.Reserve)
		}
		if l.tokens < need {
			wait = max(wait, time.Duration((need-l.tokens)*float64(l.l.Every)))
		}
	}
	if wait > 0 {
		return wait
	}
	if l.l.Every > 0 {
		l.tokens--
		if share != nil {
			share.tokens--
		}
	}
	return 0
}

// personBurst is the burst of a person's own share of the calls that are not urgent; then one every ShareEvery (by
// default 6 s: 10 a minute of the module's 27).
const personBurst = 3.0

type bucket struct {
	tokens float64
	filled time.Time
}

func (l *limiter) pause(d time.Duration) {
	until := time.Now().Add(max(d, minPause))
	l.mu.Lock()
	if until.After(l.until) {
		l.until = until
	}
	l.mu.Unlock()
}

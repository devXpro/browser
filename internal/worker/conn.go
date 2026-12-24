package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Errors of a call.
var (
	ErrTimeout = errors.New("worker: no answer in time")
	ErrClosed  = errors.New("worker: the connection is closed")
	ErrStream  = errors.New("worker: the stream does not match its size and SHA-256")
)

// Conn is a connected worker.
type Conn struct {
	ws  *websocket.Conn
	log *slog.Logger

	// OnEvent and OnFrame are called from the read loop, in order; they must not block for long. Set them before Run.
	OnEvent func(Event)
	OnFrame func(jpeg []byte)
	// SpoolDir is where the streams from the worker wait for their readers ("": the system's temporary directory);
	// spooled is what they hold there now (MaxSpooled).
	SpoolDir string
	spooled  atomic.Int64

	next    atomic.Uint32
	writeMu sync.Mutex

	mu     sync.Mutex
	calls  map[uint32]*call
	closed chan struct{}
	err    error
	once   sync.Once
}

// call is a request in flight. Whoever takes it out of Conn.calls ends it: the read loop with an answer on done, or
// forget and shut by setting fail and closing done.
type call struct {
	done chan answer
	fail error
	// A stream from the worker: the kind it comes with, where its bytes go and what they hashed to.
	kind byte
	sp   *spool
	h    hash.Hash
	n    int64
}

type answer struct {
	ok     bool
	result json.RawMessage
	err    *Error
}

// New wraps a WebSocket the worker dialed. Run reads it.
func New(ws *websocket.Conn, log *slog.Logger) *Conn {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ws.SetReadLimit(MaxMessage)
	return &Conn{ws: ws, log: log, calls: map[uint32]*call{}, closed: make(chan struct{})}
}

// Done is closed when the connection ended.
func (c *Conn) Done() <-chan struct{} { return c.closed }

// Err is why the connection ended (nil while it runs).
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close ends the connection; every call in flight fails with ErrClosed.
func (c *Conn) Close(reason string) {
	c.shut(ErrClosed)
	// The closing handshake waits for the worker's answer (up to 5 s), which a container being removed never sends.
	go func() { _ = c.ws.Close(websocket.StatusNormalClosure, reason) }()
}

func (c *Conn) shut(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		calls := c.calls
		c.calls = map[uint32]*call{}
		c.mu.Unlock()
		for _, cl := range calls {
			if cl.sp != nil {
				cl.sp.finish(ErrClosed)
			}
			cl.fail = ErrClosed
			close(cl.done)
		}
		close(c.closed)
	})
}

// Run reads the connection until it ends; then every call in flight fails.
func (c *Conn) Run(ctx context.Context) error {
	defer c.ws.CloseNow() //nolint:errcheck // best effort at the end
	for {
		typ, data, err := c.ws.Read(ctx)
		if err != nil {
			c.shut(ErrClosed)
			return err
		}
		if typ == websocket.MessageBinary {
			c.binary(data)
			continue
		}
		c.text(data)
	}
}

func (c *Conn) binary(data []byte) {
	kind, id, payload, err := ParseFrame(data)
	if err != nil {
		return
	}
	if kind == KindLive {
		if c.OnFrame != nil && len(payload) > 0 && len(payload) <= MaxFrame {
			c.OnFrame(payload)
		}
		return
	}
	c.mu.Lock()
	cl := c.calls[id]
	c.mu.Unlock()
	if cl == nil || cl.sp == nil || cl.kind != kind {
		return // a chunk nobody waits for: a stream that was given up
	}
	if len(payload) > ChunkSize {
		cl.sp.finish(ErrStream) // a chunk larger than any the protocol sends (SR2 L6)
		return
	}
	cl.n += int64(len(payload))
	cl.h.Write(payload)
	cl.sp.write(payload) // never waits for the reader: a spool, not a pipe (SR1 H3)
}

func (c *Conn) text(data []byte) {
	// An event first: its fields are its own (a download's "id" may be a string), so only "ev" is read here.
	var ev struct {
		Ev string `json:"ev"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		c.log.Warn("a worker message is not JSON")
		return
	}
	if ev.Ev != "" && len(data) > MaxEvent {
		c.log.Warn("a worker event is too large: dropped", "event", safeName(ev.Ev), "bytes", len(data))
		return
	}
	if ev.Ev != "" {
		if c.OnEvent != nil {
			c.OnEvent(Event{Name: ev.Ev, Raw: append(json.RawMessage(nil), data...)})
		}
		return
	}
	var in inbound
	if err := json.Unmarshal(data, &in); err != nil || in.ID == nil {
		c.log.Warn("a worker message is neither an answer nor an event")
		return
	}
	c.mu.Lock()
	cl := c.calls[*in.ID]
	delete(c.calls, *in.ID)
	c.mu.Unlock()
	if cl == nil {
		return // an answer that came after its timeout
	}
	a := answer{ok: in.OK, result: in.Result, err: in.Error}
	if !in.OK && a.err == nil {
		a.err = &Error{Code: "failed"}
	}
	if cl.sp != nil {
		var sum [32]byte
		copy(sum[:], cl.h.Sum(nil))
		switch {
		case !a.ok:
			cl.sp.finish(a.err)
		case checkStream(a.result, cl.n, sum) != nil:
			cl.sp.finish(ErrStream)
		default:
			cl.sp.finish(nil)
		}
	}
	cl.done <- a
}

// checkStream compares a stream's answer with what arrived: a size or a hash the answer names must match.
func checkStream(result json.RawMessage, n int64, sum [32]byte) error {
	var si StreamInfo
	if len(result) == 0 || json.Unmarshal(result, &si) != nil {
		return nil
	}
	if si.Size != nil && *si.Size != n {
		return ErrStream
	}
	if si.SHA256 != "" && si.SHA256 != hex.EncodeToString(sum[:]) {
		return ErrStream
	}
	return nil
}

func (c *Conn) register(cl *call) (uint32, error) {
	id := c.next.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return 0, ErrClosed
	}
	c.calls[id] = cl
	return id, nil
}

// forget ends a call that gets no answer any more, with err.
func (c *Conn) forget(id uint32, err error) {
	c.mu.Lock()
	cl := c.calls[id]
	delete(c.calls, id)
	c.mu.Unlock()
	if cl == nil {
		return
	}
	if cl.sp != nil {
		cl.sp.finish(err)
	}
	cl.fail = err
	close(cl.done)
}

func (c *Conn) write(ctx context.Context, typ websocket.MessageType, b []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.Write(ctx, typ, b); err != nil {
		return fmt.Errorf("%w: %w", ErrClosed, err)
	}
	return nil
}

func (c *Conn) send(ctx context.Context, id uint32, op string, args any) error {
	raw, err := json.Marshal(Request{ID: id, Op: op, Args: args})
	if err != nil {
		return err
	}
	return c.write(ctx, websocket.MessageText, raw)
}

func (c *Conn) wait(ctx context.Context, id uint32, cl *call, timeout time.Duration) (json.RawMessage, error) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case a, ok := <-cl.done:
		if !ok {
			return nil, cl.fail
		}
		if !a.ok {
			return nil, a.err
		}
		return a.result, nil
	case <-t.C:
		c.forget(id, ErrTimeout)
		return nil, ErrTimeout
	case <-ctx.Done():
		c.forget(id, ctx.Err())
		return nil, ctx.Err()
	}
}

// Call sends op with args and waits for its answer, at most timeout (0: the op's own, Timeout). A refusal is an
// *Error.
func (c *Conn) Call(ctx context.Context, op string, args any, timeout time.Duration) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = Timeout(op)
	}
	cl := &call{done: make(chan answer, 1)}
	id, err := c.register(cl)
	if err != nil {
		return nil, err
	}
	if err := c.send(ctx, id, op, args); err != nil {
		c.forget(id, ErrClosed)
		return nil, err
	}
	return c.wait(ctx, id, cl, timeout)
}

// Stream is the bytes a worker streams in answer to a request.
type Stream struct {
	sp   *spool
	conn *Conn
	id   uint32
	cl   *call
	ctx  context.Context
	t    time.Duration

	once     sync.Once
	finished chan struct{}
	result   json.RawMessage
	err      error
}

// Read gives the stream's bytes; io.EOF once the answer arrived and matched the stream.
func (s *Stream) Read(p []byte) (int, error) { return s.sp.Read(p) }

// Close stops reading: the rest of the stream is discarded.
func (s *Stream) Close() error { return s.sp.Close() }

// Result waits for the worker's answer.
func (s *Stream) Result() (json.RawMessage, error) {
	s.once.Do(func() {
		s.result, s.err = s.conn.wait(s.ctx, s.id, s.cl, s.t)
		close(s.finished)
	})
	return s.result, s.err
}

// Fetch sends op and gives the bytes the worker streams for it with kind, at most limit of them (0: no limit; past it
// the stream ends with ErrTooLarge). Read the stream to its end (or Close it), then call Result.
func (c *Conn) Fetch(ctx context.Context, op string, args any, kind byte, timeout time.Duration,
	limit int64) (*Stream, error) {
	if timeout <= 0 {
		timeout = Timeout(op)
	}
	sp, err := newSpool(c.SpoolDir, limit, &c.spooled)
	if err != nil {
		return nil, err
	}
	cl := &call{done: make(chan answer, 1), kind: kind, sp: sp, h: sha256.New()}
	id, err := c.register(cl)
	if err != nil {
		_ = sp.Close()
		return nil, err
	}
	if err := c.send(ctx, id, op, args); err != nil {
		c.forget(id, ErrClosed)
		_ = sp.Close()
		return nil, err
	}
	s := &Stream{sp: sp, conn: c, id: id, cl: cl, ctx: ctx, t: timeout, finished: make(chan struct{})}
	// A stream whose answer never comes still ends: the timeout ends the spool, so a reader is never stuck.
	go func() {
		t := time.NewTimer(timeout)
		defer t.Stop()
		select {
		case <-t.C:
			c.forget(id, ErrTimeout)
		case <-ctx.Done():
			c.forget(id, ctx.Err())
		case <-c.closed:
		case <-s.finished:
		}
	}()
	return s, nil
}

// FetchAll is Fetch into memory, at most limit bytes: for a screenshot.
func (c *Conn) FetchAll(ctx context.Context, op string, args any, kind byte, limit int64) ([]byte, json.RawMessage, error) {
	s, err := c.Fetch(ctx, op, args, kind, 0, limit+1)
	if err != nil {
		return nil, nil, err
	}
	data, rerr := io.ReadAll(io.LimitReader(s, limit+1))
	_ = s.Close()
	res, err := s.Result()
	if err != nil {
		return nil, nil, err
	}
	if rerr != nil {
		return nil, nil, rerr
	}
	if int64(len(data)) > limit {
		return nil, nil, ErrStream
	}
	return data, res, nil
}

// Put sends op with args, adding "size" and "sha256" of src, then src in chunks of kind, and waits for the answer.
// size and sum describe src exactly; a worker that echoes them must echo the same.
func (c *Conn) Put(ctx context.Context, op string, args map[string]any, kind byte, src io.Reader, size int64,
	sum [32]byte) (json.RawMessage, error) {
	a := maps.Clone(args)
	if a == nil {
		a = map[string]any{}
	}
	a["size"] = size
	a["sha256"] = hex.EncodeToString(sum[:])
	cl := &call{done: make(chan answer, 1)}
	id, err := c.register(cl)
	if err != nil {
		return nil, err
	}
	if err := c.send(ctx, id, op, a); err != nil {
		c.forget(id, ErrClosed)
		return nil, err
	}
	buf := make([]byte, ChunkSize)
	var sent int64
	h := sha256.New()
	for {
		n, rerr := io.ReadFull(src, buf)
		if n > 0 {
			h.Write(buf[:n])
			sent += int64(n)
			if err := c.write(ctx, websocket.MessageBinary, Frame(kind, id, buf[:n])); err != nil {
				c.forget(id, ErrClosed)
				return nil, err
			}
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			c.forget(id, ErrClosed)
			return nil, rerr
		}
	}
	if sent != size || !bytes.Equal(h.Sum(nil), sum[:]) {
		c.forget(id, ErrClosed)
		return nil, ErrStream // the source changed under us; the worker gets less than it was told
	}
	res, err := c.wait(ctx, id, cl, Timeout(op))
	if err != nil {
		return nil, err
	}
	if checkStream(res, size, sum) != nil {
		return nil, ErrStream
	}
	return res, nil
}

// safeName keeps an event name to [a-z_.], at most 32 characters, for a log line.
func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || r == '_' || r == '.' {
			b.WriteRune(r)
		}
		if b.Len() >= 32 {
			break
		}
	}
	return b.String()
}

package worker

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

// A spool carries one stream from the worker to its reader without ever making the connection's read loop wait for
// that reader (SR1 H3: one slow reader, or one waiting for a lock, stalled every stream, call and frame of the
// worker). The read loop appends each chunk to a file; the reader takes them in order, waiting only for chunks still
// to come. The file is unlinked as soon as it is made, so a crash leaves no file behind, and its chunks are sealed
// with AES-256-GCM under a key that exists only in this process's memory, so the disk never holds a person's bytes
// in the clear. A stream may not grow past its max.

// ErrTooLarge is a stream that went past the most its reader takes.
var ErrTooLarge = errors.New("worker: the stream is larger than allowed")

// spooled is what all spools take on disk now.
var spooled atomic.Int64

// Spooled is how many bytes the spools of every stream take on disk now (for the module's disk budget).
func Spooled() int64 { return spooled.Load() }

type spool struct {
	w, r *os.File
	aead cipher.AEAD
	max  int64
	own  *atomic.Int64 // what all spools of its worker hold (MaxSpooled), nil: no worker of its own

	mu        sync.Mutex
	more      *sync.Cond
	committed int64 // bytes of whole records in the file
	records   uint64
	size      int64 // plaintext bytes taken in
	end       bool  // no more chunks
	err       error // why the stream ended badly (nil: io.EOF at its end)
	closed    bool  // the reader is done

	// the reader's side, only its own goroutine uses them
	off  int64
	next uint64
	buf  []byte
}

func newSpool(dir string, limit int64, own *atomic.Int64) (*spool, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	clear(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	w, err := os.CreateTemp(dir, ".spool-*")
	if err != nil {
		return nil, err
	}
	r, err := os.Open(w.Name())
	if err != nil {
		_ = w.Close()
		_ = os.Remove(w.Name())
		return nil, err
	}
	_ = os.Remove(w.Name()) // the two handles keep it while the stream lives
	s := &spool{w: w, r: r, aead: aead, max: limit, own: own}
	s.more = sync.NewCond(&s.mu)
	return s, nil
}

func (s *spool) nonce(i uint64) []byte {
	n := make([]byte, s.aead.NonceSize())
	binary.BigEndian.PutUint64(n[len(n)-8:], i)
	return n
}

// write appends a chunk; the read loop calls it and it never waits for the reader. A chunk past max, or one the disk
// does not take, ends the stream with an error.
func (s *spool) write(chunk []byte) {
	s.mu.Lock()
	if s.end || s.closed {
		s.mu.Unlock()
		return
	}
	if s.max > 0 && s.size+int64(len(chunk)) > s.max {
		s.mu.Unlock()
		s.finish(ErrTooLarge)
		return
	}
	i := s.records
	s.mu.Unlock()
	n := int64(4 + len(chunk) + s.aead.Overhead())
	if s.own != nil && s.own.Add(n) > MaxSpooled {
		s.own.Add(-n)
		s.finish(ErrTooLarge) // the worker's streams hold too much at once (SR2 L6)
		return
	}
	rec := make([]byte, 4, n)
	rec = s.aead.Seal(rec, s.nonce(i), chunk, nil)
	binary.BigEndian.PutUint32(rec[:4], uint32(len(rec)-4)) //nolint:gosec // G115: a chunk is at most MaxMessage
	if _, err := s.w.Write(rec); err != nil {
		s.unown(n)
		s.finish(err)
		return
	}
	s.mu.Lock()
	if s.closed { // the reader went meanwhile: its file is gone, and so is what it took
		s.mu.Unlock()
		s.unown(n)
		return
	}
	s.records++
	s.committed += n
	spooled.Add(n)
	s.size += int64(len(chunk))
	s.more.Broadcast()
	s.mu.Unlock()
}

func (s *spool) unown(n int64) {
	if s.own != nil {
		s.own.Add(-n)
	}
}

// finish ends the stream: io.EOF for the reader after the last chunk when err is nil, err otherwise. The first call
// counts.
func (s *spool) finish(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.end {
		return
	}
	s.end, s.err = true, err
	s.more.Broadcast()
}

// Read gives the stream's bytes in order, waiting for the chunks still to come.
func (s *spool) Read(p []byte) (int, error) {
	for len(s.buf) == 0 {
		s.mu.Lock()
		for s.off >= s.committed && !s.end && !s.closed {
			s.more.Wait()
		}
		closed, committed, end, err := s.closed, s.committed, s.end, s.err
		s.mu.Unlock()
		switch {
		case closed:
			return 0, io.ErrClosedPipe
		case s.off < committed:
			if rerr := s.readRecord(); rerr != nil {
				s.finish(rerr)
				return 0, rerr
			}
		case end && err != nil:
			return 0, err
		case end:
			return 0, io.EOF
		}
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func (s *spool) readRecord() error {
	var head [4]byte
	if _, err := s.r.ReadAt(head[:], s.off); err != nil {
		return err
	}
	rec := make([]byte, binary.BigEndian.Uint32(head[:]))
	if _, err := s.r.ReadAt(rec, s.off+4); err != nil {
		return err
	}
	plain, err := s.aead.Open(rec[:0], s.nonce(s.next), rec, nil)
	if err != nil {
		return err
	}
	s.off += 4 + int64(len(rec))
	s.next++
	s.buf = plain
	return nil
}

// Close ends the reader's side: chunks still coming are dropped, and the file goes.
func (s *spool) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	spooled.Add(-s.committed)
	s.unown(s.committed)
	s.more.Broadcast()
	s.mu.Unlock()
	_ = s.r.Close()
	return s.w.Close()
}

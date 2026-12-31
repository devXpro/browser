// Package seal is the module's encryption at rest (design §4): keys derived from the hub's key-encryption key and a
// chunked AES-256-GCM stream for every file the module keeps on /data.
//
// Keys. Every key is HKDF-SHA256 of the KEK with the module id as the salt and an info that names its use:
//
//	browser/profile/<person>   the person's browser profiles
//	browser/files/<person>     the person's downloaded files and their index
//	browser/person/<person>    the person's own state (Vault pairing, sites)
//	browser/registry           the module's registry (people, published links)
//	browser/person-hash        the key of the person directories' names (HMAC-SHA256 of the person id)
//
// Stream. A sealed file is a header, then chunks:
//
//	header  "fhbs" | version 1 | 32 random bytes of salt                     (37 bytes)
//	chunk   AES-256-GCM of up to ChunkSize bytes, tag included
//
// Each file has its own key: HKDF-SHA256 of the use's key, salt the header's, info "browser/chunks/" + the file's
// binding (e.g. "profile" or "file/<id>"), so a file opens only in the role it was written for. The nonce of chunk i
// is i (big-endian, 12 bytes); the associated data is the header and one byte, 1 on the last chunk and 0 on every
// other. A stream always ends with a last chunk (an empty one when the plaintext fills the chunks exactly), so a
// truncated, extended or reordered file never opens.
package seal

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
)

// KeySize is the size of the KEK and of every derived key.
const KeySize = 32

// ChunkSize is the plaintext size of a full chunk.
const ChunkSize = 64 << 10

const (
	magic      = "fhbs"
	version    = 1
	saltSize   = 32
	headerSize = len(magic) + 1 + saltSize
	tagSize    = 16
	nonceSize  = 12
)

// ErrOpen is any sealed stream that does not open: another key or binding, a damaged, truncated or extended file.
var ErrOpen = errors.New("seal: the sealed data does not open")

// LoadKEK reads the key-encryption key: 32 random bytes in base64 in the file the hub mounts ($HUB_KEK_FILE). The
// error never holds the file's content.
func LoadKEK(path string) ([]byte, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the path is the deployer's $HUB_KEK_FILE
	if err != nil {
		return nil, errors.New("seal: the KEK file cannot be read")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) != KeySize {
		return nil, errors.New("seal: the KEK must be 32 bytes in base64")
	}
	return key, nil
}

// Keys derives the module's keys from the KEK.
type Keys struct {
	kek    []byte
	module string
}

// NewKeys is the key derivation for module (the hub module id, the HKDF salt) under kek.
func NewKeys(kek []byte, module string) (*Keys, error) {
	if len(kek) != KeySize {
		return nil, errors.New("seal: the KEK is 32 bytes")
	}
	if module == "" {
		return nil, errors.New("seal: no module id")
	}
	return &Keys{kek: append([]byte(nil), kek...), module: module}, nil
}

// Derive is the key for info.
func (k *Keys) Derive(info string) []byte {
	out, err := hkdf.Key(sha256.New, k.kek, []byte(k.module), info, KeySize)
	if err != nil {
		panic(err) // unreachable: SHA-256 and 32 bytes are within HKDF's limits
	}
	return out
}

// Profile is the key of a person's profiles. Every person key is derived from the account and the person together
// (length-prefixed), so that a person id never names the same keys or directories in two families (SR1 L1).
func (k *Keys) Profile(acc, person string) []byte {
	return k.Derive("browser/profile/" + pair(acc, person))
}

// Files is the key of a person's files and their index.
func (k *Keys) Files(acc, person string) []byte {
	return k.Derive("browser/files/" + pair(acc, person))
}

// Person is the key of a person's own state.
func (k *Keys) Person(acc, person string) []byte {
	return k.Derive("browser/person/" + pair(acc, person))
}

// Registry is the key of the module's registry.
func (k *Keys) Registry() []byte { return k.Derive("browser/registry") }

// PersonHash is the name of a person's directories: hex of the first 16 bytes of HMAC-SHA256 under the person-hash
// key, of the account and the person. It does not reveal either.
func (k *Keys) PersonHash(acc, person string) string {
	m := hmac.New(sha256.New, k.Derive("browser/person-hash"))
	m.Write([]byte(pair(acc, person)))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// pair is acc and person, each prefixed with its length: no two pairs give the same text.
func pair(acc, person string) string {
	return strconv.Itoa(len(acc)) + ":" + acc + "/" + strconv.Itoa(len(person)) + ":" + person
}

// fileKey is the key of one sealed file.
func fileKey(key, salt []byte, binding string) ([]byte, error) {
	if len(key) != KeySize {
		return nil, errors.New("seal: a key is 32 bytes")
	}
	return hkdf.Key(sha256.New, key, salt, "browser/chunks/"+binding, KeySize)
}

func newGCM(key []byte) (cipher.AEAD, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(c)
}

func nonce(i uint64) []byte {
	n := make([]byte, nonceSize)
	binary.BigEndian.PutUint64(n[nonceSize-8:], i)
	return n
}

func aad(header []byte, last bool) []byte {
	a := make([]byte, len(header)+1)
	copy(a, header)
	if last {
		a[len(header)] = 1
	}
	return a
}

// Writer seals what is written to it, chunk by chunk, into an underlying writer. Close writes the last chunk; a
// stream not closed does not open.
type Writer struct {
	dst    io.Writer
	gcm    cipher.AEAD
	header []byte
	buf    []byte
	n      uint64
	closed bool
	err    error
}

// NewWriter starts a sealed stream for binding under key into dst: it writes the header at once.
func NewWriter(dst io.Writer, key []byte, binding string) (*Writer, error) {
	salt := make([]byte, saltSize)
	_, _ = rand.Read(salt)
	return newWriter(dst, key, binding, salt)
}

// newWriter is NewWriter with the header's salt given.
func newWriter(dst io.Writer, key []byte, binding string, salt []byte) (*Writer, error) {
	header := make([]byte, headerSize)
	copy(header, magic)
	header[len(magic)] = version
	copy(header[len(magic)+1:], salt)
	fk, err := fileKey(key, header[len(magic)+1:], binding)
	if err != nil {
		return nil, err
	}
	g, err := newGCM(fk)
	clear(fk)
	if err != nil {
		return nil, err
	}
	if _, err := dst.Write(header); err != nil {
		return nil, err
	}
	return &Writer{dst: dst, gcm: g, header: header, buf: make([]byte, 0, ChunkSize)}, nil
}

// Write seals p.
func (w *Writer) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if w.closed {
		return 0, errors.New("seal: write after close")
	}
	written := 0
	for len(p) > 0 {
		room := ChunkSize - len(w.buf)
		take := min(room, len(p))
		w.buf = append(w.buf, p[:take]...)
		p = p[take:]
		written += take
		if len(w.buf) == ChunkSize && len(p) > 0 {
			// A full chunk is sealed only once more data follows: the last chunk is known at Close.
			if err := w.flush(false); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (w *Writer) flush(last bool) error {
	out := w.gcm.Seal(nil, nonce(w.n), w.buf, aad(w.header, last))
	clear(w.buf)
	w.buf = w.buf[:0]
	w.n++
	if _, err := w.dst.Write(out); err != nil {
		w.err = err
		return err
	}
	return nil
}

// Close seals the last chunk. It does not close the underlying writer.
func (w *Writer) Close() error {
	if w.err != nil {
		return w.err
	}
	if w.closed {
		return nil
	}
	w.closed = true
	if len(w.buf) == ChunkSize {
		// A full buffer at the end: seal it as a middle chunk and end with an empty last one.
		if err := w.flush(false); err != nil {
			return err
		}
	}
	return w.flush(true)
}

// Reader opens a sealed stream.
type Reader struct {
	src    io.Reader
	gcm    cipher.AEAD
	header []byte
	in     []byte
	next   []byte // the chunk read ahead, to tell whether the current one is the last
	plain  []byte
	n      uint64
	done   bool
	err    error
}

// NewReader opens the sealed stream src for binding under key. It reads and checks the header at once.
func NewReader(src io.Reader, key []byte, binding string) (*Reader, error) {
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(src, header); err != nil {
		return nil, ErrOpen
	}
	if string(header[:len(magic)]) != magic || header[len(magic)] != version {
		return nil, ErrOpen
	}
	fk, err := fileKey(key, header[len(magic)+1:], binding)
	if err != nil {
		return nil, err
	}
	g, err := newGCM(fk)
	clear(fk)
	if err != nil {
		return nil, err
	}
	r := &Reader{src: src, gcm: g, header: header, in: make([]byte, ChunkSize+tagSize)}
	first, err := r.readChunk()
	if err != nil {
		return nil, err
	}
	r.next = first
	return r, nil
}

// readChunk reads one sealed chunk (up to ChunkSize plus the tag); an empty answer means the end of the input.
func (r *Reader) readChunk() ([]byte, error) {
	n, err := io.ReadFull(r.src, r.in)
	switch {
	case err == nil:
		return append([]byte(nil), r.in[:n]...), nil
	case errors.Is(err, io.ErrUnexpectedEOF):
		return append([]byte(nil), r.in[:n]...), nil
	case errors.Is(err, io.EOF):
		return nil, nil
	default:
		return nil, err
	}
}

// Read gives the opened plaintext. A stream that does not end with an authentic last chunk is ErrOpen.
func (r *Reader) Read(p []byte) (int, error) {
	for len(r.plain) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.done {
			return 0, io.EOF
		}
		if err := r.advance(); err != nil {
			r.err = err
			return 0, err
		}
	}
	n := copy(p, r.plain)
	r.plain = r.plain[n:]
	return n, nil
}

func (r *Reader) advance() error {
	cur := r.next
	if len(cur) < tagSize {
		return ErrOpen // the input ended before a last chunk
	}
	var last bool
	if len(cur) < ChunkSize+tagSize {
		last = true // a short chunk is always the last one
	} else {
		nxt, err := r.readChunk()
		if err != nil {
			return err
		}
		last = len(nxt) == 0
		r.next = nxt
	}
	plain, err := r.gcm.Open(nil, nonce(r.n), cur, aad(r.header, last))
	if err != nil {
		return ErrOpen
	}
	r.n++
	r.plain = plain
	if last {
		// Nothing may follow the last chunk.
		if len(cur) < ChunkSize+tagSize {
			extra, err := r.readChunk()
			if err != nil {
				return err
			}
			if len(extra) > 0 {
				return ErrOpen
			}
		}
		r.done = true
	}
	return nil
}

// Seal seals a small value at once (an index, a state).
func Seal(key []byte, binding string, plain []byte) ([]byte, error) {
	salt := make([]byte, saltSize)
	_, _ = rand.Read(salt)
	return sealSalted(key, binding, plain, salt)
}

func sealSalted(key []byte, binding string, plain, salt []byte) ([]byte, error) {
	var b bytes.Buffer
	w, err := newWriter(&b, key, binding, salt)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(plain); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Deterministic seals a small value as Seal does, but the same key, binding and value always give the same bytes: the
// header's salt is an HMAC of the value under a key of its own (derived from key and binding) instead of random. The
// file key, and with it every nonce, is then fresh for every distinct value and reused only for the very same value,
// which seals to the very same bytes; so it reveals nothing but that two sealed values are equal. For values a
// document repeats on every read (the download tokens). Open opens it as any sealed value.
func Deterministic(key []byte, binding string, plain []byte) ([]byte, error) {
	if len(key) != KeySize {
		return nil, errors.New("seal: a key is 32 bytes")
	}
	sk, err := hkdf.Key(sha256.New, key, nil, "browser/fixed-salt/"+binding, KeySize)
	if err != nil {
		return nil, err
	}
	m := hmac.New(sha256.New, sk)
	clear(sk)
	m.Write(plain)
	return sealSalted(key, binding, plain, m.Sum(nil))
}

// Open opens what Seal sealed.
func Open(key []byte, binding string, sealed []byte) ([]byte, error) {
	r, err := NewReader(bytes.NewReader(sealed), key, binding)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

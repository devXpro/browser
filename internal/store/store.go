// Package store keeps what the module holds on /data, every file sealed (package seal, design §4):
//
//	profiles/<person hash>/current.sealed     the person's browser profile (an archive the worker made)
//	profiles/<person hash>/previous.sealed    the copy before the last save
//	files/<person hash>/<file id>.sealed      a downloaded file
//	files/<person hash>/index.sealed          the person's files: names, types, sizes, share links
//	people/<person hash>/state.sealed         the person's own state: the Vault pairing, sites, pending clears
//	registry.sealed                           the module's registry: who has data, published links by token hash
//
// A person's directories are named by an HMAC of the person id, so /data shows no ids. Only that person's keys open
// that person's files: the profile, files and state keys are derived from the KEK and the person id. Writes are
// atomic (a temporary file, fsync, rename), and a profile save keeps the copy it replaces.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/browser/internal/seal"
)

// Caps (design §4; settings constants of the module).
const (
	DefaultFileMax    = 100 << 20 // one file
	DefaultPersonMax  = 1 << 30   // all of a person's files
	DefaultProfileMax = 512 << 20 // one profile archive: a page that stuffs its storage cannot fill /data
	DefaultDiskBudget = 10 << 30  // all profiles, files and spools of the module together (SR1 L14)
	DefaultLinkTTL    = 24 * time.Hour
	MaxLinkTTL        = 720 * time.Hour
	MaxFiles          = 1000 // files a person keeps
)

// How long downloads stay (SR2 M2).
const (
	FileKeep = 30 * 24 * time.Hour // a download nobody shares goes after this long
)

// Errors.
var (
	ErrNotFound   = errors.New("store: not found")
	ErrNoProfile  = errors.New("store: no saved profile")
	ErrTooLarge   = errors.New("store: the file is larger than a file may be")
	ErrQuota      = errors.New("store: the person's files would pass their cap")
	ErrTooMany    = errors.New("store: the person keeps too many files")
	ErrBadProfile = errors.New("store: the profile is larger than a profile may be")
)

// Person names a person of an account, as the hub's identity does (acc, sub).
type Person struct {
	Acc string `json:"acc"`
	ID  string `json:"person"`
}

// Config is what a store needs.
type Config struct {
	Dir        string // $HUB_DATA_DIR
	Keys       *seal.Keys
	FileMax    int64 // 0: DefaultFileMax
	PersonMax  int64 // 0: DefaultPersonMax
	ProfileMax int64 // 0: DefaultProfileMax
	// DiskBudget is the most all profiles, files and spools together may take (0: DefaultDiskBudget); Spooled, when
	// set, says how many bytes the spools take now (they are unlinked files a walk does not see).
	DiskBudget int64
	Spooled    func() int64
	Now        func() time.Time

	// ProfileReserve is the part of the budget only profile saves may use (0: a quarter of it) (SR2 M2).
	ProfileReserve int64
}

// Store is the module's data on disk. It is safe for concurrent use.
type Store struct {
	cfg Config

	mu    sync.Mutex
	locks map[string]*sync.Mutex // per person hash
	reg   sync.Mutex             // the registry
	// registry is the registry in memory, regErr why it did not open at start (then it is not used).
	registry *registry
	regErr   error
}

// New opens the store under cfg.Dir, creating its directories.
func New(cfg Config) (*Store, error) {
	if cfg.Keys == nil || cfg.Dir == "" {
		return nil, errors.New("store: a directory and keys are required")
	}
	if cfg.FileMax <= 0 {
		cfg.FileMax = DefaultFileMax
	}
	if cfg.PersonMax <= 0 {
		cfg.PersonMax = DefaultPersonMax
	}
	if cfg.DiskBudget <= 0 {
		cfg.DiskBudget = DefaultDiskBudget
	}
	if cfg.ProfileReserve <= 0 {
		cfg.ProfileReserve = cfg.DiskBudget / 4
	}
	if cfg.ProfileMax <= 0 {
		cfg.ProfileMax = DefaultProfileMax
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	for _, d := range []string{"profiles", "files", "people", "spool"} {
		if err := os.MkdirAll(filepath.Join(cfg.Dir, d), 0o700); err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
	}
	s := &Store{cfg: cfg, locks: map[string]*sync.Mutex{}}
	s.loadRegistry()
	s.sweepTemps()
	return s, nil
}

// FileMax is the cap of one file in force.
func (s *Store) FileMax() int64 { return s.cfg.FileMax }

// PersonMax is the cap of a person's files in force.
func (s *Store) PersonMax() int64 { return s.cfg.PersonMax }

// SpoolDir is where streams from a worker wait for their readers (sealed, and unlinked at once).
func (s *Store) SpoolDir() string { return filepath.Join(s.cfg.Dir, "spool") }

// ProfileMax is the cap of one profile archive in force.
func (s *Store) ProfileMax() int64 { return s.cfg.ProfileMax }

func (s *Store) lock(p Person) func() {
	h := s.cfg.Keys.PersonHash(p.Acc, p.ID)
	s.mu.Lock()
	l := s.locks[h]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[h] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (s *Store) profileDir(p Person) string {
	return filepath.Join(s.cfg.Dir, "profiles", s.cfg.Keys.PersonHash(p.Acc, p.ID))
}

func (s *Store) filesDir(p Person) string {
	return filepath.Join(s.cfg.Dir, "files", s.cfg.Keys.PersonHash(p.Acc, p.ID))
}

func (s *Store) peopleDir(p Person) string {
	return filepath.Join(s.cfg.Dir, "people", s.cfg.Keys.PersonHash(p.Acc, p.ID))
}

// ---- profiles ----

// SaveProfile seals the archive read from src as the person's current profile, keeping the one it replaces as the
// previous copy. A src larger than the profile cap is ErrBadProfile and changes nothing.
func (s *Store) SaveProfile(p Person, src io.Reader) (int64, error) { // the caps as they are now
	return s.SaveProfileCapped(p, src, 0, 0)
}

// SaveProfileCapped is SaveProfile with the person's ProfileCap and the family's limit as they were when the session
// started (0: as they are now; R3-I4, R4-I3): a family whose share shrank since still saves its profiles, within
// the limits it started with.
func (s *Store) SaveProfileCapped(p Person, src io.Reader, limit, familyLimit int64) (int64, error) {
	if limit <= 0 {
		limit = s.ProfileCap(p)
	}
	_ = s.remember(p) // the family's share and use count the person from their first save on
	if familyLimit <= 0 {
		familyLimit = max(s.share(p), limit)
	}
	dir := s.profileDir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	// Sealed into a temporary file of its own without the person's lock: a slow stream never holds up the person's
	// other work (SR1 H3). The lock is only for the renames.
	n, tmp, err := s.sealToTemp(dir, s.cfg.Keys.Profile(p.Acc, p.ID), "profile", src, min(limit, s.cfg.ProfileMax))
	if err != nil {
		if errors.Is(err, errOverLimit) {
			return n, ErrBadProfile
		}
		return n, err
	}
	unlock := s.lock(p)
	defer unlock()
	cur, prev := filepath.Join(dir, "current.sealed"), filepath.Join(dir, "previous.sealed")
	freed := int64(0)
	if _, err := os.Stat(cur); err == nil {
		freed = fileSize(prev) // the rotation drops the previous copy
	}
	if !s.fitsProfile(p, freed, familyLimit) {
		_ = os.Remove(tmp)
		return n, ErrDiskFull // the profiles as they were stay (SR1 L14)
	}
	if _, err := os.Stat(cur); err == nil {
		if err := os.Rename(cur, prev); err != nil {
			_ = os.Remove(tmp)
			return n, err
		}
	}
	if err := os.Rename(tmp, cur); err != nil {
		_ = os.Remove(tmp)
		return n, err
	}
	return n, syncDir(dir)
}

// Profile is a saved profile that opened in full: its plaintext size and SHA-256, and a way to read it.
type Profile struct {
	Size   int64
	SHA256 [32]byte
	path   string
	key    []byte

	// Previous is the copy before the last save (ProfileCopies).
	Previous bool
}

// Open reads the profile's plaintext again.
func (pr *Profile) Open() (io.ReadCloser, error) {
	f, err := os.Open(pr.path)
	if err != nil {
		return nil, err
	}
	r, err := seal.NewReader(f, pr.key, "profile")
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return readCloser{Reader: r, Closer: f}, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// Profile checks the person's current profile in full and gives it; when it does not open (damaged, half
// written), the previous copy. ErrNoProfile when neither exists or opens.
func (s *Store) Profile(p Person) (*Profile, error) {
	unlock := s.lock(p)
	defer unlock()
	key := s.cfg.Keys.Profile(p.Acc, p.ID)
	for _, name := range []string{"current.sealed", "previous.sealed"} {
		path := filepath.Join(s.profileDir(p), name)
		size, sum, err := checkSealed(path, key, "profile")
		if err == nil {
			return &Profile{Size: size, SHA256: sum, path: path, key: key}, nil
		}
	}
	return nil, ErrNoProfile
}

// ProfileCopies are the person's saved profiles that open in full, the current copy first, then the previous one
// (Previous set); damaged says that a copy exists that does not open (a damaged or half written file). None: no
// saved profile, or none that opens.
func (s *Store) ProfileCopies(p Person) (copies []*Profile, damaged bool) {
	unlock := s.lock(p)
	defer unlock()
	key := s.cfg.Keys.Profile(p.Acc, p.ID)
	for i, name := range []string{"current.sealed", "previous.sealed"} {
		path := filepath.Join(s.profileDir(p), name)
		size, sum, err := checkSealed(path, key, "profile")
		switch {
		case err == nil:
			copies = append(copies, &Profile{Size: size, SHA256: sum, Previous: i == 1, path: path, key: key})
		case !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrNotFound):
			damaged = true
		}
	}
	return copies, damaged
}

// HasProfile reports whether a profile file exists (it is not opened).
func (s *Store) HasProfile(p Person) bool {
	_, err := os.Stat(filepath.Join(s.profileDir(p), "current.sealed"))
	if err == nil {
		return true
	}
	_, err = os.Stat(filepath.Join(s.profileDir(p), "previous.sealed"))
	return err == nil
}

// DeleteProfile removes both copies of the person's profile (a reset).
func (s *Store) DeleteProfile(p Person) error {
	unlock := s.lock(p)
	defer unlock()
	err := os.RemoveAll(s.profileDir(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func checkSealed(path string, key []byte, binding string) (int64, [32]byte, error) {
	var sum [32]byte
	f, err := os.Open(path) //nolint:gosec // G304: a path the store built
	if err != nil {
		return 0, sum, err
	}
	defer func() { _ = f.Close() }()
	r, err := seal.NewReader(f, key, binding)
	if err != nil {
		return 0, sum, err
	}
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return 0, sum, err
	}
	copy(sum[:], h.Sum(nil))
	return n, sum, nil
}

var errOverLimit = errors.New("store: over the limit")

// sealToTemp seals src into a new temporary file of dir and gives its plaintext size and path. More than limit
// bytes is errOverLimit (the file is removed).
func (s *Store) sealToTemp(dir string, key []byte, binding string, src io.Reader, limit int64) (int64, string, error) {
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return 0, "", err
	}
	tmp := f.Name()
	fail := func(n int64, err error) (int64, string, error) {
		_ = f.Close()
		_ = os.Remove(tmp)
		return n, "", err
	}
	w, err := seal.NewWriter(f, key, binding)
	if err != nil {
		return fail(0, err)
	}
	n, err := io.Copy(w, io.LimitReader(src, limit+1))
	if err != nil {
		return fail(n, err)
	}
	if n > limit {
		return fail(n, errOverLimit)
	}
	if err := w.Close(); err != nil {
		return fail(n, err)
	}
	if err := f.Sync(); err != nil {
		return fail(n, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return n, "", err
	}
	return n, tmp, nil
}

// ---- small sealed JSON files ----

func readJSON(path string, key []byte, binding string, v any) error {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: a path the store built
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	plain, err := seal.Open(key, binding, raw)
	if err != nil {
		return err
	}
	defer clear(plain)
	return json.Unmarshal(plain, v)
}

func writeJSON(path string, key []byte, binding string, v any) error {
	plain, err := json.Marshal(v)
	if err != nil {
		return err
	}
	sealed, err := seal.Seal(key, binding, plain)
	clear(plain)
	if err != nil {
		return err
	}
	return writeAtomic(path, sealed)
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: a directory the store built
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	_ = d.Sync() // not every file system syncs a directory; the rename is what matters
	return nil
}

// ---- person state ----

// Site is a site the person's profile may keep data for: a registrable domain the browser visited.
type Site struct {
	Domain   string    `json:"domain"`
	LastSeen time.Time `json:"last_seen"`
}

// State is a person's own state.
type State struct {
	Acc    string `json:"acc"`
	Person string `json:"person"`
	// Vault is the Vault pairing (package receiver's format), sealed with the rest; nil when not paired.
	Vault json.RawMessage `json:"vault,omitempty"`
	Sites []Site          `json:"sites,omitempty"`
	// PendingClears are sites whose data the worker deletes from the profile before the next launch.
	PendingClears []string `json:"pending_clears,omitempty"`
	// Trimmed are the sites whose stored data the last save left out, too much to keep (the worker says which).
	Trimmed []string `json:"trimmed,omitempty"`
	// VaultSeen is when Vault last answered the person's receiver, kept about once a minute: the next process says so
	// until it has asked itself (package receiver).
	VaultSeen time.Time `json:"vault_seen,omitzero"`
	// Lang is the language the person last read the tab in: the hand-off's alert speaks it.
	Lang string `json:"lang,omitempty"`
}

// State gives the person's state; a person the store does not know gets an empty one.
func (s *Store) State(p Person) (State, error) {
	unlock := s.lock(p)
	defer unlock()
	return s.readState(p)
}

func (s *Store) readState(p Person) (State, error) {
	var st State
	err := readJSON(filepath.Join(s.peopleDir(p), "state.sealed"), s.cfg.Keys.Person(p.Acc, p.ID), "state", &st)
	switch {
	case errors.Is(err, ErrNotFound):
		return State{Acc: p.Acc, Person: p.ID}, nil
	case err != nil:
		return State{}, err
	case st.Acc != p.Acc || st.Person != p.ID:
		// Never another person's state, even if a file was moved.
		return State{}, seal.ErrOpen
	}
	return st, nil
}

// UpdateState changes the person's state with fn and writes it, as one step under the person's lock.
func (s *Store) UpdateState(p Person, fn func(*State) error) error {
	unlock := s.lock(p)
	defer unlock()
	st, err := s.readState(p)
	if err != nil {
		return err
	}
	if err := fn(&st); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(s.peopleDir(p), "state.sealed"), s.cfg.Keys.Person(p.Acc, p.ID), "state",
		st); err != nil {
		return err
	}
	return s.remember(p)
}

// ---- files ----

// File is a file of a person's: a download.
type File struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Mime    string    `json:"mime"`
	Size    int64     `json:"size"`
	SHA256  string    `json:"sha256"`
	Created time.Time `json:"created"`
	Link    *Link     `json:"link,omitempty"`
	// Warned is when the person was told that this file is deleted soon (WarnExpiring).
	Warned time.Time `json:"warned,omitzero"`
}

// Link is a file's share link: a random 128-bit token on the module's public sub-path.
type Link struct {
	Token   string    `json:"token"`
	Created time.Time `json:"created"`
	// Expires is when the link stops working; zero: until it is removed.
	Expires time.Time `json:"expires,omitzero"`
}

// Live reports whether the link works at now.
func (l *Link) Live(now time.Time) bool {
	return l != nil && (l.Expires.IsZero() || now.Before(l.Expires))
}

type index struct {
	Files []File `json:"files"`
}

func (s *Store) indexPath(p Person) string { return filepath.Join(s.filesDir(p), "index.sealed") }

func (s *Store) readIndex(p Person) (index, error) {
	var ix index
	err := readJSON(s.indexPath(p), s.cfg.Keys.Files(p.Acc, p.ID), "index", &ix)
	if errors.Is(err, ErrNotFound) {
		return index{}, nil
	}
	return ix, err
}

func (s *Store) writeIndex(p Person, ix index) error {
	return writeJSON(s.indexPath(p), s.cfg.Keys.Files(p.Acc, p.ID), "index", ix)
}

// Files gives the person's files, newest first, and the bytes they use.
func (s *Store) Files(p Person) ([]File, int64, error) {
	unlock := s.lock(p)
	defer unlock()
	ix, err := s.readIndex(p)
	if err != nil {
		return nil, 0, err
	}
	var used int64
	for _, f := range ix.Files {
		used += f.Size
	}
	out := slices.Clone(ix.Files)
	slices.SortStableFunc(out, func(a, b File) int { return b.Created.Compare(a.Created) })
	return out, used, nil
}

// File gives one file of the person's.
func (s *Store) File(p Person, id string) (File, error) {
	unlock := s.lock(p)
	defer unlock()
	ix, err := s.readIndex(p)
	if err != nil {
		return File{}, err
	}
	for _, f := range ix.Files {
		if f.ID == id {
			return f, nil
		}
	}
	return File{}, ErrNotFound
}

// NewFileID is a new file id: "f-" and 16 hex digits.
func NewFileID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "f-" + hex.EncodeToString(b)
}

// ValidFileID reports whether id has the form of a file id.
func ValidFileID(id string) bool {
	if len(id) != 18 || !strings.HasPrefix(id, "f-") {
		return false
	}
	_, err := hex.DecodeString(id[2:])
	return err == nil && strings.ToLower(id) == id
}

// PutFile seals the file read from src into the person's files. A file over the file cap is ErrTooLarge, one that
// would take the person's files over their cap ErrQuota; neither leaves anything behind.
func (s *Store) PutFile(p Person, name, mime string, src io.Reader) (File, error) {
	// The room is looked up under the person's lock, the stream sealed without it (SR1 H3: a slow stream never holds
	// up the person's other work), and the lock taken again to check the room once more, rename and index.
	_, limit, err := s.room(p)
	if err != nil {
		return File{}, err
	}
	dir := s.filesDir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return File{}, err
	}
	id := NewFileID()
	h := sha256.New()
	n, tmp, err := s.sealToTemp(dir, s.cfg.Keys.Files(p.Acc, p.ID), "file/"+id, io.TeeReader(src, h), limit)
	if err != nil {
		if errors.Is(err, errOverLimit) {
			if n > s.cfg.FileMax {
				return File{}, ErrTooLarge
			}
			return File{}, ErrQuota
		}
		return File{}, err
	}
	unlock := s.lock(p)
	defer unlock()
	ix, limit, err := s.roomLocked(p)
	if err != nil || n > limit {
		_ = os.Remove(tmp)
		if err == nil {
			err = ErrQuota // another file took the room meanwhile
		}
		return File{}, err
	}
	if !s.fitsFile(p) {
		_ = os.Remove(tmp)
		return File{}, ErrDiskFull // SR1 L14
	}
	final := filepath.Join(dir, id+".sealed")
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return File{}, err
	}
	f := File{ID: id, Name: CleanName(name), Mime: CleanMime(mime, name), Size: n, SHA256: hexSum(h),
		Created: s.cfg.Now().UTC()}
	ix.Files = append(ix.Files, f)
	if err := s.writeIndex(p, ix); err != nil {
		_ = os.Remove(final)
		return File{}, err
	}
	if err := s.remember(p); err != nil {
		return File{}, err
	}
	return f, nil
}

// room is the person's index and the most the next file may hold (ErrTooMany when no file may come).
func (s *Store) room(p Person) (index, int64, error) {
	unlock := s.lock(p)
	defer unlock()
	return s.roomLocked(p)
}

func (s *Store) roomLocked(p Person) (index, int64, error) {
	ix, err := s.readIndex(p)
	if err != nil {
		return ix, 0, err
	}
	if len(ix.Files) >= MaxFiles {
		return ix, 0, ErrTooMany
	}
	var used int64
	for _, f := range ix.Files {
		used += f.Size
	}
	return ix, max(0, min(s.cfg.FileMax, s.cfg.PersonMax-used)), nil
}

func hexSum(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

// OpenFile gives a file of the person's and a reader of its plaintext.
func (s *Store) OpenFile(p Person, id string) (File, io.ReadCloser, error) {
	f, err := s.File(p, id)
	if err != nil {
		return File{}, nil, err
	}
	fh, err := os.Open(filepath.Join(s.filesDir(p), id+".sealed")) //nolint:gosec // G304: a path of a checked id
	if err != nil {
		return File{}, nil, ErrNotFound
	}
	r, err := seal.NewReader(fh, s.cfg.Keys.Files(p.Acc, p.ID), "file/"+id)
	if err != nil {
		_ = fh.Close()
		return File{}, nil, err
	}
	return f, readCloser{Reader: r, Closer: fh}, nil
}

// DeleteFile removes a file of the person's, with its link.
func (s *Store) DeleteFile(p Person, id string) error {
	unlock := s.lock(p)
	defer unlock()
	ix, err := s.readIndex(p)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(ix.Files, func(f File) bool { return f.ID == id })
	if i < 0 {
		return ErrNotFound
	}
	f := ix.Files[i]
	ix.Files = slices.Delete(ix.Files, i, i+1)
	if err := s.writeIndex(p, ix); err != nil {
		return err
	}
	if f.Link != nil {
		mine := func(r linkRef) bool { return r.File == id && r.Person == p.ID && r.Acc == p.Acc }
		if err := s.dropLinks(mine); err != nil {
			return err
		}
	}
	err = os.Remove(filepath.Join(s.filesDir(p), id+".sealed"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// NewToken is a link token: 16 random bytes, base64url (22 characters).
func NewToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Publish gives a file a share link that works for ttl (0: until removed). A file that has a link gets a new one.
func (s *Store) Publish(p Person, id string, ttl time.Duration) (File, error) {
	unlock := s.lock(p)
	defer unlock()
	ix, err := s.readIndex(p)
	if err != nil {
		return File{}, err
	}
	i := slices.IndexFunc(ix.Files, func(f File) bool { return f.ID == id })
	if i < 0 {
		return File{}, ErrNotFound
	}
	now := s.cfg.Now().UTC()
	link := &Link{Token: NewToken(), Created: now}
	if ttl > 0 {
		link.Expires = now.Add(ttl)
	}
	old := ix.Files[i].Link
	ix.Files[i].Link = link
	if err := s.updateRegistry(func(r *registry) {
		if old != nil {
			delete(r.Links, tokenHash(old.Token))
		}
		r.Links[tokenHash(link.Token)] = linkRef{Acc: p.Acc, Person: p.ID, File: id, Expires: link.Expires}
		r.Seen[seenKey(p)] = now // publishing is a call in the person's name
		r.addPerson(p)
	}); err != nil {
		return File{}, err
	}
	if err := s.writeIndex(p, ix); err != nil {
		return File{}, err
	}
	return ix.Files[i], nil
}

// Unpublish removes a file's link.
func (s *Store) Unpublish(p Person, id string) (File, error) {
	unlock := s.lock(p)
	defer unlock()
	ix, err := s.readIndex(p)
	if err != nil {
		return File{}, err
	}
	i := slices.IndexFunc(ix.Files, func(f File) bool { return f.ID == id })
	if i < 0 {
		return File{}, ErrNotFound
	}
	ix.Files[i].Link = nil
	if err := s.writeIndex(p, ix); err != nil {
		return File{}, err
	}
	mine := func(r linkRef) bool { return r.File == id && r.Person == p.ID && r.Acc == p.Acc }
	if err := s.dropLinks(mine); err != nil {
		return File{}, err
	}
	return ix.Files[i], nil
}

// UnpublishAll removes every link of the person's: the hub said the person may no longer use the module, so the
// capabilities the module handed out go too.
func (s *Store) UnpublishAll(p Person) error {
	unlock := s.lock(p)
	defer unlock()
	ix, err := s.readIndex(p)
	if err != nil {
		return err
	}
	changed := false
	for i := range ix.Files {
		if ix.Files[i].Link != nil {
			ix.Files[i].Link = nil
			changed = true
		}
	}
	if changed {
		if err := s.writeIndex(p, ix); err != nil {
			return err
		}
	}
	return s.dropLinks(func(r linkRef) bool { return r.Person == p.ID && r.Acc == p.Acc })
}

// ByToken gives the file a live link token names, and its owner. Any other token (unknown, expired, malformed) is
// ErrNotFound.
func (s *Store) ByToken(token string) (Person, File, error) {
	if len(token) != 22 {
		return Person{}, File{}, ErrNotFound
	}
	if _, err := base64.RawURLEncoding.Strict().DecodeString(token); err != nil {
		return Person{}, File{}, ErrNotFound
	}
	r, err := s.readRegistry()
	if err != nil {
		return Person{}, File{}, ErrNotFound // a damaged registry serves no link
	}
	ref, ok := r.Links[tokenHash(token)]
	now := s.cfg.Now()
	if !ok || !ref.Expires.IsZero() && !now.Before(ref.Expires) {
		return Person{}, File{}, ErrNotFound
	}
	p := Person{Acc: ref.Acc, ID: ref.Person}
	if seen := r.Seen[seenKey(p)]; now.Sub(seen) > LinkConfirmWithin {
		return Person{}, File{}, ErrNotFound // the person's access was not confirmed for 30 days (SR1 L12)
	}
	f, err := s.File(p, ref.File)
	if err != nil || f.Link == nil || subtle.ConstantTimeCompare([]byte(f.Link.Token), []byte(token)) != 1 ||
		!f.Link.Live(now) {
		return Person{}, File{}, ErrNotFound
	}
	return p, f, nil
}

// SweepLinks removes links that expired, from the registry and from their files.
func (s *Store) SweepLinks() error {
	now := s.cfg.Now()
	var expired []linkRef
	if err := s.updateRegistry(func(r *registry) {
		for h, ref := range r.Links {
			if !ref.Expires.IsZero() && !now.Before(ref.Expires) {
				expired = append(expired, ref)
				delete(r.Links, h)
			}
		}
	}); errors.Is(err, ErrRegistry) {
		return nil // no registry, no links to sweep
	} else if err != nil {
		return err
	}
	for _, ref := range expired {
		p := Person{Acc: ref.Acc, ID: ref.Person}
		unlock := s.lock(p)
		ix, err := s.readIndex(p)
		if err == nil {
			changed := false
			for i := range ix.Files {
				if l := ix.Files[i].Link; ix.Files[i].ID == ref.File && l != nil && !l.Live(now) {
					ix.Files[i].Link = nil
					changed = true
				}
			}
			if changed {
				err = s.writeIndex(p, ix)
			}
		}
		unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// ---- the registry ----

// The registry is the module's index across people: who the module keeps data of (for an account's delete), the
// share links' tokens (by their SHA-256), and when each person's access was last confirmed. It lives in memory and is
// written through to registry.sealed on every change (SR1 L13), so an anonymous GET of a link never decrypts it. A
// registry that does not open at start fails only what needs it: publishing and serving links, and an account's
// delete; a person's delete and state updates go on without it.

// ErrRegistry is the registry that did not open at start.
var ErrRegistry = errors.New("store: the registry is damaged")

// LinkConfirmWithin is how recently a person's access must have been confirmed for their links to work (SR1 L12): a
// link is a capability, and one of a person who no longer uses the module (an access the family took back) stops on
// its own, "until removed" links too.
const LinkConfirmWithin = 30 * 24 * time.Hour

// confirmEvery is how often a person's confirmation is written through at most.
const confirmEvery = 24 * time.Hour

type linkRef struct {
	Acc     string    `json:"acc"`
	Person  string    `json:"person"`
	File    string    `json:"file"`
	Expires time.Time `json:"expires,omitzero"`
}

type registry struct {
	People []Person           `json:"people"`
	Links  map[string]linkRef `json:"links"`
	// Seen is when each person's access was last confirmed by a call the hub made in their name ("acc/person").
	Seen map[string]time.Time `json:"seen,omitempty"`
}

func (r *registry) addPerson(p Person) {
	if !slices.Contains(r.People, p) {
		r.People = append(r.People, p)
	}
}

func (r *registry) clone() *registry {
	c := &registry{People: slices.Clone(r.People), Links: make(map[string]linkRef, len(r.Links)),
		Seen: make(map[string]time.Time, len(r.Seen))}
	maps.Copy(c.Links, r.Links)
	maps.Copy(c.Seen, r.Seen)
	return c
}

func seenKey(p Person) string { return p.Acc + "/" + p.ID }

func (s *Store) registryPath() string { return filepath.Join(s.cfg.Dir, "registry.sealed") }

// loadRegistry reads the registry at start; a missing one is empty.
func (s *Store) loadRegistry() {
	r := &registry{}
	err := readJSON(s.registryPath(), s.cfg.Keys.Registry(), "registry", r)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.regErr = fmt.Errorf("%w: %w", ErrRegistry, err)
		r = &registry{}
	}
	if r.Links == nil {
		r.Links = map[string]linkRef{}
	}
	if r.Seen == nil {
		r.Seen = map[string]time.Time{}
	}
	s.registry = r
}

// updateRegistry changes a copy of the registry with fn, writes it through and only then keeps it.
func (s *Store) updateRegistry(fn func(*registry)) error {
	s.reg.Lock()
	defer s.reg.Unlock()
	if s.regErr != nil {
		return s.regErr
	}
	r := s.registry.clone()
	fn(r)
	if err := writeJSON(s.registryPath(), s.cfg.Keys.Registry(), "registry", r); err != nil {
		return err
	}
	s.registry = r
	return nil
}

// readRegistry gives the registry in memory (never to be changed by the caller).
func (s *Store) readRegistry() (*registry, error) {
	s.reg.Lock()
	defer s.reg.Unlock()
	return s.registry, s.regErr
}

// dropLinks removes the links match picks. Without a registry there is nothing to drop: ByToken serves none then.
func (s *Store) dropLinks(match func(linkRef) bool) error {
	err := s.updateRegistry(func(r *registry) {
		for h, ref := range r.Links {
			if match(ref) {
				delete(r.Links, h)
			}
		}
	})
	if errors.Is(err, ErrRegistry) {
		return nil
	}
	return err
}

// remember records that the module keeps data of p (for an account's delete). Best effort: a state update never
// fails because of the registry.
func (s *Store) remember(p Person) error {
	r, err := s.readRegistry()
	if err != nil || slices.Contains(r.People, p) {
		return nil //nolint:nilerr // a damaged registry never fails the caller's own write
	}
	if err := s.updateRegistry(func(r *registry) { r.addPerson(p) }); err != nil && !errors.Is(err, ErrRegistry) {
		return err
	}
	return nil
}

// Remember records that the module keeps data of p (a profile saved, a pairing made).
func (s *Store) Remember(p Person) error { return s.remember(p) }

// Confirm records that a call the hub made in p's name confirmed p's access now (SR1 L12): it keeps p's links
// working. It writes through at most once a day per person.
func (s *Store) Confirm(p Person) error {
	r, err := s.readRegistry()
	if err != nil {
		return nil //nolint:nilerr // without a registry no link is served anyway
	}
	now := s.cfg.Now().UTC()
	if now.Sub(r.Seen[seenKey(p)]) < confirmEvery {
		return nil
	}
	return s.updateRegistry(func(r *registry) { r.Seen[seenKey(p)] = now })
}

// People gives the people of an account the module keeps data of.
func (s *Store) People(acc string) ([]Person, error) {
	r, err := s.readRegistry()
	if err != nil {
		return nil, err
	}
	var out []Person
	for _, p := range r.People {
		if p.Acc == acc {
			out = append(out, p)
		}
	}
	return out, nil
}

// Everyone gives every person the module keeps data of, of every account.
func (s *Store) Everyone() ([]Person, error) {
	r, err := s.readRegistry()
	if err != nil {
		return nil, err
	}
	return slices.Clone(r.People), nil
}

// DeletePerson wipes everything of p: profiles, files, state and links.
func (s *Store) DeletePerson(p Person) error {
	unlock := s.lock(p)
	var errs []error
	for _, dir := range []string{s.profileDir(p), s.filesDir(p), s.peopleDir(p)} {
		if err := os.RemoveAll(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	unlock()
	if err := s.updateRegistry(func(r *registry) {
		r.People = slices.DeleteFunc(r.People, func(x Person) bool { return x == p })
		for h, ref := range r.Links {
			if ref.Person == p.ID && ref.Acc == p.Acc {
				delete(r.Links, h)
			}
		}
		delete(r.Seen, seenKey(p))
	}); err != nil && !errors.Is(err, ErrRegistry) { // a damaged registry never stops a person's delete (SR1 L13)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// ---- the disk budget ----

// ErrDiskFull is a save or a file that would take the module past its disk budget (SR1 L14): a profile save keeps
// the previous profile.
var ErrDiskFull = errors.New("store: the module's disk budget is full")

// tempMaxAge is when a temporary file counts as left behind by a crash: no save takes that long, and the other side
// of a swap may still be writing a younger one.
const tempMaxAge = time.Hour

// sweepTemps removes the temporary files (.tmp-*, .spool-*) a crash left behind.
func (s *Store) sweepTemps() {
	root, err := os.OpenRoot(s.cfg.Dir) // within the volume: a symlink cannot lead the sweep elsewhere
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	cutoff := time.Now().Add(-tempMaxAge)
	_ = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // a part that cannot be read is left as it is
		}
		name := d.Name()
		if !strings.HasPrefix(name, ".tmp-") && !strings.HasPrefix(name, ".spool-") {
			return nil
		}
		if info, err := d.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = root.Remove(path)
		}
		return nil
	})
}

// used is what profiles, files and spools take now.
func (s *Store) used() int64 {
	var n int64
	for _, d := range []string{"profiles", "files"} {
		_ = filepath.WalkDir(filepath.Join(s.cfg.Dir, d), func(_ string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				if info, err := e.Info(); err == nil {
					n += info.Size()
				}
			}
			return nil
		})
	}
	if s.cfg.Spooled != nil {
		n += s.cfg.Spooled()
	}
	return n
}

// fits reports whether the module is within its budget once freed bytes go: the temporary file of the save that
// asks is counted already.
func (s *Store) fits(freed int64) bool { return s.used()-freed <= s.cfg.DiskBudget }

func fileSize(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

// ---- fair shares of the budget (SR2 M2) ----

// The budget is shared fairly: each family's downloads stop at its share, the budget split between the
// families that keep profiles or downloads (share). Downloads may never take a family's last quarter
// of its share, nor the module's ProfileReserve: profile saves win over downloads, and one family's downloads can
// never stop another family's profile saves. Profile saves are held only to the module's budget and the person's
// ProfileCap (R3-I4).

// share is what p's family may take now: the budget split evenly between the families whose people keep profiles or
// downloads, p's own counted (SR2 N-I8: families only paired with Vault take nothing). An even split never
// over-commits the budget, as a fixed floor would once there are many families.
func (s *Store) share(p Person) int64 {
	families := map[string]bool{p.Acc: true}
	if r, err := s.readRegistry(); err == nil {
		for _, q := range r.People {
			if !families[q.Acc] && s.hasData(q) {
				families[q.Acc] = true
			}
		}
	}
	return s.cfg.DiskBudget / int64(len(families))
}

// hasData reports whether p keeps a profile or a download.
func (s *Store) hasData(p Person) bool {
	for _, dir := range []string{s.profileDir(p), s.filesDir(p)} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if name := e.Name(); !e.IsDir() && name != "index.sealed" && !strings.HasPrefix(name, ".tmp-") {
				return true
			}
		}
	}
	return false
}

// ProfileCap is the most one profile copy of p may hold: ProfileMax, or half of the family's share when that is
// less, so that p's two copies always fit in it (SR2 N-I8).
func (s *Store) ProfileCap(p Person) int64 { return min(s.cfg.ProfileMax, s.share(p)/2) }

// familyUsed is what the profiles and files of acc's people take now, p's included (p may be new).
func (s *Store) familyUsed(acc string, p Person) int64 {
	people := []Person{p}
	if r, err := s.readRegistry(); err == nil {
		for _, q := range r.People {
			if q.Acc == acc && q != p {
				people = append(people, q)
			}
		}
	}
	var n int64
	for _, q := range people {
		n += dirSize(s.profileDir(q)) + dirSize(s.filesDir(q))
	}
	return n
}

// fitsProfile reports whether a profile save fits once freed bytes go (its temporary file is counted already): the
// module's budget, the profile reserve included, and the family's limit as it was when the session started (R4-I3:
// one family's inflated profiles cannot fill the budget and fail other families' saves; R3-I4: a share that shrank
// since, because another family began to keep data, never fails the save of its logins).
func (s *Store) fitsProfile(p Person, freed, familyLimit int64) bool {
	return s.fits(freed) && (familyLimit <= 0 || s.familyUsed(p.Acc, p)-freed <= familyLimit)
}

// FamilyShare is p's family's share of the budget now (share): a session keeps it from its start as its family's
// limit for profile saves (R4-I3).
func (s *Store) FamilyShare(p Person) int64 { return s.share(p) }

// fitsFile reports whether a download of p fits (its temporary file is counted already): it leaves the module's
// ProfileReserve and the last quarter of the family's share to profile saves.
func (s *Store) fitsFile(p Person) bool {
	share := s.share(p)
	return s.used() <= s.cfg.DiskBudget-s.cfg.ProfileReserve && s.familyUsed(p.Acc, p) <= share-share/4
}

// Usage is what the module keeps on /data per account: the profiles, files and state of the account's people in the
// registry, by account id, and shared, everything else (the registry, temporary files, the data of people the
// registry does not name). Sizes of the files on disk, sealed as they are.
func (s *Store) Usage() (accounts map[string]int64, shared int64) {
	accounts = map[string]int64{}
	var people int64
	if r, err := s.readRegistry(); err == nil {
		for _, p := range r.People {
			n := dirSize(s.profileDir(p)) + dirSize(s.filesDir(p)) + dirSize(s.peopleDir(p))
			accounts[p.Acc] += n
			people += n
		}
	}
	return accounts, max(dirSize(s.cfg.Dir)-people, 0)
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// ExpireFiles deletes every download older than FileKeep that no live link shares (SR2 M2): auto-kept downloads do
// not fill the budget over months. It answers how many went.
func (s *Store) ExpireFiles() (int, error) {
	r, err := s.readRegistry()
	if err != nil {
		return 0, nil //nolint:nilerr // without a registry nobody's files are found; they stay
	}
	now := s.cfg.Now()
	n := 0
	var errs []error
	for _, p := range r.People {
		files, _, err := s.Files(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range files {
			if now.Sub(f.Created) >= FileKeep && (f.Link == nil || !f.Link.Live(now)) {
				if err := s.DeleteFile(p, f.ID); err != nil {
					errs = append(errs, err)
					continue
				}
				n++
			}
		}
	}
	return n, errors.Join(errs...)
}

// ExpiryWarning is how long before its deletion the person is told about a download nobody shares (SR2 N-L5).
const ExpiryWarning = 3 * 24 * time.Hour

// WarnExpiring marks the downloads that ExpireFiles deletes within ExpiryWarning and nobody was told about yet, and
// gives how many each person has, for an alert to them. A file is warned about once.
func (s *Store) WarnExpiring() (map[Person]int, error) {
	r, err := s.readRegistry()
	if err != nil {
		return nil, nil //nolint:nilerr // without a registry nobody's files are found; nothing is deleted either
	}
	now := s.cfg.Now()
	out := map[Person]int{}
	var errs []error
	for _, p := range r.People {
		unlock := s.lock(p)
		ix, err := s.readIndex(p)
		if err != nil {
			unlock()
			errs = append(errs, err)
			continue
		}
		n := 0
		for i, f := range ix.Files {
			due := now.Sub(f.Created) >= FileKeep-ExpiryWarning && (f.Link == nil || !f.Link.Live(now))
			if due && f.Warned.IsZero() {
				ix.Files[i].Warned = now.UTC()
				n++
			}
		}
		if n > 0 {
			if err := s.writeIndex(p, ix); err != nil {
				errs = append(errs, err)
				n = 0
			}
		}
		unlock()
		if n > 0 {
			out[p] = n
		}
	}
	return out, errors.Join(errs...)
}

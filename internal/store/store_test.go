package store

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/browser/internal/seal"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newStore(t *testing.T, mut func(*Config)) (*Store, *clock) {
	t.Helper()
	kek := make([]byte, seal.KeySize)
	_, _ = rand.Read(kek)
	keys, err := seal.NewKeys(kek, "browser")
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC)}
	cfg := Config{Dir: t.TempDir(), Keys: keys, Now: c.now}
	if mut != nil {
		mut(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

var (
	alice = Person{Acc: "acc_one", ID: "per_alice"}
	bob   = Person{Acc: "acc_one", ID: "per_bob"}
	carol = Person{Acc: "acc_two", ID: "per_carol"}
)

func readProfile(t *testing.T, s *Store, p Person) []byte {
	t.Helper()
	pr, err := s.Profile(p)
	if err != nil {
		t.Fatal(err)
	}
	r, err := pr.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(b)) != pr.Size || sha256.Sum256(b) != pr.SHA256 {
		t.Fatal("the size or hash of the profile is not its content's")
	}
	return b
}

func TestProfileSaveKeepsPrevious(t *testing.T) {
	s, _ := newStore(t, nil)
	if _, err := s.Profile(alice); !errors.Is(err, ErrNoProfile) {
		t.Fatalf("no profile yet: %v", err)
	}
	one := bytes.Repeat([]byte("profile one "), 20000)
	two := bytes.Repeat([]byte("profile two "), 30000)
	if _, err := s.SaveProfile(alice, bytes.NewReader(one)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveProfile(alice, bytes.NewReader(two)); err != nil {
		t.Fatal(err)
	}
	if got := readProfile(t, s, alice); !bytes.Equal(got, two) {
		t.Fatal("the current profile is not the last one saved")
	}
	// A damaged current copy falls back to the previous one.
	cur := filepath.Join(s.profileDir(alice), "current.sealed")
	raw := readFile(t, cur)
	raw[len(raw)/2] ^= 1
	writeFile(t, cur, raw)
	if got := readProfile(t, s, alice); !bytes.Equal(got, one) {
		t.Fatal("a damaged current profile did not fall back to the previous copy")
	}
	// Plaintext never on disk.
	for _, name := range []string{"current.sealed", "previous.sealed"} {
		raw := readFile(t, filepath.Join(s.profileDir(alice), name))
		if bytes.Contains(raw, []byte("profile one")) || bytes.Contains(raw, []byte("profile two")) {
			t.Fatalf("%s holds plaintext", name)
		}
	}
	// Another person's key never opens it: bob has nothing.
	if _, err := s.Profile(bob); !errors.Is(err, ErrNoProfile) {
		t.Fatalf("bob: %v", err)
	}
	if err := s.DeleteProfile(alice); err != nil || s.HasProfile(alice) {
		t.Fatalf("reset: %v", err)
	}
}

func TestProfileOtherPersonsFileDoesNotOpen(t *testing.T) {
	s, _ := newStore(t, nil)
	if _, err := s.SaveProfile(alice, strings.NewReader("alice's cookies")); err != nil {
		t.Fatal(err)
	}
	// Someone copies alice's profile over bob's: bob's key does not open it.
	if err := os.MkdirAll(s.profileDir(bob), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := readFile(t, filepath.Join(s.profileDir(alice), "current.sealed"))
	writeFile(t, filepath.Join(s.profileDir(bob), "current.sealed"), raw)
	if _, err := s.Profile(bob); !errors.Is(err, ErrNoProfile) {
		t.Fatalf("alice's profile opened as bob's: %v", err)
	}
}

func TestProfileCap(t *testing.T) {
	s, _ := newStore(t, func(c *Config) { c.ProfileMax = 1000 })
	if _, err := s.SaveProfile(alice, bytes.NewReader(make([]byte, 999))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveProfile(alice, bytes.NewReader(make([]byte, 1001))); !errors.Is(err, ErrBadProfile) {
		t.Fatalf("an oversized profile: %v", err)
	}
	pr, err := s.Profile(alice)
	if err != nil || pr.Size != 999 {
		t.Fatalf("the saved profile changed: %v", err)
	}
	if left := tempFiles(t, s.profileDir(alice)); left != 0 {
		t.Fatalf("%d temporary files left", left)
	}
}

func tempFiles(t *testing.T, dir string) int {
	t.Helper()
	ents, _ := os.ReadDir(dir)
	n := 0
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			n++
		}
	}
	return n
}

func TestFilesCapsAndLinks(t *testing.T) {
	s, c := newStore(t, func(c *Config) { c.FileMax = 1000; c.PersonMax = 2500 })
	f1, err := s.PutFile(alice, "../../etc/Faktura 12\x00.pdf", "application/pdf", bytes.NewReader(make([]byte, 1000)))
	if err != nil {
		t.Fatal(err)
	}
	if f1.Name != "Faktura 12.pdf" || f1.Mime != "application/pdf" || f1.Size != 1000 || !ValidFileID(f1.ID) {
		t.Fatalf("file: %+v", f1)
	}
	if _, err := s.PutFile(alice, "big.bin", "", bytes.NewReader(make([]byte, 1001))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the file cap: %v", err)
	}
	if _, err := s.PutFile(alice, "b.txt", "text/plain; charset=utf-8", bytes.NewReader(make([]byte, 1000))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutFile(alice, "c.txt", "", bytes.NewReader(make([]byte, 501))); !errors.Is(err, ErrQuota) {
		t.Fatalf("over the person's cap: %v", err)
	}
	if left := tempFiles(t, s.filesDir(alice)); left != 0 {
		t.Fatalf("%d temporary files left", left)
	}
	files, used, err := s.Files(alice)
	if err != nil || len(files) != 2 || used != 2000 {
		t.Fatalf("files %d used %d err %v", len(files), used, err)
	}
	// Bob's cap is his own.
	if _, err := s.PutFile(bob, "d.txt", "", bytes.NewReader(make([]byte, 900))); err != nil {
		t.Fatal(err)
	}

	// Publish, find by token, expire.
	pub, err := s.Publish(alice, f1.ID, DefaultLinkTTL)
	if err != nil || pub.Link == nil || len(pub.Link.Token) != 22 {
		t.Fatalf("publish: %+v %v", pub, err)
	}
	p, f, err := s.ByToken(pub.Link.Token)
	if err != nil || p != alice || f.ID != f1.ID {
		t.Fatalf("by token: %v %v %v", p, f, err)
	}
	other := pub.Link.Token[:21] + map[bool]string{true: "B", false: "A"}[strings.HasSuffix(pub.Link.Token, "A")]
	for _, bad := range []string{"", "x", other, strings.Repeat("A", 22), pub.Link.Token + "="} {
		if _, _, err := s.ByToken(bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("token %q: %v", bad, err)
		}
	}
	c.t = c.t.Add(DefaultLinkTTL + time.Second)
	if _, _, err := s.ByToken(pub.Link.Token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an expired link worked: %v", err)
	}
	if err := s.SweepLinks(); err != nil {
		t.Fatal(err)
	}
	if f, _ := s.File(alice, f1.ID); f.Link != nil {
		t.Fatal("the swept link stayed on the file")
	}

	// Until removed, then unpublish; a new publish replaces the old token.
	pub, _ = s.Publish(alice, f1.ID, 0)
	pub2, _ := s.Publish(alice, f1.ID, 0)
	if _, _, err := s.ByToken(pub.Link.Token); !errors.Is(err, ErrNotFound) {
		t.Fatal("a replaced token still works")
	}
	c.t = c.t.Add(10000 * time.Hour)
	if _, _, err := s.ByToken(pub2.Link.Token); !errors.Is(err, ErrNotFound) {
		t.Fatal("a link of a person whose access was not confirmed for 30 days still worked (SR1 L12)")
	}
	if err := s.Confirm(alice); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ByToken(pub2.Link.Token); err != nil {
		t.Fatalf("a link until removed, its person confirmed now: %v", err)
	}
	if _, err := s.Unpublish(alice, f1.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ByToken(pub2.Link.Token); !errors.Is(err, ErrNotFound) {
		t.Fatal("an unpublished link works")
	}

	// Read back, delete.
	got, r, err := s.OpenFile(alice, f1.ID)
	if err != nil || got.ID != f1.ID {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	_ = r.Close()
	if len(b) != 1000 {
		t.Fatalf("read %d bytes", len(b))
	}
	if _, _, err := s.OpenFile(bob, f1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("bob opened alice's file")
	}
	if err := s.DeleteFile(alice, f1.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.OpenFile(alice, f1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("a deleted file opened")
	}
}

func TestUnpublishAll(t *testing.T) {
	s, _ := newStore(t, nil)
	f, _ := s.PutFile(alice, "a.txt", "", strings.NewReader("a"))
	g, _ := s.PutFile(bob, "b.txt", "", strings.NewReader("b"))
	fa, _ := s.Publish(alice, f.ID, 0)
	gb, _ := s.Publish(bob, g.ID, 0)
	if err := s.UnpublishAll(alice); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ByToken(fa.Link.Token); !errors.Is(err, ErrNotFound) {
		t.Fatal("alice's link survived")
	}
	if _, _, err := s.ByToken(gb.Link.Token); err != nil {
		t.Fatal("bob's link went too")
	}
}

func TestStateAndDeletePerson(t *testing.T) {
	s, _ := newStore(t, nil)
	if err := s.UpdateState(alice, func(st *State) error {
		st.Vault = []byte(`{"rcv":"rcv_x"}`)
		st.Sites = []Site{{Domain: "example.com"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, err := s.State(alice)
	if err != nil || string(st.Vault) != `{"rcv":"rcv_x"}` || len(st.Sites) != 1 {
		t.Fatalf("state: %+v %v", st, err)
	}
	if st, _ := s.State(bob); st.Vault != nil || st.Person != bob.ID {
		t.Fatal("bob sees state")
	}
	// The state names its person: a file moved to another person's place does not count as theirs.
	_ = os.MkdirAll(s.peopleDir(bob), 0o700)
	raw := readFile(t, filepath.Join(s.peopleDir(alice), "state.sealed"))
	writeFile(t, filepath.Join(s.peopleDir(bob), "state.sealed"), raw)
	if _, err := s.State(bob); err == nil {
		t.Fatal("alice's state opened as bob's")
	}

	_, _ = s.SaveProfile(alice, strings.NewReader("p"))
	f, _ := s.PutFile(alice, "a.txt", "", strings.NewReader("a"))
	pub, _ := s.Publish(alice, f.ID, 0)
	_, _ = s.SaveProfile(carol, strings.NewReader("c"))
	people, _ := s.People("acc_one")
	if len(people) != 1 || people[0] != alice {
		t.Fatalf("people of acc_one: %v", people)
	}
	if err := s.DeletePerson(alice); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePerson(alice); err != nil {
		t.Fatalf("a second delete: %v", err)
	}
	if s.HasProfile(alice) {
		t.Fatal("the profile survived")
	}
	if files, _, _ := s.Files(alice); len(files) != 0 {
		t.Fatal("files survived")
	}
	if st, _ := s.State(alice); st.Vault != nil {
		t.Fatal("the pairing survived")
	}
	if _, _, err := s.ByToken(pub.Link.Token); !errors.Is(err, ErrNotFound) {
		t.Fatal("the link survived")
	}
	if !s.HasProfile(carol) {
		t.Fatal("carol lost her profile")
	}
	if people, _ := s.People("acc_one"); len(people) != 0 {
		t.Fatalf("people of acc_one after the delete: %v", people)
	}
}

func TestNames(t *testing.T) {
	cases := map[string]string{
		"a/b/c.pdf":                       "c.pdf",
		`..\evil.exe`:                     "evil.exe",
		"  .hidden  ":                     "hidden",
		"":                                "download",
		"name\u202e.txt":                  "name.txt",
		"line\nbreak.txt":                 "line break.txt",
		strings.Repeat("x", 300) + ".pdf": strings.Repeat("x", 196) + ".pdf",
	}
	for in, want := range cases {
		if got := CleanName(in); got != want {
			t.Errorf("CleanName(%q) = %q, want %q", in, got, want)
		}
	}
	slugs := map[string]string{
		"Faktura 12/2026.pdf":   "Faktura-12-2026.pdf",
		"Umowa_zażółć.pdf":      "Umowa_zazolc.pdf",
		"Straße.txt":            "Strasse.txt",
		"???":                   "file",
		"a  -- b":               "a-b",
		"Faktura 12 (2026).pdf": "Faktura-12-2026.pdf",
		"кириллица.pdf":         "file.pdf",
	}
	for in, want := range slugs {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
	if CleanMime("", "x.PDF") != "application/pdf" || CleanMime("garbage", "x") != "application/octet-stream" {
		t.Error("CleanMime fallbacks")
	}
}

// readFile and writeFile touch the test's own temporary directory.
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// slowReader gives its bytes only once released: a stream still on its way.
type slowReader struct {
	release chan struct{}
	data    io.Reader
}

func (r *slowReader) Read(p []byte) (int, error) {
	<-r.release
	return r.data.Read(p)
}

// A profile or a file is sealed without the person's lock (SR1 H3): while a stream is on its way the person's other
// work goes on, and the quota is checked again before the file is kept.
func TestSealingHoldsNoLock(t *testing.T) {
	s, _ := newStore(t, nil)
	for _, put := range []func(io.Reader) error{
		func(r io.Reader) error { _, err := s.SaveProfile(alice, r); return err },
		func(r io.Reader) error { _, err := s.PutFile(alice, "a.pdf", "application/pdf", r); return err },
	} {
		r := &slowReader{release: make(chan struct{}), data: strings.NewReader("bytes on their way")}
		done := make(chan error, 1)
		go func() { done <- put(r) }()
		time.Sleep(50 * time.Millisecond)
		t0 := time.Now()
		if _, _, err := s.Files(alice); err != nil || time.Since(t0) > 500*time.Millisecond {
			t.Fatalf("the files list waited for a stream: %v after %s", err, time.Since(t0))
		}
		close(r.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestQuotaIsCheckedAgainAfterSealing(t *testing.T) {
	s, _ := newStore(t, func(c *Config) { c.PersonMax = 100 })
	r := &slowReader{release: make(chan struct{}), data: strings.NewReader(strings.Repeat("a", 60))}
	done := make(chan error, 1)
	go func() {
		_, err := s.PutFile(alice, "first.txt", "text/plain", r)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	// Another file takes most of the room while the first is on its way.
	if _, err := s.PutFile(alice, "second.txt", "text/plain", strings.NewReader(strings.Repeat("b", 60))); err != nil {
		t.Fatal(err)
	}
	close(r.release)
	if err := <-done; !errors.Is(err, ErrQuota) {
		t.Fatalf("the first file over the room: %v", err)
	}
	if files, used, _ := s.Files(alice); len(files) != 1 || used != 60 {
		t.Fatalf("files %d, used %d", len(files), used)
	}
}

// One person id in two families shares nothing (SR1 L1): files, profile and state are the family's own.
func TestOnePersonIDInTwoFamilies(t *testing.T) {
	s, _ := newStore(t, nil)
	one, two := Person{Acc: "acc_one", ID: "per_same"}, Person{Acc: "acc_two", ID: "per_same"}
	if _, err := s.PutFile(one, "a.pdf", "application/pdf", strings.NewReader("one's file")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveProfile(one, strings.NewReader("one's profile")); err != nil {
		t.Fatal(err)
	}
	if files, _, _ := s.Files(two); len(files) != 0 || s.HasProfile(two) {
		t.Fatal("the other family's person sees the files or the profile")
	}
	if err := s.DeletePerson(two); err != nil {
		t.Fatal(err)
	}
	if files, _, _ := s.Files(one); len(files) != 1 || !s.HasProfile(one) {
		t.Fatal("deleting the other family's person took this one's data")
	}
}

// A damaged registry fails only publishing and links (SR1 L13): state updates, files and a person's delete go on.
func TestADamagedRegistryFailsOnlyLinks(t *testing.T) {
	dir := t.TempDir()
	s, _ := newStore(t, func(c *Config) { c.Dir = dir })
	f, err := s.PutFile(alice, "a.pdf", "application/pdf", strings.NewReader("a file"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "registry.sealed"), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := New(s.cfg) // a restart finds it damaged
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.UpdateState(alice, func(st *State) error { st.Sites = []Site{{Domain: "example.com"}}; return nil }); err != nil {
		t.Fatalf("a state update: %v", err)
	}
	if _, err := s2.PutFile(alice, "b.pdf", "application/pdf", strings.NewReader("another")); err != nil {
		t.Fatalf("a file: %v", err)
	}
	if _, err := s2.Publish(alice, f.ID, time.Hour); !errors.Is(err, ErrRegistry) {
		t.Fatalf("a publish: %v", err)
	}
	if _, _, err := s2.ByToken(strings.Repeat("A", 22)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a link: %v", err)
	}
	if err := s2.DeletePerson(alice); err != nil {
		t.Fatalf("a person's delete: %v", err)
	}
	if _, err := s2.People("acc_one"); !errors.Is(err, ErrRegistry) {
		t.Fatalf("an account's people: %v", err)
	}
}

// The registry is read once: a link is served from memory, and every change is written through.
func TestTheRegistryIsWrittenThrough(t *testing.T) {
	dir := t.TempDir()
	s, _ := newStore(t, func(c *Config) { c.Dir = dir })
	f, _ := s.PutFile(alice, "a.pdf", "application/pdf", strings.NewReader("a file"))
	pub, err := s.Publish(alice, f.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := New(s.cfg)
	if _, _, err := s2.ByToken(pub.Link.Token); err != nil {
		t.Fatalf("a restart lost the link: %v", err)
	}
}

// The module keeps within its disk budget (SR1 L14): a save past it keeps the profile saved before, a file past it
// is refused, and the temporary files a crash left behind go at the next start.
func TestDiskBudget(t *testing.T) {
	dir := t.TempDir()
	s, _ := newStore(t, func(c *Config) { c.Dir, c.DiskBudget = dir, 4<<10 })
	if _, err := s.SaveProfile(alice, strings.NewReader("the profile before")); err != nil {
		t.Fatal(err)
	}
	// Refused by the budget, or before it by the profile cap (half the family's share): either keeps the copy before.
	if _, err := s.SaveProfile(alice, strings.NewReader(strings.Repeat("x", 8<<10))); !errors.Is(err, ErrDiskFull) &&
		!errors.Is(err, ErrBadProfile) {
		t.Fatalf("a save past the budget: %v", err)
	}
	pr, err := s.Profile(alice)
	if err != nil {
		t.Fatal(err)
	}
	if b := readAll(t, pr); string(b) != "the profile before" {
		t.Fatalf("the profile after a refused save: %q", b)
	}
	if _, err := s.PutFile(alice, "big.bin", "application/octet-stream",
		strings.NewReader(strings.Repeat("y", 8<<10))); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("a file past the budget: %v", err)
	}
	left := map[string]bool{}
	for name, age := range map[string]time.Duration{".tmp-old": 2 * time.Hour, ".tmp-young": time.Minute,
		".spool-old": 3 * time.Hour} {
		path := filepath.Join(s.profileDir(alice), name)
		writeFile(t, path, []byte("left behind"))
		at := time.Now().Add(-age)
		_ = os.Chtimes(path, at, at)
		left[name] = true
	}
	if _, err := New(s.cfg); err != nil {
		t.Fatal(err)
	}
	for name := range left {
		_, err := os.Stat(filepath.Join(s.profileDir(alice), name))
		if gone := errors.Is(err, os.ErrNotExist); gone != (name != ".tmp-young") {
			t.Errorf("%s: gone %t", name, gone)
		}
	}
}

func readAll(t *testing.T, pr *Profile) []byte {
	t.Helper()
	rc, err := pr.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The budget is shared fairly (SR2 M2): one family's downloads stop at three quarters of its share and never take
// the module's profile reserve, so another family's profile saves, and the family's own, still fit.
func TestFairSharesOfTheBudget(t *testing.T) {
	s, _ := newStore(t, func(c *Config) { c.DiskBudget, c.ProfileReserve = 64<<10, 16<<10 })
	busy, quiet := Person{Acc: "acc_busy", ID: "per_a"}, Person{Acc: "acc_quiet", ID: "per_b"}
	if _, err := s.SaveProfile(quiet, strings.NewReader("small")); err != nil { // the quiet family is known
		t.Fatal(err)
	}
	kept := 0
	for range 40 {
		_, err := s.PutFile(busy, "f.bin", "application/octet-stream", strings.NewReader(strings.Repeat("d", 2<<10)))
		if errors.Is(err, ErrDiskFull) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		kept++
	}
	share := s.share(busy) // 32 KiB: two families
	if used := s.familyUsed(busy.Acc, busy); kept == 0 || used > share-share/4 {
		t.Fatalf("%d downloads kept, the family uses %d of a share of %d", kept, used, share)
	}
	// The busy family's own profile save and the quiet family's still fit.
	if _, err := s.SaveProfile(busy, strings.NewReader(strings.Repeat("p", 4<<10))); err != nil {
		t.Fatalf("the busy family's profile: %v", err)
	}
	if _, err := s.SaveProfile(quiet, strings.NewReader(strings.Repeat("q", 8<<10))); err != nil {
		t.Fatalf("the quiet family's profile: %v", err)
	}
}

// A download nobody shares goes after FileKeep (SR2 M2); a shared one and a young one stay.
func TestUnsharedDownloadsExpire(t *testing.T) {
	s, c := newStore(t, nil)
	old, _ := s.PutFile(alice, "old.pdf", "application/pdf", strings.NewReader("old"))
	shared, _ := s.PutFile(alice, "shared.pdf", "application/pdf", strings.NewReader("shared"))
	c.t = c.t.Add(FileKeep - 24*time.Hour)
	young, _ := s.PutFile(alice, "young.pdf", "application/pdf", strings.NewReader("young"))
	if _, err := s.Publish(alice, shared.ID, 0); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(48 * time.Hour)
	n, err := s.ExpireFiles()
	if err != nil || n != 1 {
		t.Fatalf("expired %d: %v", n, err)
	}
	files, _, _ := s.Files(alice)
	var ids []string
	for _, f := range files {
		ids = append(ids, f.ID)
	}
	if slices.Contains(ids, old.ID) || !slices.Contains(ids, shared.ID) || !slices.Contains(ids, young.ID) {
		t.Fatalf("left: %v", ids)
	}
}

// Downloads that go within ExpiryWarning are marked once, for one alert (SR2 N-L5); a shared one is not.
func TestDownloadsDueForDeletionAreWarnedOnce(t *testing.T) {
	s, c := newStore(t, nil)
	_, _ = s.PutFile(alice, "a.pdf", "application/pdf", strings.NewReader("a"))
	_, _ = s.PutFile(alice, "b.pdf", "application/pdf", strings.NewReader("b"))
	shared, _ := s.PutFile(alice, "s.pdf", "application/pdf", strings.NewReader("s"))
	if _, err := s.Publish(alice, shared.ID, 0); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(FileKeep - ExpiryWarning - time.Hour)
	if due, _ := s.WarnExpiring(); len(due) != 0 {
		t.Fatalf("warned too early: %v", due)
	}
	c.t = c.t.Add(2 * time.Hour)
	if due, _ := s.WarnExpiring(); due[alice] != 2 {
		t.Fatalf("due: %v", due)
	}
	if due, _ := s.WarnExpiring(); len(due) != 0 {
		t.Fatalf("warned twice: %v", due)
	}
}

// Only families that keep profiles or downloads share the budget, and one person's two profile copies always fit in
// the family's share (SR2 N-I8).
func TestSharesAndTheProfileCap(t *testing.T) {
	s, _ := newStore(t, func(c *Config) { c.DiskBudget, c.ProfileMax = 64<<10, 1<<20 })
	busy := Person{Acc: "acc_busy", ID: "per_a"}
	paired := Person{Acc: "acc_paired", ID: "per_b"}
	// A family that only paired with Vault (state, no profile, no download) takes no share.
	if err := s.UpdateState(paired, func(st *State) error { st.Vault = []byte(`{}`); return nil }); err != nil {
		t.Fatal(err)
	}
	if share := s.share(busy); share != 64<<10 {
		t.Fatalf("the share with a paired-only family: %d", share)
	}
	if _, err := s.PutFile(paired, "f.pdf", "application/pdf", strings.NewReader("now it keeps a file")); err != nil {
		t.Fatal(err)
	}
	if share := s.share(busy); share != 32<<10 {
		t.Fatalf("the share of two families with data: %d", share)
	}
	// The profile is capped at half the share: a copy of 20 KiB does not fit a 32 KiB share twice.
	if capped := s.ProfileCap(busy); capped != 16<<10 {
		t.Fatalf("the profile cap: %d", capped)
	}
	if _, err := s.SaveProfile(busy, strings.NewReader(strings.Repeat("p", 20<<10))); !errors.Is(err, ErrBadProfile) {
		t.Fatalf("a profile past half the share: %v", err)
	}
	for i := range 2 {
		if _, err := s.SaveProfile(busy, strings.NewReader(strings.Repeat("p", 12<<10))); err != nil {
			t.Fatalf("copy %d within the cap: %v", i+1, err)
		}
	}
}

// A share that shrinks (another family begins to keep data) may stop a family's new downloads, never its profile
// saves (R3-I4): those are held to the module's budget and the cap of the session's start.
func TestAShrunkShareNeverFailsAProfileSave(t *testing.T) {
	s, _ := newStore(t, func(c *Config) { c.DiskBudget, c.ProfileReserve, c.ProfileMax = 96<<10, 24<<10, 1<<20 })
	old, newcomer := Person{Acc: "acc_old", ID: "per_a"}, Person{Acc: "acc_new", ID: "per_b"}
	capAtStart, shareAtStart := s.ProfileCap(old), s.FamilyShare(old) // 48 and 96 KiB: the old family alone
	if _, err := s.SaveProfileCapped(old, strings.NewReader(strings.Repeat("p", 30<<10)), capAtStart, shareAtStart); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutFile(newcomer, "f.pdf", "application/pdf", strings.NewReader("the newcomer's file")); err != nil {
		t.Fatal(err)
	}
	// The share is now 48 KiB, the cap 24 KiB, and the old family holds 30 KiB: over its new share.
	if _, err := s.SaveProfileCapped(old, strings.NewReader(strings.Repeat("q", 30<<10)), capAtStart, shareAtStart); err != nil {
		t.Fatalf("the old family's profile save after its share shrank: %v", err)
	}
	if _, err := s.PutFile(old, "more.bin", "application/octet-stream",
		strings.NewReader(strings.Repeat("d", 8<<10))); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("a new download of the over-share family: %v", err)
	}
}

// A family's profiles are held to the share it had when the session started (R4-I3): one family's inflated
// profiles cannot fill the module's budget and fail another family's saves.
func TestAFamilysProfilesKeepToItsStartShare(t *testing.T) {
	s, _ := newStore(t, func(c *Config) { c.DiskBudget, c.ProfileReserve, c.ProfileMax = 96<<10, 24<<10, 1<<20 })
	big, other := Person{Acc: "acc_big", ID: "per_a"}, Person{Acc: "acc_other", ID: "per_b"}
	if _, err := s.PutFile(other, "f.pdf", "application/pdf", strings.NewReader("the other family keeps a file")); err != nil {
		t.Fatal(err)
	}
	limit, share := s.ProfileCap(big), s.FamilyShare(big) // 24 and 48 KiB: two families
	sibling := Person{Acc: "acc_big", ID: "per_c"}
	for _, p := range []Person{big, sibling} { // two copies each would be 4 x 20 KiB: past the family's 48 KiB
		for range 2 {
			_, _ = s.SaveProfileCapped(p, strings.NewReader(strings.Repeat("p", 20<<10)), limit, share)
		}
	}
	if used := s.familyUsed(big.Acc, big); used > share {
		t.Fatalf("the family's profiles take %d of a share of %d", used, share)
	}
	// The other family's save still fits.
	if _, err := s.SaveProfileCapped(other, strings.NewReader(strings.Repeat("o", 20<<10)), s.ProfileCap(other),
		s.FamilyShare(other)); err != nil {
		t.Fatalf("the other family's save: %v", err)
	}
}

// A download token works for its file and person until it expires; a forged, expired or foreign one never.
func TestDownloadTokens(t *testing.T) {
	s, c := newStore(t, nil)
	f, err := s.PutFile(alice, "a.pdf", "application/pdf", strings.NewReader("%PDF"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.DownloadToken(alice, f.ID, c.t.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if gp, gf, err := s.ByDownloadToken(tok); err != nil || gp != alice || gf.ID != f.ID {
		t.Fatalf("by token: %v %v %v", gp, gf, err)
	}
	other, _ := newStore(t, nil) // another key
	if _, _, err := other.ByDownloadToken(tok); err == nil {
		t.Fatal("a token of another key opened")
	}
	for _, bad := range []string{"", "!!", tok[:len(tok)-2], strings.Repeat("A", MaxDownloadToken+1)} {
		if _, _, err := s.ByDownloadToken(bad); err == nil {
			t.Fatalf("%q opened", bad)
		}
	}
	if len(tok) > 400 {
		t.Fatalf("a token of %d characters", len(tok))
	}
	c.t = c.t.Add(time.Hour)
	if _, _, err := s.ByDownloadToken(tok); err == nil {
		t.Fatal("an expired token opened")
	}
}

// A download token is the same for the same person, file and expiry (a tab read twice is the same bytes), and
// another for another person, file or expiry; a token sealed with a random salt, as before, still works.
func TestDownloadTokensRepeat(t *testing.T) {
	s, c := newStore(t, nil)
	f, err := s.PutFile(alice, "a.pdf", "application/pdf", strings.NewReader("%PDF"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.PutFile(alice, "b.pdf", "application/pdf", strings.NewReader("%PDF"))
	if err != nil {
		t.Fatal(err)
	}
	exp := c.t.Add(time.Hour)
	tok, _ := s.DownloadToken(alice, f.ID, exp)
	if again, _ := s.DownloadToken(alice, f.ID, exp); again != tok {
		t.Fatal("the same token was made twice differently")
	}
	others := map[string]string{}
	others["another file"], _ = s.DownloadToken(alice, g.ID, exp)
	others["another expiry"], _ = s.DownloadToken(alice, f.ID, exp.Add(time.Second))
	others["another person"], _ = s.DownloadToken(bob, f.ID, exp)
	others["another family"], _ = s.DownloadToken(Person{Acc: carol.Acc, ID: alice.ID}, f.ID, exp)
	for name, o := range others {
		if o == "" || o == tok {
			t.Errorf("%s: %q", name, o)
		}
	}
	plain, _ := json.Marshal(downloadClaim{Acc: alice.Acc, Person: alice.ID, File: f.ID, Expires: exp.Unix()})
	old, err := seal.Seal(s.downloadKey(), "download", plain)
	if err != nil {
		t.Fatal(err)
	}
	if gp, gf, err := s.ByDownloadToken(base64.RawURLEncoding.EncodeToString(old)); err != nil || gp != alice ||
		gf.ID != f.ID {
		t.Fatalf("a randomly salted token: %v %v %v", gp, gf, err)
	}
}

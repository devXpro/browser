package seal

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func testKeys(t *testing.T) *Keys {
	t.Helper()
	kek := make([]byte, KeySize)
	_, _ = rand.Read(kek)
	k, err := NewKeys(kek, "browser")
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func sealAll(t *testing.T, key []byte, binding string, plain []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := NewWriter(&b, key, binding)
	if err != nil {
		t.Fatal(err)
	}
	// Odd write sizes cross chunk boundaries.
	for p := plain; len(p) > 0; {
		n := min(len(p), 7919)
		if _, err := w.Write(p[:n]); err != nil {
			t.Fatal(err)
		}
		p = p[n:]
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func openAll(key []byte, binding string, sealed []byte) ([]byte, error) {
	r, err := NewReader(bytes.NewReader(sealed), key, binding)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestRoundTrip(t *testing.T) {
	k := testKeys(t)
	key := k.Profile("acc_one", "per_a")
	for _, n := range []int{0, 1, ChunkSize - 1, ChunkSize, ChunkSize + 1, 3 * ChunkSize, 3*ChunkSize + 17, 5 << 20} {
		plain := make([]byte, n)
		_, _ = rand.Read(plain)
		sealed := sealAll(t, key, "profile", plain)
		got, err := openAll(key, "profile", sealed)
		if err != nil {
			t.Fatalf("size %d: %v", n, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("size %d: the plaintext differs", n)
		}
		if bytes.Contains(sealed, plain[:min(n, 64)]) && n >= 16 {
			t.Fatalf("size %d: plaintext visible in the sealed file", n)
		}
	}
}

func TestTamper(t *testing.T) {
	k := testKeys(t)
	key := k.Files("acc_one", "per_a")
	plain := make([]byte, 3*ChunkSize+100)
	_, _ = rand.Read(plain)
	sealed := sealAll(t, key, "file/f-1", plain)
	chunk := ChunkSize + tagSize

	cases := map[string][]byte{
		"flipped byte":       flip(sealed, headerSize+10),
		"flipped header":     flip(sealed, 2),
		"flipped salt":       flip(sealed, 6),
		"truncated at chunk": sealed[:headerSize+2*chunk],
		"truncated tail":     sealed[:len(sealed)-1],
		"no chunks":          sealed[:headerSize],
		"extended":           append(append([]byte(nil), sealed...), 1, 2, 3),
		"swapped chunks":     swap(sealed, headerSize, headerSize+chunk, chunk),
		"duplicated chunk":   dupFirst(sealed, chunk),
	}
	for name, bad := range cases {
		if _, err := openAll(key, "file/f-1", bad); !errors.Is(err, ErrOpen) {
			t.Errorf("%s: got %v, want ErrOpen", name, err)
		}
	}
	if _, err := openAll(key, "file/f-2", sealed); !errors.Is(err, ErrOpen) {
		t.Errorf("another binding opened: %v", err)
	}
	if _, err := openAll(k.Files("acc_one", "per_b"), "file/f-1", sealed); !errors.Is(err, ErrOpen) {
		t.Errorf("another person's key opened: %v", err)
	}
	if _, err := openAll(k.Profile("acc_one", "per_a"), "file/f-1", sealed); !errors.Is(err, ErrOpen) {
		t.Errorf("another use's key opened: %v", err)
	}
}

func flip(b []byte, i int) []byte {
	c := append([]byte(nil), b...)
	c[i] ^= 0x40
	return c
}

func swap(b []byte, i, j, n int) []byte {
	c := append([]byte(nil), b...)
	tmp := append([]byte(nil), c[i:i+n]...)
	copy(c[i:i+n], c[j:j+n])
	copy(c[j:j+n], tmp)
	return c
}

func dupFirst(b []byte, n int) []byte {
	out := append([]byte(nil), b[:headerSize+n]...)
	return append(out, b[headerSize:]...)
}

func TestKeysDiffer(t *testing.T) {
	k := testKeys(t)
	seen := map[string]string{}
	for name, key := range map[string][]byte{
		"profile a": k.Profile("acc_one", "per_a"), "profile b": k.Profile("acc_one", "per_b"), "files a": k.Files("acc_one", "per_a"),
		"person a": k.Person("acc_one", "per_a"), "registry": k.Registry(),
	} {
		s := string(key)
		if other, ok := seen[s]; ok {
			t.Fatalf("%s and %s share a key", name, other)
		}
		seen[s] = name
	}
	if k.PersonHash("acc_one", "per_a") == k.PersonHash("acc_one", "per_b") || len(k.PersonHash("acc_one", "per_a")) != 32 {
		t.Fatal("person hashes are not distinct 32-hex names")
	}
	other, _ := NewKeys(make([]byte, KeySize), "browser")
	if string(other.Profile("acc_one", "per_a")) == string(k.Profile("acc_one", "per_a")) {
		t.Fatal("another KEK gave the same key")
	}
	mod, _ := NewKeys(k.kek, "browser2")
	if string(mod.Profile("acc_one", "per_a")) == string(k.Profile("acc_one", "per_a")) {
		t.Fatal("another module id gave the same key")
	}
}

func TestSealOpenSmall(t *testing.T) {
	k := testKeys(t)
	s, err := Seal(k.Registry(), "registry", []byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(k.Registry(), "registry", s)
	if err != nil || string(got) != `{"a":1}` {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := Open(k.Registry(), "index", s); !errors.Is(err, ErrOpen) {
		t.Fatalf("another binding: %v", err)
	}
}

// A deterministic seal is the same bytes for the same key, binding and value, and different for anything else; it opens as
// any sealed value, only under its own key and binding, and does not open once changed.
func TestDeterministic(t *testing.T) {
	k := testKeys(t)
	key := k.Derive("browser/download")
	a, err := Deterministic(key, "download", []byte(`{"f":"1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := Deterministic(key, "download", []byte(`{"f":"1"}`)); !bytes.Equal(a, again) {
		t.Fatal("the same value sealed to other bytes")
	}
	other, _ := Deterministic(key, "download", []byte(`{"f":"2"}`))
	bound, _ := Deterministic(key, "index", []byte(`{"f":"1"}`))
	keyed, _ := Deterministic(k.Registry(), "download", []byte(`{"f":"1"}`))
	random, _ := Seal(key, "download", []byte(`{"f":"1"}`))
	for name, b := range map[string][]byte{"another value": other, "another binding": bound, "another key": keyed,
		"a random seal": random} {
		if bytes.Equal(a[:headerSize], b[:headerSize]) || bytes.Equal(a, b) {
			t.Errorf("%s: the same salt or bytes", name)
		}
	}
	if got, err := Open(key, "download", a); err != nil || string(got) != `{"f":"1"}` {
		t.Fatalf("open: %q %v", got, err)
	}
	if _, err := Open(key, "index", a); !errors.Is(err, ErrOpen) {
		t.Fatalf("another binding: %v", err)
	}
	if _, err := Open(k.Registry(), "download", a); !errors.Is(err, ErrOpen) {
		t.Fatalf("another key: %v", err)
	}
	for i := range a {
		c := bytes.Clone(a)
		c[i] ^= 1
		if _, err := Open(key, "download", c); err == nil {
			t.Fatalf("a change at byte %d opened", i)
		}
	}
	if _, err := Deterministic(key[:16], "download", nil); err == nil {
		t.Fatal("a short key sealed")
	}
}

func TestLoadKEK(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "kek")
	kek := make([]byte, KeySize)
	_, _ = rand.Read(kek)
	if err := os.WriteFile(good, []byte(base64.StdEncoding.EncodeToString(kek)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadKEK(good)
	if err != nil || !bytes.Equal(got, kek) {
		t.Fatalf("LoadKEK: %v", err)
	}
	bad := filepath.Join(dir, "bad")
	secret := "c2VjcmV0LXRoYXQtaXMtdG9vLXNob3J0" //nolint:gosec // G101: a short key the test refuses
	_ = os.WriteFile(bad, []byte(secret), 0o600)
	_, err = LoadKEK(bad)
	if err == nil || bytes.Contains([]byte(err.Error()), []byte(secret)) {
		t.Fatalf("a short KEK: %v", err)
	}
	if _, err := LoadKEK(filepath.Join(dir, "none")); err == nil {
		t.Fatal("a missing file loaded")
	}
}

// One person id in two families names neither the same keys nor the same directories (SR1 L1), and the length
// prefixes keep ("a/b", "c") and ("a", "b/c") apart.
func TestPersonKeysAreAccountBound(t *testing.T) {
	k := testKeys(t)
	if string(k.Profile("acc_one", "per_a")) == string(k.Profile("acc_two", "per_a")) ||
		string(k.Files("acc_one", "per_a")) == string(k.Files("acc_two", "per_a")) ||
		string(k.Person("acc_one", "per_a")) == string(k.Person("acc_two", "per_a")) ||
		k.PersonHash("acc_one", "per_a") == k.PersonHash("acc_two", "per_a") {
		t.Fatal("a person id names the same keys in two families")
	}
	if k.PersonHash("a/b", "c") == k.PersonHash("a", "b/c") {
		t.Fatal("two pairs of one text share a name")
	}
}

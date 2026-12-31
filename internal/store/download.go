package store

import (
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/devXpro/browser/internal/seal"
)

// Download links: the tab's «Скачать» for a file nobody shares. The token is the person, the file and an expiry,
// sealed with a key of its own, so nothing is stored for it and nobody can make or read one without the module's key.
// It is a capability for its short life (the tab hands it only to the file's person, in their own tab document); a
// share link is the way to give a file to others.
//
// A token is deterministic (seal.Deterministic): the same person, file and expiry always give the same token, so a tab
// read twice over unchanged state is the same bytes. The tab rounds the expiry down to DownloadBucket for that.

// MaxDownloadToken bounds a token the public path takes, in characters.
const MaxDownloadToken = 1024

type downloadClaim struct {
	Acc     string `json:"a"`
	Person  string `json:"p"`
	File    string `json:"f"`
	Expires int64  `json:"e"` // Unix seconds
}

func (s *Store) downloadKey() []byte { return s.cfg.Keys.Derive("browser/download") }

// DownloadToken is a token of p's file id that works until expires; the same arguments give the same token.
func (s *Store) DownloadToken(p Person, id string, expires time.Time) (string, error) {
	plain, err := json.Marshal(downloadClaim{Acc: p.Acc, Person: p.ID, File: id, Expires: expires.Unix()})
	if err != nil {
		return "", err
	}
	sealed, err := seal.Deterministic(s.downloadKey(), "download", plain)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// ByDownloadToken gives the file a download token names, and its owner, while the token works and the file is
// there. Any other token (forged, expired, malformed, of a deleted file or person) is ErrNotFound.
func (s *Store) ByDownloadToken(token string) (Person, File, error) {
	if len(token) > MaxDownloadToken {
		return Person{}, File{}, ErrNotFound
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return Person{}, File{}, ErrNotFound
	}
	plain, err := seal.Open(s.downloadKey(), "download", sealed)
	if err != nil {
		return Person{}, File{}, ErrNotFound
	}
	var c downloadClaim
	if json.Unmarshal(plain, &c) != nil || c.Acc == "" || c.Person == "" || !ValidFileID(c.File) ||
		!s.cfg.Now().Before(time.Unix(c.Expires, 0)) {
		return Person{}, File{}, ErrNotFound
	}
	p := Person{Acc: c.Acc, ID: c.Person}
	f, err := s.File(p, c.File)
	if err != nil {
		return Person{}, File{}, ErrNotFound
	}
	return p, f, nil
}

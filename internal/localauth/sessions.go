// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package localauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/paths"
)

const (
	// SessionIdle is how long a session lasts without being used.
	SessionIdle = 30 * 24 * time.Hour
	// sessionTouch is how stale a session's recorded last use may get, so
	// a polling page does not write the file on every call.
	sessionTouch = time.Hour
	maxSessions  = 32
	// sessionRecheck is how soon an open stream notices a session that ended
	// without this process's doing: the file deleted, or its idle life.
	sessionRecheck = time.Second
)

// SessionsPath is the session file (~/.spyder/dashboard-sessions.json).
func SessionsPath() string { return filepath.Join(paths.Base(), "dashboard-sessions.json") }

// Digest is the form in which a secret is recorded: its SHA-256, in hex.
// Every secret here is 32 random bytes, so the digest gives nothing away.
func Digest(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// NewSecret returns 32 random bytes as hex, the form of the credential, a
// session token and a one-time code.
func NewSecret() (string, error) {
	buf := make([]byte, credentialBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// session is one dashboard session as stored: never its token.
type session struct {
	Token      string    `json:"token_sha256"`
	Credential string    `json:"credential_sha256"` // the credential it was made under
	Key        string    `json:"passkey,omitempty"` // the passkey that opened it
	Created    time.Time `json:"created"`
	Used       time.Time `json:"used"`
}

// Sessions are the tokens dashboard pages hold in place of the credential.
// A session is trusted like the credential, but the routes that make
// sessions or register passkeys ask for more (HoldsCredential, Session). That
// keeps a session from making another through those routes; it does not
// confine it, since it may run programs as the owner (verify). A session ends
// after SessionIdle without use, and with the credential it was made under. The file is read again whenever it changes, so deleting
// it ends every session at once.
type Sessions struct {
	path       string
	credential string // digest

	mu     sync.Mutex
	list   []session
	stamp  fileStamp
	loaded bool
	now    func() time.Time
	saved  chan struct{} // closed, and replaced, at each save
}

type fileStamp struct {
	info fs.FileInfo // nil when there is no file
}

func (a fileStamp) same(b fileStamp) bool {
	if a.info == nil || b.info == nil {
		return a.info == nil && b.info == nil
	}
	return os.SameFile(a.info, b.info) && a.info.ModTime().Equal(b.info.ModTime()) && a.info.Size() == b.info.Size()
}

// NewSessions returns the sessions kept at path for a daemon whose
// credential is cred.
func NewSessions(path, cred string) *Sessions {
	return &Sessions{path: path, credential: Digest(cred), now: time.Now, saved: make(chan struct{})}
}

// Mint makes a session and returns its token, which is not kept. key is the
// id of the passkey that opened it, or "".
func (s *Sessions) Mint(key string) (string, error) {
	token, err := NewSecret()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	now := s.now().UTC()
	list := append(append([]session(nil), s.list...),
		session{Token: Digest(token), Credential: s.credential, Key: key, Created: now, Used: now})
	if len(list) > maxSessions {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Used.After(list[j].Used) })
		list = list[:maxSessions]
	}
	if err := s.save(list); err != nil {
		return "", err
	}
	return token, nil
}

// End ends the session whose id is id.
func (s *Sessions) End(id string) error {
	return s.end(func(x session) bool { return x.Token == id })
}

// EndByKey ends the sessions that the passkey key opened, except the one
// whose id is keep. No key is an error: it would name every session a code
// opened.
func (s *Sessions) EndByKey(key, keep string) error {
	if key == "" {
		return errors.New("no passkey named")
	}
	return s.end(func(x session) bool { return x.Key == key && x.Token != keep })
}

func (s *Sessions) end(ends func(session) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	var list []session
	for _, x := range s.list {
		if !ends(x) {
			list = append(list, x)
		}
	}
	if len(list) == len(s.list) {
		return nil
	}
	return s.save(list)
}

// live reports whether the session id is live, without counting as a use of
// it, and returns a channel closed at the next change made here.
func (s *Sessions) live(id string) (bool, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	return slices.ContainsFunc(s.list, func(x session) bool { return x.Token == id }), s.saved
}

// waitEnd blocks until the session id has ended, and reports true, or until
// ctx is done.
func (s *Sessions) waitEnd(ctx context.Context, id string) bool {
	tick := time.NewTicker(sessionRecheck)
	defer tick.Stop()
	for {
		live, saved := s.live(id)
		if !live {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-saved:
		case <-tick.C:
		}
	}
}

// check returns the id of the live session token names, or "".
func (s *Sessions) check(token string) string {
	id := Digest(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	for i, x := range s.list {
		if x.Token != id {
			continue
		}
		if now := s.now().UTC(); now.Sub(x.Used) > sessionTouch {
			list := append([]session(nil), s.list...)
			list[i].Used = now
			if err := s.save(list); err != nil {
				// The session still works; it only may idle out early. Keep
				// the new time in memory so this is not said on every call.
				slog.Error("dashboard session use not recorded", "error", err)
				s.list = list
			}
		}
		return id
	}
	return ""
}

// load brings s.list up to date with the file and drops sessions that have
// ended. The caller holds s.mu.
func (s *Sessions) load() {
	var stamp fileStamp
	if info, err := os.Stat(s.path); err == nil {
		stamp.info = info
	}
	if !s.loaded || !stamp.same(s.stamp) {
		s.list, s.stamp, s.loaded = nil, stamp, true
		data, err := os.ReadFile(s.path)
		if err == nil {
			err = json.Unmarshal(data, &s.list)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Error("dashboard sessions unreadable: every dashboard tab is locked until it is unlocked again", "path", s.path, "error", err)
			s.list = nil
		}
	}
	var live []session
	for _, x := range s.list {
		if x.Credential == s.credential && s.now().Sub(x.Used) <= SessionIdle {
			live = append(live, x)
		}
	}
	s.list = live
}

// save writes list and makes it current. The caller holds s.mu.
func (s *Sessions) save(list []session) error {
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := WritePrivate(s.path, data); err != nil {
		return err
	}
	s.list = list
	s.stamp = fileStamp{}
	if info, err := os.Stat(s.path); err == nil {
		s.stamp.info = info
	}
	close(s.saved)
	s.saved = make(chan struct{})
	return nil
}

// WritePrivate writes data to path with mode 0600, by way of a file in the
// same directory renamed into place.
func WritePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if err := tmp.Chmod(fileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

type sessionKey struct{}

// Session is the id of the dashboard session ctx's caller showed, or "".
func Session(ctx context.Context) string {
	id, _ := ctx.Value(sessionKey{}).(string)
	return id
}

// HoldsCredential reports whether ctx's caller showed the credential
// itself, not a session made from it.
func HoldsCredential(ctx context.Context) bool {
	return Trusted(ctx) && Session(ctx) == ""
}

// withSession marks ctx as coming from the dashboard session id.
func withSession(ctx context.Context, id string) context.Context {
	return context.WithValue(WithTrusted(ctx), sessionKey{}, id)
}

// EnrolPath is the one-time file `spyder dashboard` leaves to prove that
// the owner, at this Mac, just asked for a page that may register a passkey.
func EnrolPath() string { return filepath.Join(paths.Base(), "dashboard-enrol") }

// ReadFresh is Read for a one-time file: it also refuses one written longer
// ago than life.
func ReadFresh(path string, life time.Duration) (string, error) {
	v, err := Read(path)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if age := time.Since(info.ModTime()); age > life {
		return "", fmt.Errorf("%s: written %v ago, want at most %v", path, age.Round(time.Second), life)
	}
	return v, nil
}

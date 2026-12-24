// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package passkey unlocks a dashboard tab: with a WebAuthn passkey (this
// Mac's fingerprint, password or PIN), or with the one-time code `spyder
// dashboard` opens the page with (ticket.go).
//
// Either way the page gets a session (localauth.Sessions), never the local
// credential. Unlocking with a passkey needs nothing else: the daemon
// verifies an assertion, signed by a registered key with the user verified,
// over a challenge it issued for its own origin.
//
// The routes here register a key only for a session that `spyder dashboard`
// opened within the last few minutes, with its one-time file still in
// ~/.spyder, and make a session only for a signature, a code, or nothing
// less than the credential. That is no limit on what a leaked credential or
// session can do in the end: both may call verify, which runs programs as the
// owner, and such a program can write the files that add a key or make a
// session. The remedy for a leak is to replace the credential. A key belongs
// to the credential it was registered under, and dies with it.
//
// No attestation is checked and no CBOR is parsed: the browser hands over
// the public key as SPKI DER, and who may register is decided above, not by
// what kind of authenticator it is.
package passkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/localauth"
)

// RPID is the WebAuthn relying party. It must be a domain, never an IP
// address, so the dashboard that uses passkeys is served as localhost.
const RPID = "localhost"

const (
	challengeLife = 2 * time.Minute
	maxCodes      = 32 // live challenges, or tickets, of one kind
	maxKeys       = 8
	maxBody       = 16 << 10
	maxName       = 40

	// Authenticator data: SHA-256 of the RP ID, one flags byte, a
	// four-byte signature counter. The counter is not checked: platform
	// passkeys always send zero.
	authDataMin      = sha256.Size + 1 + 4
	flagUserPresent  = 0x01
	flagUserVerified = 0x04

	typeCreate = "webauthn.create"
	typeGet    = "webauthn.get"
)

var b64 = base64.RawURLEncoding

// Key is one registered passkey.
type Key struct {
	ID        string    `json:"id"`         // credential id, base64url
	PublicKey string    `json:"public_key"` // SPKI DER, base64url
	Name      string    `json:"name"`       // the browser that registered it, as it named itself
	Added     time.Time `json:"added"`
	// Credential is the digest of the local credential the key was
	// registered under. Under any other the key is ignored.
	Credential string `json:"credential_sha256"`
}

// Args are what a Service works with.
type Args struct {
	Path       string // where the keys are kept
	EnrolPath  string // the one-time file `spyder dashboard` leaves
	Credential string // the local credential; "" switches everything off
	Sessions   *localauth.Sessions
}

// Service serves registration and unlocking. Passkeys are off until Enable;
// the codes `spyder dashboard` asks for work without.
type Service struct {
	args Args

	// Unlocking is open to every local process, so its challenges have a
	// pool of their own: asking for many cannot push out a registration.
	unlocks       *pool[struct{}]
	registrations *pool[string] // session id
	tickets       *pool[string] // digest of the enrolment file's nonce, or ""

	mu     sync.Mutex
	port   string
	off    string // why port is ""
	grants map[string]grant
	stale  bool // keys of another credential were reported
}

// New returns a Service with passkeys off.
func New(args *Args) *Service {
	return &Service{
		args:          *args,
		unlocks:       newPool[struct{}](challengeLife),
		registrations: newPool[string](challengeLife),
		tickets:       newPool[string](ticketLife),
		off:           "the daemon has not said that it holds localhost",
		grants:        map[string]grant{},
	}
}

// Enable turns passkeys on for a daemon that holds localhost on port, on
// both loopback addresses: a page at localhost must be this daemon's.
func (s *Service) Enable(port string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.port, s.off = port, ""
}

// Disable turns passkeys off, and why is what callers are told.
func (s *Service) Disable(why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.port, s.off = "", why
}

// Port is the port of the localhost origin that passkeys belong to, or ""
// while they are off.
func (s *Service) Port() string {
	port, _ := s.state()
	return port
}

func (s *Service) state() (port, off string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.args.Credential == "" {
		return "", "the daemon has no local credential"
	}
	return s.port, s.off
}

// Status says whether passkeys work here, or why not, which keys are
// registered, and whether the caller's session may register one now.
func (s *Service) Status(w http.ResponseWriter, r *http.Request) {
	keys, err := s.keys()
	if err != nil {
		slog.Error("passkeys unreadable", "error", err)
	}
	ids := []string{}
	for _, k := range keys {
		ids = append(ids, k.ID)
	}
	port, off := s.state()
	reply(w, map[string]any{"available": port != "", "reason": off, "ids": ids,
		"can_register": port != "" && s.mayRegister(localauth.Session(r.Context()))})
}

// Challenge issues a single-use challenge for unlocking.
func (s *Service) Challenge(w http.ResponseWriter, r *http.Request) {
	if s.ready(w, r) {
		issue(w, "challenge", s.unlocks, struct{}{})
	}
}

// RegisterChallenge issues one for registering, to a session that may.
// Mount it behind the owner gate.
func (s *Service) RegisterChallenge(w http.ResponseWriter, r *http.Request) {
	if !s.ready(w, r) {
		return
	}
	id := localauth.Session(r.Context())
	if !s.mayRegister(id) {
		fail(w, http.StatusForbidden, needsEnrol)
		return
	}
	issue(w, "challenge", s.registrations, id)
}

// issue answers with a new code. As a challenge its 64 hex digits are read
// as base64url, which gives back the same 64 characters in the client data.
func issue[T any](w http.ResponseWriter, name string, p *pool[T], v T) {
	code, err := p.issue(v)
	if err != nil {
		slog.Error("no one-time code", "error", err)
		fail(w, http.StatusInternalServerError, "no random numbers")
		return
	}
	reply(w, map[string]any{name: code})
}

// Response is what the browser sends back from either ceremony.
type Response struct {
	ID         string `json:"id"`
	ClientData string `json:"client_data"`
	AuthData   string `json:"auth_data"`
	PublicKey  string `json:"public_key,omitempty"` // registration
	Name       string `json:"name,omitempty"`       // registration
	Signature  string `json:"signature,omitempty"`  // unlocking
}

// Register stores a new key and uses up the session's leave to add one.
// Mount it behind the owner gate.
func (s *Service) Register(w http.ResponseWriter, r *http.Request) {
	var by string
	in, _, ok := s.check(w, r, typeCreate, func(challenge string) (ok bool) {
		by, ok = s.registrations.take(challenge)
		return ok
	})
	if !ok {
		return
	}
	if _, err := publicKey(in.PublicKey); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if raw, err := b64.DecodeString(in.ID); err != nil || len(raw) == 0 {
		fail(w, http.StatusBadRequest, "no key id")
		return
	}
	id := localauth.Session(r.Context())
	if by != id || !s.spendGrant(id) {
		slog.Warn("passkey registration refused: the session may not register a key")
		fail(w, http.StatusForbidden, needsEnrol)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keys, err := s.keysLocked()
	if err != nil {
		failStore(w, err)
		return
	}
	keys = slices.DeleteFunc(keys, func(k Key) bool { return k.ID == in.ID })
	name := []rune(strings.TrimSpace(in.Name))
	keys = append(keys, Key{ID: in.ID, PublicKey: in.PublicKey, Name: string(name[:min(len(name), maxName)]),
		Added: time.Now().UTC(), Credential: localauth.Digest(s.args.Credential)})
	// The newest keys win: a browser that lost its key registers again.
	var dropped []Key
	if n := len(keys) - maxKeys; n > 0 {
		dropped, keys = keys[:n], keys[n:]
	}
	if err := s.save(keys); err != nil {
		failStore(w, err)
		return
	}
	for _, k := range dropped {
		if err := s.args.Sessions.EndByKey(k.ID, id); err != nil {
			slog.Error("sessions of a dropped passkey not ended", "error", err)
		}
	}
	slog.Warn("a passkey that unlocks the dashboard's owner actions was registered", "file", s.args.Path, "keys", len(keys))
	reply(w, map[string]any{"ok": true})
}

// Keys lists the registered keys. Mount it behind the owner gate.
func (s *Service) Keys(w http.ResponseWriter, r *http.Request) {
	keys, err := s.keys()
	if err != nil {
		failStore(w, err)
		return
	}
	out := []map[string]any{}
	for _, k := range keys {
		out = append(out, map[string]any{"id": k.ID, "name": k.Name, "added": k.Added})
	}
	reply(w, map[string]any{"keys": out})
}

// Lock ends the caller's own session: the page's Lock button. It is open,
// since it ends only the session the caller shows.
func (s *Service) Lock(w http.ResponseWriter, r *http.Request) {
	if !isPost(w, r) {
		return
	}
	if id := localauth.Session(r.Context()); id != "" {
		s.mu.Lock()
		delete(s.grants, id)
		s.mu.Unlock()
		if err := s.args.Sessions.End(id); err != nil {
			failStore(w, err)
			return
		}
		slog.Info("a dashboard tab locked itself")
	}
	reply(w, map[string]any{"ok": true})
}

// Remove forgets a key and ends the sessions it opened, except the
// caller's own. It works while passkeys are off. Mount it behind the owner
// gate.
func (s *Service) Remove(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID string `json:"id"`
	}
	if !isPost(w, r) || !decode(w, r, &in) {
		return
	}
	// Held to the end, so that the key cannot open another session between.
	s.mu.Lock()
	defer s.mu.Unlock()
	keys, err := s.keysLocked()
	if err != nil {
		failStore(w, err)
		return
	}
	named := func(k Key) bool { return k.ID == in.ID }
	if in.ID == "" || !slices.ContainsFunc(keys, named) {
		fail(w, http.StatusNotFound, "no passkey with that id")
		return
	}
	// The sessions go first: if that fails, the key is still listed, to be
	// removed again.
	if err := s.args.Sessions.EndByKey(in.ID, localauth.Session(r.Context())); err != nil {
		failStore(w, err)
		return
	}
	if err := s.save(slices.DeleteFunc(keys, named)); err != nil {
		failStore(w, err)
		return
	}
	slog.Warn("a dashboard passkey was removed", "file", s.args.Path)
	reply(w, map[string]any{"ok": true})
}

// Unlock verifies an assertion and answers with a new session.
func (s *Service) Unlock(w http.ResponseWriter, r *http.Request) {
	in, signed, ok := s.check(w, r, typeGet, func(challenge string) bool {
		_, ok := s.unlocks.take(challenge)
		return ok
	})
	if !ok {
		return
	}
	// Held to the end, so that a key being removed cannot open a session
	// after its sessions were ended.
	s.mu.Lock()
	defer s.mu.Unlock()
	keys, err := s.keysLocked()
	if err != nil {
		failStore(w, err)
		return
	}
	sig, err := b64.DecodeString(in.Signature)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad signature")
		return
	}
	for _, k := range keys {
		if k.ID != in.ID {
			continue
		}
		pub, err := publicKey(k.PublicKey)
		if err != nil {
			failStore(w, err)
			return
		}
		digest := sha256.Sum256(signed)
		if !ecdsa.VerifyASN1(pub, digest[:], sig) {
			break
		}
		token, err := s.args.Sessions.Mint(k.ID)
		if err != nil {
			failStore(w, err)
			return
		}
		slog.Info("dashboard unlocked with a passkey")
		reply(w, map[string]any{"session": token})
		return
	}
	slog.Warn("passkey unlock refused: no registered key signed it")
	fail(w, http.StatusForbidden, "that key is not registered with spyder")
}

// check reads a ceremony response and verifies everything but the
// signature: kind, a live challenge of that kind (take uses it up), the
// daemon's own origin, the RP ID, and that the user was present and
// verified. signed is the bytes an assertion signs.
func (s *Service) check(w http.ResponseWriter, r *http.Request, kind string, take func(string) bool) (in Response, signed []byte, ok bool) {
	if !s.ready(w, r) {
		return in, nil, false
	}
	if !decode(w, r, &in) {
		return in, nil, false
	}
	clientData, err1 := b64.DecodeString(in.ClientData)
	authData, err2 := b64.DecodeString(in.AuthData)
	var client struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}
	if err1 != nil || err2 != nil || len(authData) < authDataMin || json.Unmarshal(clientData, &client) != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return in, nil, false
	}
	live := take(client.Challenge)
	port := s.Port()
	rp := sha256.Sum256([]byte(RPID))
	flags := authData[sha256.Size]
	switch {
	case !live || port == "":
		err1 = errors.New("the request expired; try again")
	case client.Type != kind || client.CrossOrigin:
		err1 = errors.New("wrong kind of response")
	case client.Origin != "http://"+net.JoinHostPort(RPID, port):
		err1 = errors.New("signed for another page")
	case string(authData[:sha256.Size]) != string(rp[:]):
		err1 = errors.New("signed for another site")
	case flags&flagUserPresent == 0 || flags&flagUserVerified == 0:
		err1 = errors.New("your fingerprint, password or PIN was not checked")
	}
	if err1 != nil {
		slog.Warn("passkey response refused", "reason", err1)
		fail(w, http.StatusForbidden, err1.Error())
		return in, nil, false
	}
	hash := sha256.Sum256(clientData)
	return in, append(authData, hash[:]...), true
}

// ready refuses a call while passkeys are off, or that is not a POST.
func (s *Service) ready(w http.ResponseWriter, r *http.Request) bool {
	if !isPost(w, r) {
		return false
	}
	if port, off := s.state(); port == "" {
		fail(w, http.StatusNotFound, "passkeys are off: "+off)
		return false
	}
	return true
}

func isPost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	return true
}

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(into); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
		return false
	}
	return true
}

func publicKey(spki string) (*ecdsa.PublicKey, error) {
	der, err := b64.DecodeString(spki)
	if err != nil {
		return nil, errors.New("bad public key")
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, errors.New("bad public key")
	}
	pub, ok := k.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("want a P-256 key")
	}
	return pub, nil
}

func (s *Service) keys() ([]Key, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keysLocked()
}

// keysLocked returns the keys registered under this credential. It reads
// the file each time, so that deleting it removes every key at once. The
// caller holds s.mu.
func (s *Service) keysLocked() ([]Key, error) {
	data, err := os.ReadFile(s.args.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Key
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("%s: %w", s.args.Path, err)
	}
	mine := localauth.Digest(s.args.Credential)
	var keys []Key
	for _, k := range all {
		if k.Credential == mine {
			keys = append(keys, k)
		}
	}
	if n := len(all) - len(keys); n > 0 && !s.stale {
		s.stale = true
		slog.Warn("ignoring passkeys registered under another local credential; `spyder dashboard` offers to set one up again",
			"file", s.args.Path, "ignored", n)
	}
	return keys, nil
}

func (s *Service) save(keys []Key) error {
	data, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return err
	}
	return localauth.WritePrivate(s.args.Path, data)
}

// failStore answers a fault in spyder's own files. What it was goes to the
// log: it names paths, and the caller may be anybody.
func failStore(w http.ResponseWriter, err error) {
	slog.Error("dashboard unlock: spyder's files", "error", err)
	fail(w, http.StatusInternalServerError, "spyder could not use its key files; its log says why")
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

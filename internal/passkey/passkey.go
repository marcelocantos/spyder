// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package passkey lets a plain dashboard tab unlock the owner's actions
// with a WebAuthn passkey (Touch ID on this Mac) instead of a Terminal
// command.
//
// Registering a key needs the local credential (the daemon's owner route),
// so only someone who already has owner access can add one. Unlocking needs
// no credential: it verifies an assertion, signed by a registered key with
// the user verified, over a challenge this daemon issued for the daemon's
// own origin, and answers with the local credential, which the page keeps
// exactly as `spyder dashboard` leaves it.
//
// No attestation is checked and no CBOR is parsed: the browser hands over
// the public key as SPKI DER, and who may register is decided by the
// credential, not by what kind of authenticator it is.
package passkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
	"path/filepath"
	"sync"
	"time"
)

// RPID is the WebAuthn relying party. It must be a domain, never an IP
// address, so the dashboard that uses passkeys is served as localhost.
const RPID = "localhost"

const (
	challengeBytes = 32
	challengeLife  = 2 * time.Minute
	maxChallenges  = 32
	maxKeys        = 8
	maxBody        = 16 << 10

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
	Added     time.Time `json:"added"`
}

// Service serves registration and unlocking. It does nothing until Enable.
type Service struct {
	path       string
	credential string

	mu         sync.Mutex
	port       string
	challenges map[string]challenge
}

type challenge struct {
	kind    string
	expires time.Time
}

// New returns a Service keeping keys at path and unlocking credential.
func New(path, credential string) *Service {
	return &Service{path: path, credential: credential, challenges: map[string]challenge{}}
}

// Enable turns the service on for a daemon that holds localhost on port,
// on both loopback addresses: a page at localhost must be this daemon's.
func (s *Service) Enable(port string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.port = port
}

func (s *Service) enabledPort() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.credential == "" {
		return ""
	}
	return s.port
}

// Redirect sends a dashboard page asked for by loopback IP address to the
// same page at localhost, where a passkey can be used. The browser carries
// the URL fragment across.
func (s *Service) Redirect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		port := s.enabledPort()
		host, got, err := net.SplitHostPort(r.Host)
		if port != "" && err == nil && got == port && (host == "127.0.0.1" || host == "::1") {
			u := *r.URL
			u.Scheme, u.Host = "http", net.JoinHostPort(RPID, port)
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, u.String(), http.StatusTemporaryRedirect)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Status says whether unlocking is possible here and whether a key exists.
func (s *Service) Status(w http.ResponseWriter, r *http.Request) {
	keys, err := s.keys()
	if err != nil {
		slog.Error("passkeys unreadable", "path", s.path, "error", err)
	}
	ids := []string{}
	for _, k := range keys {
		ids = append(ids, k.ID)
	}
	reply(w, map[string]any{"available": s.enabledPort() != "", "ids": ids})
}

// Challenge issues a single-use challenge for unlocking.
func (s *Service) Challenge(w http.ResponseWriter, r *http.Request) { s.issue(w, r, typeGet) }

// RegisterChallenge issues one for registering. Mount it behind the owner
// gate.
func (s *Service) RegisterChallenge(w http.ResponseWriter, r *http.Request) {
	s.issue(w, r, typeCreate)
}

func (s *Service) issue(w http.ResponseWriter, r *http.Request, kind string) {
	if !s.ready(w, r) {
		return
	}
	buf := make([]byte, challengeBytes)
	if _, err := rand.Read(buf); err != nil {
		fail(w, http.StatusInternalServerError, "no random numbers")
		return
	}
	c := b64.EncodeToString(buf)
	s.mu.Lock()
	now := time.Now()
	oldest := ""
	for k, v := range s.challenges {
		if now.After(v.expires) {
			delete(s.challenges, k)
		} else if oldest == "" || v.expires.Before(s.challenges[oldest].expires) {
			oldest = k
		}
	}
	if len(s.challenges) >= maxChallenges {
		delete(s.challenges, oldest)
	}
	s.challenges[c] = challenge{kind: kind, expires: now.Add(challengeLife)}
	s.mu.Unlock()
	reply(w, map[string]any{"challenge": c})
}

// Response is what the browser sends back from either ceremony.
type Response struct {
	ID         string `json:"id"`
	ClientData string `json:"client_data"`
	AuthData   string `json:"auth_data"`
	PublicKey  string `json:"public_key,omitempty"` // registration
	Signature  string `json:"signature,omitempty"`  // unlocking
}

// Register stores a new key. Mount it behind the owner gate.
func (s *Service) Register(w http.ResponseWriter, r *http.Request) {
	in, _, ok := s.check(w, r, typeCreate)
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
	s.mu.Lock()
	defer s.mu.Unlock()
	keys, err := s.keys()
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	// The newest keys win: a browser that lost its key registers again.
	kept := []Key{}
	for _, k := range keys {
		if k.ID != in.ID {
			kept = append(kept, k)
		}
	}
	kept = append(kept, Key{ID: in.ID, PublicKey: in.PublicKey, Added: time.Now().UTC()})
	if len(kept) > maxKeys {
		kept = kept[len(kept)-maxKeys:]
	}
	if err := s.save(kept); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.Warn("a passkey that unlocks the dashboard's owner actions was registered", "file", s.path, "keys", len(kept))
	reply(w, map[string]any{"ok": true})
}

// Unlock verifies an assertion and answers with the local credential.
func (s *Service) Unlock(w http.ResponseWriter, r *http.Request) {
	in, signed, ok := s.check(w, r, typeGet)
	if !ok {
		return
	}
	keys, err := s.keys()
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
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
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		digest := sha256.Sum256(signed)
		if !ecdsa.VerifyASN1(pub, digest[:], sig) {
			break
		}
		slog.Info("dashboard unlocked with a passkey")
		reply(w, map[string]any{"credential": s.credential})
		return
	}
	slog.Warn("passkey unlock refused: no registered key signed it")
	fail(w, http.StatusForbidden, "that key is not registered with spyder")
}

// check reads a ceremony response and verifies everything but the
// signature: kind, a live challenge of that kind (used up here), the
// daemon's own origin, the RP ID, and that the user was present and
// verified. signed is the bytes an assertion signs.
func (s *Service) check(w http.ResponseWriter, r *http.Request, kind string) (in Response, signed []byte, ok bool) {
	if !s.ready(w, r) {
		return in, nil, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		fail(w, http.StatusBadRequest, "bad request")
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
	s.mu.Lock()
	c, found := s.challenges[client.Challenge]
	delete(s.challenges, client.Challenge)
	port := s.port
	s.mu.Unlock()
	rp := sha256.Sum256([]byte(RPID))
	flags := authData[sha256.Size]
	switch {
	case !found || c.kind != kind || time.Now().After(c.expires):
		err1 = errors.New("the request expired; try again")
	case client.Type != kind || client.CrossOrigin:
		err1 = errors.New("wrong kind of response")
	case client.Origin != "http://"+net.JoinHostPort(RPID, port):
		err1 = errors.New("signed for another page")
	case string(authData[:sha256.Size]) != string(rp[:]):
		err1 = errors.New("signed for another site")
	case flags&flagUserPresent == 0 || flags&flagUserVerified == 0:
		err1 = errors.New("Touch ID or your password was not checked")
	}
	if err1 != nil {
		slog.Warn("passkey response refused", "reason", err1)
		fail(w, http.StatusForbidden, err1.Error())
		return in, nil, false
	}
	hash := sha256.Sum256(clientData)
	return in, append(authData, hash[:]...), true
}

// ready refuses a call while the service is off, or that is not a POST.
func (s *Service) ready(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Method != http.MethodPost:
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
	case s.enabledPort() == "":
		fail(w, http.StatusNotFound, "passkeys are not available on this daemon")
	default:
		return true
	}
	return false
}

func publicKey(spki string) (*ecdsa.PublicKey, error) {
	der, err := b64.DecodeString(spki)
	if err != nil {
		return nil, errors.New("bad public key")
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("bad public key: %w", err)
	}
	pub, ok := k.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("want a P-256 key")
	}
	return pub, nil
}

// keys reads the file each time, so that deleting it revokes every key at
// once.
func (s *Service) keys() ([]Key, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []Key
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	return keys, nil
}

func (s *Service) save(keys []Key) error {
	data, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".passkeys-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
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

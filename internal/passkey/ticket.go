// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package passkey

import (
	"crypto/subtle"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/localauth"
)

const (
	// ticketLife is how long `spyder dashboard`'s code opens a session.
	ticketLife = time.Minute
	// enrolLife is how long after `spyder dashboard` its page may register
	// a passkey.
	enrolLife = 10 * time.Minute

	needsEnrol = "to add a passkey, run `spyder dashboard` in Terminal and set it up in the page that opens"
)

// grant is a session's leave to register one passkey.
type grant struct {
	nonce   string // digest of the enrolment file's nonce
	expires time.Time
}

// Ticket gives `spyder dashboard` a single-use code that a page redeems for
// a session. The caller must show the credential itself, whatever the owner
// gate says: a session cannot make another. A caller that also sends the
// nonce it left in the enrolment file proves it writes the owner's files,
// and the session may then register a passkey. Mount it behind the owner
// gate.
func (s *Service) Ticket(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enrol string `json:"enrol"`
	}
	if !isPost(w, r) {
		return
	}
	if !localauth.HoldsCredential(r.Context()) {
		fail(w, http.StatusForbidden, "a code is only for a caller with the local credential itself")
		return
	}
	if !decode(w, r, &in) {
		return
	}
	nonce := ""
	if in.Enrol != "" && s.enrolFile(localauth.Digest(in.Enrol)) {
		nonce = localauth.Digest(in.Enrol)
	}
	code, err := s.tickets.issue(nonce)
	if err != nil {
		slog.Error("no one-time code", "error", err)
		fail(w, http.StatusInternalServerError, "no random numbers")
		return
	}
	// A page that may use a passkey has to be at localhost.
	reply(w, map[string]any{"ticket": code, "localhost": s.Port() != ""})
}

// Redeem swaps a code for a session. It is open: the code is the proof.
func (s *Service) Redeem(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Ticket string `json:"ticket"`
	}
	if !isPost(w, r) || !decode(w, r, &in) {
		return
	}
	nonce, ok := s.tickets.take(in.Ticket)
	if !ok {
		slog.Warn("a dashboard code was refused: used already, too old, or made up")
		fail(w, http.StatusForbidden, "that code was used already or is over a minute old")
		return
	}
	token, err := s.args.Sessions.Mint("")
	if err != nil {
		failStore(w, err)
		return
	}
	if nonce != "" {
		s.mu.Lock()
		now := time.Now()
		for id, g := range s.grants {
			if now.After(g.expires) {
				delete(s.grants, id)
			}
		}
		s.grants[localauth.Digest(token)] = grant{nonce: nonce, expires: now.Add(enrolLife)}
		s.mu.Unlock()
	}
	slog.Info("dashboard unlocked with a code from `spyder dashboard`")
	reply(w, map[string]any{"session": token})
}

// enrolFile reports whether the enrolment file is there, fresh, and holds
// the nonce with this digest.
func (s *Service) enrolFile(digest string) bool {
	nonce, err := localauth.ReadFresh(s.args.EnrolPath, enrolLife)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("the dashboard enrolment file was not accepted", "error", err)
		}
		return false
	}
	return subtle.ConstantTimeCompare([]byte(localauth.Digest(nonce)), []byte(digest)) == 1
}

// mayRegister reports whether the session id may register a passkey now.
func (s *Service) mayRegister(id string) bool {
	s.mu.Lock()
	g, ok := s.grants[id]
	s.mu.Unlock()
	return ok && time.Now().Before(g.expires) && s.enrolFile(g.nonce)
}

// spendGrant uses up the session's leave to register, and with it the
// enrolment file. False when there is none, or the file cannot be deleted.
func (s *Service) spendGrant(id string) bool {
	if !s.mayRegister(id) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.grants[id]; !ok {
		return false // spent by a call beside this one
	}
	delete(s.grants, id)
	if err := os.Remove(s.args.EnrolPath); err != nil {
		slog.Error("the dashboard enrolment file could not be deleted", "error", err)
		return false
	}
	return true
}

// pool holds single-use random codes, each with a value and a short life.
type pool[T any] struct {
	life time.Duration
	mu   sync.Mutex
	live map[string]entry[T]
}

type entry[T any] struct {
	value   T
	expires time.Time
}

func newPool[T any](life time.Duration) *pool[T] {
	return &pool[T]{life: life, live: map[string]entry[T]{}}
}

// issue returns a new code for v. A full pool drops its oldest.
func (p *pool[T]) issue(v T) (string, error) {
	code, err := localauth.NewSecret()
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	oldest := ""
	for k, e := range p.live {
		if now.After(e.expires) {
			delete(p.live, k)
		} else if oldest == "" || e.expires.Before(p.live[oldest].expires) {
			oldest = k
		}
	}
	if len(p.live) >= maxCodes {
		delete(p.live, oldest)
	}
	p.live[code] = entry[T]{value: v, expires: now.Add(p.life)}
	return code, nil
}

// take uses code up and returns its value; false when it is not live.
func (p *pool[T]) take(code string) (T, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.live[code]
	delete(p.live, code)
	if !ok || time.Now().After(e.expires) {
		var zero T
		return zero, false
	}
	return e.value, true
}

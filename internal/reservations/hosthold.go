// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package reservations

import (
	"errors"
	"fmt"
	"time"
)

// HostHoldOwner is the owner reported while spyder holds every device
// for host-wide work (restarting the adb server, 🎯T196.1).
const HostHoldOwner = "spyder:host"

// HoldHost takes every device at once: it fails with a *Conflict while
// any reservation is live, and while held, Acquire and Authorize refuse
// every device as held by HostHoldOwner. Since every path that takes a
// device acquires through the store, nothing can start under the hold.
// The hold lapses after ttl even if release is never called.
func (s *Store) HoldHost(note string, ttl time.Duration) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.hostHold != nil && now.Before(s.hostHold.ExpiresAt) {
		return nil, errors.New("host already held: " + s.hostHold.Note)
	}
	if live := s.listLocked(); len(live) > 0 {
		r := live[0]
		return nil, &Conflict{Reservation: r}
	}
	h := &Reservation{Device: "*", Owner: HostHoldOwner, ExpiresAt: now.Add(ttl), Note: note, CreatedAt: now}
	s.hostHold = h
	return func() {
		s.mu.Lock()
		if s.hostHold == h {
			s.hostHold = nil
		}
		s.mu.Unlock()
	}, nil
}

// hostHoldLocked returns the conflict a caller meets on key while the
// host is held, or nil.
func (s *Store) hostHoldLocked(key string) error {
	h := s.hostHold
	if h == nil {
		return nil
	}
	if !s.now().Before(h.ExpiresAt) {
		s.hostHold = nil
		return nil
	}
	r := *h
	r.Device = key
	return &Conflict{Reservation: r}
}

// HostHeld describes a live host hold, or "".
func (s *Store) HostHeld() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hostHold == nil || !s.now().Before(s.hostHold.ExpiresAt) {
		return ""
	}
	return fmt.Sprintf("%s until %s", s.hostHold.Note, s.hostHold.ExpiresAt.Format(time.RFC3339))
}

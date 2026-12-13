// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/reservations"
)

// TestEveryReservationChangeIsARegisteredEvent: the handler publishes each
// store change as "reservation.<kind>", and the notifier refuses a type it
// does not list. Drive a store with settling through every lifecycle step
// and check that each kind it emits is registered, so a new kind cannot
// ship as "unknown event type" again (reservation.settled did, v0.128.0).
func TestEveryReservationChangeIsARegisteredEvent(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	s, err := reservations.New("", reservations.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	s.EnableSettling(time.Minute)
	kinds := map[string]bool{}
	s.AddOnChange(func(kind string, _ reservations.Reservation) { kinds[kind] = true })

	settle := func() {
		r, ok := s.Get("d")
		if !ok || !r.IsSettling() {
			t.Fatalf("not settling: %+v", r)
		}
		s.Settled("d", r.Gen)
	}
	if _, err := s.Acquire("d", "a", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Renew("d", "a", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := s.Release("d", "a"); err != nil {
		t.Fatal(err)
	}
	settle()
	if _, err := s.Acquire("d", "b", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour) // b expires into settling
	settle()
	if _, err := s.Acquire("d", "c", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour) // c expires, then its settling times out
	s.List()
	now = now.Add(2 * time.Minute)
	s.List()

	registered := map[string]bool{}
	for _, e := range notify.EventTypes() {
		registered[e.Name] = true
	}
	for _, k := range []string{"acquired", "renewed", "released", "expired", "settled"} {
		if !kinds[k] {
			t.Errorf("lifecycle never emitted %q; the test no longer covers it", k)
		}
	}
	for k := range kinds {
		if !registered["reservation."+k] {
			t.Errorf("store emits %q but reservation.%s is not a registered event type", k, k)
		}
	}
}

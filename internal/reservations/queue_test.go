// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package reservations

import (
	"errors"
	"testing"
	"time"
)

// Three waiters on one device are served first come, first served, and
// each sees its place.
func TestQueueServesInOrder(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	q := NewQueue(func() time.Time { return now })
	a := q.Join("a", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})
	now = now.Add(time.Second)
	b := q.Join("b", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})
	now = now.Add(time.Second)
	c := q.Join("c", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})

	for i, w := range []Waiter{a, b, c} {
		if pos, n := q.Position(w.Ticket); pos != i+1 || n != 3 {
			t.Fatalf("%s: position %d of %d", w.Owner, pos, n)
		}
	}
	// A retried join keeps its place.
	if again := q.Join("b", "device A23", true, "", time.Hour, time.Hour, []string{"A23"}); again.Ticket != b.Ticket {
		t.Fatal("rejoin got a new ticket")
	}

	free := true
	var order []string
	serve := func() {
		q.Serve(func(Waiter, string) string {
			if free {
				return ""
			}
			return "held"
		}, func(w Waiter, key string) (uint64, bool) {
			order = append(order, w.Owner)
			free = false
			return 1, true
		}, func(Waiter, string, uint64) {})
	}
	for range 3 {
		serve() // device comes free: the head gets it
		serve() // still held: nobody else does
		head := q.Waiters()[0]
		if head.Granted == "" {
			t.Fatalf("head %s not granted", head.Owner)
		}
		q.Leave(head.Ticket)
		free = true
	}
	if got := len(order); got != 3 || order[0] != "a" || order[1] != "b" || order[2] != "c" {
		t.Fatalf("served %v, want [a b c]", order)
	}
}

// A selector waiter takes the device an earlier device waiter cannot
// use, but never one promised to an earlier waiter.
func TestQueueSelectorAndPromises(t *testing.T) {
	q := NewQueue(nil)
	q.Join("pin", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})
	sel := q.Join("any", "selector android", false, "", time.Hour, time.Hour, []string{"A23", "S21"})
	freeSet := map[string]bool{"A23": true, "S21": true}
	got := map[string]string{}
	q.Serve(func(_ Waiter, k string) string {
		if freeSet[k] {
			return ""
		}
		return "held"
	}, func(w Waiter, k string) (uint64, bool) { got[w.Owner] = k; return 1, true }, func(Waiter, string, uint64) {})
	if got["pin"] != "A23" || got["any"] != "S21" {
		t.Fatalf("grants %v", got)
	}
	if w, _ := q.Get(sel.Ticket); w.Granted != "S21" {
		t.Fatalf("selector waiter granted %q", w.Granted)
	}
}

func TestQueuePruneAndEstimate(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	q := NewQueue(func() time.Time { return now })
	w := q.Join("gone", "device A23", true, "", time.Hour, 10*time.Minute, []string{"A23"})
	now = now.Add(2 * time.Minute)
	if gone := q.Prune(); len(gone) != 1 || gone[0].Ticket != w.Ticket {
		t.Fatalf("stale waiter not pruned: %v", gone)
	}
	q.NoteHold("A23", 10*time.Minute)
	held := []Holding{{Key: "A23", Since: now.Add(-4 * time.Minute), ExpiresAt: now.Add(time.Hour)}}
	if got := q.EstimateWait(1, held); got != 6*time.Minute {
		t.Fatalf("position 1: %v, want 6m", got)
	}
	if got := q.EstimateWait(3, held); got != 26*time.Minute {
		t.Fatalf("position 3: %v, want 26m", got)
	}
}

// The store refuses anyone who would jump the queue, whatever path they
// come by: a poller, a pending action, a later waiter. Only the head
// waiter for the device may take it.
func TestStoreEnforcesQueueOrder(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	s, err := New("", WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	q := s.Queue()
	q.Join("a", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})
	q.Join("b", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})

	for _, owner := range []string{"poller", "pending:act-1", "b"} {
		_, err := s.Acquire("A23", owner, time.Minute, "")
		var c *Conflict
		if !errors.As(err, &c) || !c.Queued || c.Head != "a" {
			t.Fatalf("%s should be refused behind a: %v", owner, err)
		}
	}
	if _, err := s.Acquire("S21", "poller", time.Minute, ""); err != nil {
		t.Fatalf("a device nobody waits for is free: %v", err)
	}
	if _, err := s.Acquire("A23", "a", time.Minute, ""); err != nil {
		t.Fatalf("head refused: %v", err)
	}

	// A waiter that stops calling loses its place in the store's eyes
	// too, before any prune runs.
	s2, _ := New("", WithNow(func() time.Time { return now }))
	s2.Queue().Join("gone", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})
	now = now.Add(2 * DefaultStale)
	if _, err := s2.Acquire("A23", "poller", time.Minute, ""); err != nil {
		t.Fatalf("a stale waiter still blocks: %v", err)
	}
}

// With settling on, a lease that ends holds the device for cleanup; it
// is handed over only after Settled, or after the settling hold lapses.
func TestStoreSettling(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	s, _ := New("", WithNow(func() time.Time { return now }))
	s.EnableSettling(time.Minute)
	var kinds []string
	s.AddOnChange(func(k string, _ Reservation) { kinds = append(kinds, k) })

	if _, err := s.Acquire("A23", "a", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Release("A23", "a"); err != nil {
		t.Fatal(err)
	}
	if r, ok := s.Get("A23"); !ok || !r.IsSettling() {
		t.Fatalf("released device not settling: %+v %v", r, ok)
	}
	if _, err := s.Acquire("A23", "b", time.Hour, ""); !IsConflict(err) {
		t.Fatalf("taken while settling: %v", err)
	}
	if err := s.Release("A23", "a"); err != nil {
		t.Fatalf("a second release by the old holder: %v", err)
	}
	r, _ := s.Get("A23")
	s.Settled("A23", r.Gen+1) // another hold's number: no effect
	if _, err := s.Acquire("A23", "b", time.Hour, ""); !IsConflict(err) {
		t.Fatalf("a Settled for another hold ended this one: %v", err)
	}
	s.Settled("A23", r.Gen)
	if _, err := s.Acquire("A23", "b", time.Hour, ""); err != nil {
		t.Fatalf("not handed over after Settled: %v", err)
	}

	// Expiry settles too, and a settling hold that lapses hands over.
	now = now.Add(2 * time.Hour)
	if r, ok := s.Get("A23"); !ok || !r.IsSettling() {
		t.Fatalf("expired lease not settling: %+v", r)
	}
	now = now.Add(2 * time.Minute)
	if _, ok := s.Get("A23"); ok {
		t.Fatal("lapsed settling hold still holds the device")
	}
	want := []string{"acquired", "released", "settled", "acquired", "expired", "settled"}
	if len(kinds) != len(want) {
		t.Fatalf("events %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("events %v, want %v", kinds, want)
		}
	}
}

// A late call cannot revive a waiter past its deadline, and a rejoin
// does not extend the deadline.
func TestQueueTouchChecksExpiryFirst(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	q := NewQueue(func() time.Time { return now })
	w := q.Join("a", "device A23", true, "", time.Hour, time.Minute, []string{"A23"})
	now = now.Add(30 * time.Second)
	if again := q.Join("a", "device A23", true, "", time.Hour, time.Hour, []string{"A23"}); !again.Deadline.Equal(w.Deadline) {
		t.Fatalf("rejoin moved the deadline from %v to %v", w.Deadline, again.Deadline)
	}
	now = now.Add(time.Minute)
	if _, ok := q.Touch(w.Ticket); ok {
		t.Fatal("a waiter past its deadline was revived")
	}
	if len(q.Waiters()) != 0 {
		t.Fatal("expired waiter not removed")
	}
}

// A waiter that leaves between the grant being taken and being published
// leaves no claim behind: Serve undoes it. A waiter that leaves after
// publication gets the grant back from Leave.
func TestQueueGrantPublishIsAtomicWithLeave(t *testing.T) {
	q := NewQueue(nil)
	w := q.Join("gone", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})
	var undone []string
	q.Serve(func(Waiter, string) string { return "" },
		func(w Waiter, key string) (uint64, bool) {
			q.Leave(w.Ticket) // the caller goes away mid-grant
			return 1, true
		},
		func(w Waiter, key string, _ uint64) { undone = append(undone, key) })
	if len(undone) != 1 || undone[0] != "A23" {
		t.Fatalf("grant to a departed waiter not undone: %v", undone)
	}

	w = q.Join("late", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})
	q.Serve(func(Waiter, string) string { return "" }, func(Waiter, string) (uint64, bool) { return 7, true }, func(Waiter, string, uint64) {})
	left, ok := q.Leave(w.Ticket)
	if !ok || left.Granted != "A23" || left.GrantGen != 7 {
		t.Fatalf("Leave did not report the grant: %+v", left)
	}
}

// The queue's undo gives back exactly the claim it took: when the owner
// renewed the lease in between (a plain reserve by the same owner), the
// renewal is a different generation and survives.
func TestReleaseExactSparesARenewal(t *testing.T) {
	s, _ := New("")
	claim, err := s.Acquire("A23", "w", time.Minute, "claim")
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := s.Acquire("A23", "w", time.Hour, "own reserve")
	if err != nil || renewed.Gen == claim.Gen {
		t.Fatalf("renewal kept the claim's generation: %+v %v", renewed, err)
	}
	if s.ReleaseExact("A23", "w", claim.Gen) {
		t.Fatal("undo released the owner's renewal")
	}
	if r, ok := s.Get("A23"); !ok || r.Gen != renewed.Gen {
		t.Fatalf("renewal gone: %+v", r)
	}
	if !s.ReleaseExact("A23", "w", renewed.Gen) {
		t.Fatal("exact release of the current lease failed")
	}
}

// Forced interleaving: the queue takes a claim for a waiter, the owner
// renews it with its own reserve, then the waiter leaves before the
// grant is published. Serve's undo gives back only the claim; the
// owner's renewal survives.
func TestServeUndoSparesSameOwnerRenewal(t *testing.T) {
	s, _ := New("")
	q := s.Queue()
	w := q.Join("w", "device A23", true, "", time.Hour, time.Hour, []string{"A23"})
	q.Serve(func(Waiter, string) string { return "" },
		func(w Waiter, key string) (uint64, bool) {
			r, err := s.Acquire(key, w.Owner, time.Minute, "claim")
			if err != nil {
				return 0, false
			}
			if _, err := s.Acquire(key, w.Owner, time.Hour, "own reserve"); err != nil { // renewal
				t.Fatal(err)
			}
			q.Leave(w.Ticket)
			return r.Gen, true
		},
		func(w Waiter, key string, gen uint64) { s.ReleaseExact(key, w.Owner, gen) })
	_ = w
	if r, ok := s.Get("A23"); !ok || r.Owner != "w" || r.Note != "own reserve" {
		t.Fatalf("the owner's renewal was released by the undo: %+v %v", r, ok)
	}
}

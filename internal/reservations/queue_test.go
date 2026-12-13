// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package reservations

import (
	"testing"
	"time"
)

// Three waiters on one device are served first come, first served, and
// each sees its place.
func TestQueueServesInOrder(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	q := NewQueue(func() time.Time { return now })
	a := q.Join("a", "device A23", "", time.Hour, time.Hour, []string{"A23"})
	now = now.Add(time.Second)
	b := q.Join("b", "device A23", "", time.Hour, time.Hour, []string{"A23"})
	now = now.Add(time.Second)
	c := q.Join("c", "device A23", "", time.Hour, time.Hour, []string{"A23"})

	for i, w := range []Waiter{a, b, c} {
		if pos, n := q.Position(w.Ticket); pos != i+1 || n != 3 {
			t.Fatalf("%s: position %d of %d", w.Owner, pos, n)
		}
	}
	// A retried join keeps its place.
	if again := q.Join("b", "device A23", "", time.Hour, time.Hour, []string{"A23"}); again.Ticket != b.Ticket {
		t.Fatal("rejoin got a new ticket")
	}

	free := true
	var order []string
	serve := func() {
		q.Serve(func(string) string {
			if free {
				return ""
			}
			return "held"
		}, func(w Waiter, key string) bool {
			order = append(order, w.Owner)
			free = false
			return true
		})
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
	q.Join("pin", "device A23", "", time.Hour, time.Hour, []string{"A23"})
	sel := q.Join("any", "selector android", "", time.Hour, time.Hour, []string{"A23", "S21"})
	freeSet := map[string]bool{"A23": true, "S21": true}
	got := map[string]string{}
	q.Serve(func(k string) string {
		if freeSet[k] {
			return ""
		}
		return "held"
	}, func(w Waiter, k string) bool { got[w.Owner] = k; return true })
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
	w := q.Join("gone", "device A23", "", time.Hour, 10*time.Minute, []string{"A23"})
	now = now.Add(2 * time.Minute)
	if gone := q.Prune(90 * time.Second); len(gone) != 1 || gone[0].Ticket != w.Ticket {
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

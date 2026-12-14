// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"testing"
	"time"
)

// The Fold on 2026-12-14: something dropped its attachment and spyder
// reconnected it every five seconds, each time a notification and a
// sound (🎯T336).
func TestReconnectGovernor_BacksOffAndStopsForPersonal(t *testing.T) {
	for _, personal := range []bool{false, true} {
		g := newReconnectGovernor()
		t0 := time.Date(2026, 12, 14, 19, 29, 0, 0, time.UTC)
		clock := t0
		attempts := 0
		for clock.Before(t0.Add(time.Hour)) {
			if ok, _ := g.allow("FOLD", clock); ok {
				attempts++
				g.connected("FOLD", personal, clock)
			}
			clock = clock.Add(5 * time.Second) // dropped again by the next round
		}
		if personal {
			if attempts != personalStopAt+1 {
				t.Fatalf("personal: %d reconnects in an hour, want %d then stop", attempts, personalStopAt+1)
			}
			if ok, why := g.allow("FOLD", clock); ok || why == "" {
				t.Fatal("personal device not stopped")
			}
			g.reset("FOLD")
			if ok, _ := g.allow("FOLD", clock); !ok {
				t.Fatal("USB re-attach did not resume reconnects")
			}
		} else if attempts > 12 {
			t.Fatalf("lab device: %d reconnects in an hour under a 5 s drop loop; backoff not working", attempts)
		}
	}
}

// A device whose attachment stayed up before it left is not penalised
// when it comes back.
func TestReconnectGovernor_StableAttachmentsAreNotFlaps(t *testing.T) {
	g := newReconnectGovernor()
	t0 := time.Now()
	for i := range 10 {
		at := t0.Add(time.Duration(i) * 10 * time.Minute)
		if ok, why := g.allow("FOLD", at); !ok {
			t.Fatalf("reconnect %d refused: %s", i, why)
		}
		g.connected("FOLD", true, at)
		g.seen("FOLD", at.Add(5*time.Minute)) // up for five minutes, then gone
	}
}

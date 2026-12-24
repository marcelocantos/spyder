// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/inventory"
)

// The Fold on 2026-12-14: something dropped its attachment and spyder
// reconnected it every five seconds, each time a notification and a
// sound (🎯T336). On 2026-12-20 the answer to that, stopping for good,
// left the owner's phone unreachable until a USB plug or a restart.
func TestReconnectGovernor_SlowsButNeverStops(t *testing.T) {
	for _, personal := range []bool{false, true} {
		g := newReconnectGovernor()
		t0 := time.Date(2026, 12, 14, 19, 29, 0, 0, time.UTC)
		attempts := func(from, to time.Time) (n int) {
			for clock := from; clock.Before(to); clock = clock.Add(5 * time.Second) {
				if ok, _ := g.allow("FOLD", at1, clock); ok {
					n++
					g.connected("FOLD", at1, personal, clock) // dropped again by the next round
				}
			}
			return n
		}
		first := attempts(t0, t0.Add(time.Hour))
		later := attempts(t0.Add(time.Hour), t0.Add(3*time.Hour))
		if first > 12 || later < 2 || later > 6 {
			t.Fatalf("personal=%t: %d reconnects in the first hour, %d in the next two", personal, first, later)
		}
		if g.suspended("FOLD") != personal {
			t.Fatalf("personal=%t suspended=%t", personal, g.suspended("FOLD"))
		}
		// The dropper goes away: the next attempt holds, and the
		// history is forgotten.
		at := t0.Add(4 * time.Hour)
		g.connected("FOLD", at1, personal, at)
		g.seen("FOLD", at.Add(flapWindow))
		if ok, why := g.allow("FOLD", at1, at.Add(flapWindow)); !ok || g.suspended("FOLD") {
			t.Fatalf("personal=%t still held after a stable attachment: %s", personal, why)
		}
	}
}

const (
	at1 = "192.168.1.2:1111"
	at2 = "192.168.1.2:2222"
)

// flapped returns a governor holding a suspended personal device, last
// reconnected at the returned time, and advertising at at1.
func flapped(t *testing.T) (*reconnectGovernor, time.Time) {
	t.Helper()
	g := newReconnectGovernor()
	clock := time.Date(2026, 12, 20, 14, 45, 0, 0, time.UTC)
	g.advertised("FOLD", at1, clock)
	for range personalSuspendAt + 1 {
		g.connected("FOLD", at1, true, clock)
	}
	g.advertised("FOLD", at1, clock)
	if ok, why := g.allow("FOLD", at1, clock); ok || !strings.Contains(why, "only occasionally") || !g.dropping("FOLD", clock) {
		t.Fatalf("not suspended: %q", why)
	}
	return g, clock
}

func TestReconnectGovernor_RetriesAtOnceWhenSomethingChanges(t *testing.T) {
	for name, change := range map[string]func(*reconnectGovernor, time.Time) (string, time.Time){
		"back on the network": func(g *reconnectGovernor, at time.Time) (string, time.Time) {
			back := at.Add(flapWindow)
			g.advertised("FOLD", at1, back)
			return at1, back
		},
		"wireless debugging toggled": func(g *reconnectGovernor, at time.Time) (string, time.Time) {
			g.advertised("FOLD", at2, at.Add(5*time.Second))
			return at2, at.Add(5 * time.Second)
		},
		"the Mac woke": func(g *reconnectGovernor, at time.Time) (string, time.Time) {
			g.woke()
			return at1, at.Add(5 * time.Second)
		},
	} {
		g, at := flapped(t)
		endpoint, when := change(g, at)
		if ok, why := g.allow("FOLD", endpoint, when); !ok {
			t.Fatalf("%s: not retried: %s", name, why)
		}
		// One quiet retry, not a fresh burst of them.
		g.connected("FOLD", endpoint, true, when)
		g.advertised("FOLD", endpoint, when.Add(5*time.Second))
		if ok, _ := g.allow("FOLD", endpoint, when.Add(5*time.Second)); ok || !g.suspended("FOLD") {
			t.Fatalf("%s: one retry that dropped again did not go back to waiting", name)
		}
	}
	// A discovery round that merely misses the device is not an absence,
	// and two records for two ports are not a new port each time.
	g, at := flapped(t)
	g.advertised("FOLD", at2, at)
	g.connected("FOLD", at1, true, at)
	for i := 1; i < 30; i++ {
		when := at.Add(time.Duration(i) * 10 * time.Second)
		g.advertised("FOLD", []string{at1, at2}[i%2], when)
		if ok, _ := g.allow("FOLD", at1, when); ok {
			t.Fatalf("round %d reset a suspended device", i)
		}
	}
}

// A connect that attaches and fails its identity proof notifies the
// phone too. It is spaced out per address.
func TestReconnectGovernor_FailedProofBacksOffPerAddress(t *testing.T) {
	g := newReconnectGovernor()
	t0 := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)
	n := 0
	for clock := t0; clock.Before(t0.Add(time.Hour)); clock = clock.Add(5 * time.Second) {
		if ok, _ := g.allow("FOLD", at1, clock); ok {
			n++
			g.failed("FOLD", at1, "no proof", clock)
		}
		if ok, why := g.allow("FOLD", at2, clock); !ok {
			t.Fatalf("one address held another: %s", why)
		}
	}
	if n < 4 || n > 9 {
		t.Fatalf("%d attempts in an hour", n)
	}
}

// A device whose attachment stayed up before it left is not penalised
// when it comes back.
func TestReconnectGovernor_StableAttachmentsAreNotFlaps(t *testing.T) {
	g := newReconnectGovernor()
	t0 := time.Now()
	for i := range 10 {
		at := t0.Add(time.Duration(i) * 10 * time.Minute)
		if ok, why := g.allow("FOLD", at1, at); !ok {
			t.Fatalf("reconnect %d refused: %s", i, why)
		}
		g.connected("FOLD", at1, true, at)
		g.seen("FOLD", at.Add(5*time.Minute)) // up for five minutes, then gone
	}
}

// Plugging the device in resumes reconnects once, even when its
// enrolment fails, and a device that stays on USB does not keep
// resetting the governor.
func TestReconnectGovernor_ResetOnceWhenUSBAppears(t *testing.T) {
	write := wirelessFixture(t)
	inv := inventory.New()
	stop := func() {
		at := time.Now()
		for range personalSuspendAt + 2 {
			reconnects.connected("PHONE", at1, true, at)
		}
		if ok, _ := reconnects.allow("PHONE", at1, at); ok {
			t.Fatal("governor did not stop the device")
		}
	}
	stop()
	// An adb that lists the device but answers nothing else, so
	// enrolment fails.
	write("adb", "#!/bin/sh\ncase \"$1\" in devices) cat \"$SPYDER_DATA_DIR/devices\";; *) exit 1;; esac\n")
	write("devices", "PHONE device usb:1 transport_id:1\n")
	enrolled := enrollAttached(t.Context(), "adb", inv, nil)
	if len(enrolled) != 0 {
		t.Fatalf("enrolment should fail: %v", enrolled)
	}
	if ok, why := reconnects.allow("PHONE", at1, time.Now()); !ok {
		t.Fatalf("plug-in did not resume reconnects: %s", why)
	}
	stop()
	// Still on the cable: the same line, an offline poll, a new
	// transport id. None of these is a plug-in.
	for _, devices := range []string{
		"PHONE device usb:1 transport_id:1\n",
		"PHONE offline usb:1 transport_id:1\n",
		"PHONE device usb:1 transport_id:7\n",
	} {
		write("devices", devices)
		enrollAttached(t.Context(), "adb", inv, enrolled)
		if ok, _ := reconnects.allow("PHONE", at1, time.Now()); ok {
			t.Fatalf("a device still on USB reset the governor again (%q)", devices)
		}
	}
	// Unplugged, then plugged in again.
	write("devices", "")
	enrollAttached(t.Context(), "adb", inv, enrolled)
	write("devices", "PHONE offline usb:1 transport_id:8\n")
	enrollAttached(t.Context(), "adb", inv, enrolled)
	if ok, why := reconnects.allow("PHONE", at1, time.Now()); !ok {
		t.Fatalf("re-plug did not resume reconnects: %s", why)
	}
}

// wifi_resume clears a suspension without a restart or a cable.
func TestResume(t *testing.T) {
	wirelessFixture(t)
	for range personalSuspendAt + 1 {
		reconnects.connected("PHONE", at1, true, time.Now())
	}
	reconnects.failed("OTHER", at2, "no proof", time.Now())
	if got := Resume("PHONE"); len(got) != 1 || got[0] != "PHONE" {
		t.Fatalf("resumed %v", got)
	}
	if ok, why := reconnects.allow("PHONE", at1, time.Now()); !ok {
		t.Fatalf("still held: %s", why)
	}
	if got := Resume(""); len(got) != 1 || got[0] != "OTHER" {
		t.Fatalf("resume all %v", got)
	}
	if got := Resume(""); len(got) != 0 {
		t.Fatalf("nothing left to resume, got %v", got)
	}
}

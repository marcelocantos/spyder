// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/inventory"
)

const toggle = "turn Wireless debugging off and on"

// The notice a person reads, for each cause discovery finds, through the real
// discovery round: the retry is offered, in the body and as the button, only
// when spyder is waiting out a delay the retry clears. No command is run.
func TestUnreachableNoticeAsksOnlyForWhatHelps(t *testing.T) {
	const alias = "-Marcelo's big Fold"
	const command = `spyder wifi_resume --device='PHONE'` // never the alias
	const endpoint = "192.168.1.9:12345"                  // the fixture's adb fails its proof
	answer := func(says string) func(t *testing.T) {
		return func(t *testing.T) {
			path := filepath.Join(os.Getenv("SPYDER_DATA_DIR"), "adb")
			script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in connect) echo '%s';; esac\n", says)
			if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		cause     func(t *testing.T)
		want, not []string
		run       bool
	}{
		"attachments keep being dropped": {
			cause: func(*testing.T) {
				for range personalSuspendAt + 1 {
					reconnects.connected("PHONE", endpoint, true, time.Now())
				}
			},
			want: []string{"keeps being dropped", "To retry now run `" + command + "`", toggle},
			run:  true,
		},
		"never enrolled": {
			cause: func(t *testing.T) {
				if err := os.Remove(keyPath("PHONE")); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"connect it by USB once to enroll it"},
			not:  []string{toggle},
		},
		"never enrolled, with an old delay": {
			cause: func(t *testing.T) {
				for range personalSuspendAt + 1 {
					reconnects.connected("PHONE", endpoint, true, time.Now())
				}
				if err := os.Remove(keyPath("PHONE")); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"connect it by USB once to enroll it"},
			not:  []string{toggle},
		},
		"identity not proven": {
			cause: func(*testing.T) {
				reconnects.failed("PHONE", endpoint, strings.TrimPrefix(rejectUnproven, "rejected wireless attachment: "), time.Now())
			},
			want: []string{"reconnect USB to enroll"},
			not:  []string{toggle},
		},
		"key not accepted": {
			cause: answer("failed to authenticate to " + endpoint),
			want:  []string{"connect it by USB once and allow debugging"},
			not:   []string{toggle},
		},
		"connect fails": {
			cause: answer("failed to connect to " + endpoint),
			want:  []string{"adb connect failed", toggle},
		},
	} {
		t.Run(name, func(t *testing.T) {
			write := wirelessFixture(t)
			write("inventory.json", `[{"alias":"`+alias+`","platform":"android","android_serial":"PHONE","tags":["personal"]}]`)
			t.Cleanup(func() { clearBlocked("PHONE") })
			c.cause(t)
			inv, sink := inventory.New(), &recordingSink{}
			w := newReachWatch(sink)
			advertised, usable := connect(t.Context(), "adb", inv, []service{{"adb-PHONE-xyz", endpoint}})
			t0 := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
			w.observe(inv, advertised, usable, t0)
			w.observe(inv, advertised, usable, t0.Add(unreachableAfter))
			if len(sink.raised) != 1 {
				t.Fatalf("raised %+v", sink.raised)
			}
			n := sink.raised[0]
			for _, s := range c.want {
				if !strings.Contains(n.Body, s) {
					t.Errorf("body lacks %q: %s", s, n.Body)
				}
			}
			for _, s := range c.not {
				if strings.Contains(n.Body, s) {
					t.Errorf("body offers %q: %s", s, n.Body)
				}
			}
			var run []string
			commands := 0
			if c.run {
				run, commands = []string{command}, 1
			}
			if !slices.Equal(n.Run, run) || strings.Count(n.Body, "wifi_resume") != commands {
				t.Errorf("run %q, body %s", n.Run, n.Body)
			}
			if n.Title != "Spyder cannot reach "+alias+" over Wi-Fi" {
				t.Errorf("title %q", n.Title)
			}
		})
	}
}

// No route, through the real diagnosis: each fault on the Mac puts its own
// instruction in the notice, and none offers the phone's toggle or a retry.
func TestUnreachableNoticeForAFaultOnTheMac(t *testing.T) {
	const settled = "Installs for it wait until then."
	const retrying = "Installs for it wait; spyder keeps retrying."
	for name, c := range map[string]struct {
		setup     func(h *fakeHost)
		confirmed bool
		helps     recovery
		want      []string
		not       []string
		last      string
	}{
		"nothing on the Mac reaches it": {
			setup: func(h *fakeHost) { h.dialErr.Store(dialResult{errors.New("no route to host")}) },
			helps: recoverMacNetwork,
			want:  []string{`check that "spyder" is on in ` + settingsPath, "share a network"},
			last:  retrying,
		},
		"suspected": {
			helps: recoverWait,
			want:  []string{"suspected:"},
			last:  retrying,
		},
		"confirmed, spyder restarts the server": {
			confirmed: true,
			helps:     recoverMacRestart,
			want:      []string{"Spyder restarts the server"},
			not:       []string{ownerRecovery},
			last:      settled,
		},
		"confirmed, the owner must act": {
			setup:     func(h *fakeHost) { h.known.Store(false) },
			confirmed: true,
			helps:     recoverMacPermission,
			want:      []string{ownerRecovery},
			last:      settled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := setupLocalNet(t)
			if c.setup != nil {
				c.setup(h)
			}
			why, helps := noteNoRoute(t.Context(), DefaultAddr, "FOLD", foldEP)
			if c.confirmed {
				for range confirmFailures {
					noteNoRoute(t.Context(), DefaultAddr, "FOLD", foldEP)
				}
				ageEvidence(foldEP, confirmWindow)
				why, helps = noteNoRoute(t.Context(), DefaultAddr, "FOLD", foldEP)
			}
			if helps != c.helps {
				t.Fatalf("helps %d, want %d: %s", helps, c.helps, why)
			}
			n := unreachableNotice("FOLD", "Fold", why, helps, time.Now())
			for _, s := range c.want {
				if !strings.Contains(n.Body, s) {
					t.Errorf("body lacks %q: %s", s, n.Body)
				}
			}
			for _, s := range append(c.not, toggle, "wifi_resume") {
				if strings.Contains(n.Body, s) {
					t.Errorf("body offers %q: %s", s, n.Body)
				}
			}
			if len(n.Run) != 0 || !strings.HasSuffix(n.Body, c.last) {
				t.Errorf("run %q, body %s", n.Run, n.Body)
			}
		})
	}
}

// A notice whose cause has changed is replaced, once the change has settled,
// so its button never outlives the delay it clears.
func TestUnreachableNoticeFollowsTheCause(t *testing.T) {
	write := wirelessFixture(t)
	write("inventory.json", `[{"alias":"Fold","platform":"android","android_serial":"PHONE","tags":["personal"]}]`)
	t.Cleanup(func() { clearBlocked("PHONE") })
	inv, sink := inventory.New(), &recordingSink{}
	w := newReachWatch(sink)
	here := map[string]bool{"PHONE": true}
	clock := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	rounds := func(d time.Duration, why string, helps recovery) {
		for end := clock.Add(d); clock.Before(end); clock = clock.Add(5 * time.Second) {
			noteBlocked("PHONE", why, helps)
			w.observe(inv, here, nil, clock)
		}
	}
	rounds(15*time.Minute, "dropped", recoverResume)
	// Too brief to be worth another notice.
	rounds(time.Minute, "connect failed", recoverToggle)
	rounds(5*time.Minute, "dropped", recoverResume)
	if len(sink.raised) != 1 || len(sink.raised[0].Run) != 1 {
		t.Fatalf("raised %+v", sink.raised)
	}
	// One other advice, then a second: neither inherits the other's time.
	rounds(flapWindow-5*time.Second, "connect failed", recoverToggle)
	rounds(5*time.Second, "connect it by USB", recoverUSB)
	if len(sink.raised) != 1 {
		t.Fatalf("replaced by advice seen for 5s: %+v", sink.raised[1:])
	}
	rounds(10*time.Minute, "connect it by USB", recoverUSB)
	if len(sink.raised) != 2 || len(sink.raised[1].Run) != 0 || !strings.Contains(sink.raised[1].Body, "connect it by USB") {
		t.Fatalf("raised %+v", sink.raised)
	}
	// The Mac will restart the server; then it turns out it cannot.
	rounds(5*time.Minute, "restarts by itself", recoverMacRestart)
	rounds(5*time.Minute, "allow it in Settings", recoverMacPermission)
	if len(sink.raised) != 4 || !strings.Contains(sink.raised[3].Body, "allow it in Settings") {
		t.Fatalf("raised %+v", sink.raised)
	}
}

// Elsewhere the diagnosis names the one command too, for that device only.
func TestWirelessBlockerScopesItsCommand(t *testing.T) {
	t.Cleanup(func() { clearBlocked("PHONE") })
	noteBlocked("PHONE", "dropped", recoverResume)
	if got := WirelessBlocker("PHONE"); got != "dropped (`spyder wifi_resume --device='PHONE'` retries now)" {
		t.Error(got)
	}
	noteBlocked("PHONE", "not enrolled", recoverUSB)
	if got := WirelessBlocker("PHONE"); got != "not enrolled" {
		t.Error(got)
	}
}

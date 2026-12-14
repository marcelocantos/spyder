// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package vdevidle

import (
	"context"
	"strings"
	"testing"
	"time"
)

// fixtureTree is what a cv job's emulator looks like in ps: the qemu
// process under a python helper, under a shell, under the cv job, under
// the cv daemon. Nothing on the command line names the emulator, and no
// adb call overlaps a scan, so only the ancestry says it is in use.
func fixtureTree(f *fakeHost) {
	f.ps[600] = "1 0:30.00 90000 /Users/x/.local/bin/cv -daemon -mcp 127.0.0.1:18748"
	f.ps[601] = "600 0:00.10 20000 /Users/x/.local/bin/cv --cv-job-token=abc"
	f.ps[602] = "601 0:00.01 4000 sh -c exec \"$@\""
	f.ps[603] = "602 0:01.00 50000 python3 scripts/lab_emulator.py"
	f.ps[100] = "603 0:00.10 20000 /Users/x/Library/Android/sdk/emulator/emulator -avd spyder_fold -no-window -no-audio"
	f.ps[900] = "1 0:05.00 80000 spyder serve"
}

// An emulator whose launching process (here a cv job's python fixture)
// is still running is in use for as long as that process lives, however
// sparse its adb traffic. The simulator, with no live launcher, goes.
func TestEmulatorUnderLiveLauncherIsNeverHalted(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	fixtureTree(f)
	hooks := r.hooks()
	hooks.Self = 900
	w := New(Config{}, f.host(), hooks, c.now)
	for range 180 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	for _, d := range r.halted {
		if d.Kind == KindEmulator {
			t.Fatalf("halted an emulator whose launcher is still running: %+v", w.Status().Devices)
		}
	}
	if len(r.halted) == 0 {
		t.Fatalf("the simulator, with no live launcher, was never halted")
	}
	for _, d := range w.Status().Devices {
		if d.Kind == KindEmulator && !strings.Contains(d.LastUseBy, "python3") {
			t.Errorf("emulator last use %q should name its live launcher", d.LastUseBy)
		}
	}
}

// An orphan (its launcher gone, parent launchd) and an emulator spyder
// started itself, through a shell that still runs, are both halted once
// idle, and each halt says why: what launched it or that nothing did.
func TestOrphanedAndSpyderStartedEmulatorsAreHalted(t *testing.T) {
	cases := map[string]struct {
		setup func(f *fakeHost)
		self  int
		want  string
	}{
		"orphan": {func(f *fakeHost) {}, 900, "no launching process found"},
		"spyder-started via a live shell": {func(f *fakeHost) {
			f.ps[900] = "1 0:05.00 80000 spyder serve"
			f.ps[901] = "900 0:00.01 4000 sh -c emulator -avd spyder_fold"
			f.ps[100] = "901 0:00.10 20000 /Users/x/Library/Android/sdk/emulator/emulator -avd spyder_fold -no-window -no-audio"
		}, 900, "started by spyder"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, c, r := newFake(), newClock(), &recorder{}
			tc.setup(f)
			hooks := r.hooks()
			hooks.Self = tc.self
			w := New(Config{}, f.host(), hooks, c.now)
			for range 25 {
				w.Tick(context.Background())
				c.advance(time.Minute)
			}
			var got *Halt
			for i, h := range r.halts {
				if h.Device.Kind == KindEmulator {
					got = &r.halts[i]
				}
			}
			if got == nil {
				t.Fatalf("emulator not halted: %+v", w.Status().Devices)
			}
			if !strings.Contains(got.Launcher, tc.want) || !strings.Contains(got.Reason, tc.want) {
				t.Errorf("halt record does not say why: launcher %q reason %q, want %q", got.Launcher, got.Reason, tc.want)
			}
		})
	}
}

// When the launching process exits, the emulator becomes an orphan and
// is halted only after a full idle limit from then, not at once.
func TestEmulatorIsHaltedAfterItsLauncherExits(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	fixtureTree(f)
	hooks := r.hooks()
	hooks.Self = 900
	w := New(Config{}, f.host(), hooks, c.now)
	for range 60 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	// The fixture finishes; the emulator is reparented to launchd.
	for _, pid := range []int{600, 601, 602, 603} {
		delete(f.ps, pid)
	}
	f.ps[100] = "1 0:00.10 20000 /Users/x/Library/Android/sdk/emulator/emulator -avd spyder_fold -no-window -no-audio"
	exited := c.t.Add(-time.Minute) // the last tick that still saw the launcher
	var haltedAt time.Time
	for range 40 {
		w.Tick(context.Background())
		for _, h := range r.halts {
			if h.Device.Kind == KindEmulator && haltedAt.IsZero() {
				haltedAt = c.t
			}
		}
		c.advance(time.Minute)
	}
	if haltedAt.IsZero() {
		t.Fatal("orphaned emulator never halted")
	}
	if got := haltedAt.Sub(exited); got < DefaultIdleAfter {
		t.Errorf("halted %v after its launcher exited, before the %v limit", got, DefaultIdleAfter)
	}
}

// A launcher that appears between the idle decision and the halt (the
// emulator was re-parented under a live process) stops the halt.
func TestCheckHaltRefusesALiveLauncher(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	hooks := r.hooks()
	hooks.Self = 900
	var refused error
	hooks.Halt = func(ctx context.Context, d Device) error {
		if d.Kind != KindEmulator {
			return nil
		}
		fixtureTree(f)
		refused = CheckHalt(ctx, d)
		return refused
	}
	w := New(Config{}, f.host(), hooks, c.now)
	for range 25 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if refused == nil || !strings.Contains(refused.Error(), "still running") {
		t.Fatalf("CheckHalt = %v, want a refusal naming the live launcher", refused)
	}
}

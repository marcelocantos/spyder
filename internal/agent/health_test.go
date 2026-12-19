// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestProbeErrorKeepsRunnerAndLastVerified(t *testing.T) {
	verified := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	var calls, launches int
	sup := NewSupervisor(&SupervisorArgs{
		Now: func() time.Time { return verified },
		Probe: func(string) (Observation, error) {
			calls++
			if calls == 1 {
				return Observation{
					Tethered: true, LockKnown: true, Installed: true,
					RunnerAlive: true, Authorized: true, RunnerPID: 42,
					Verified: true, VerifiedDetail: "device.apps.state",
				}, nil
			}
			return Observation{}, errors.New("tunnel dial: connection refused")
		},
		Effects: Effects{Launch: func(string) (int, error) {
			launches++
			return 7, nil
		}},
	})
	snap, err := sup.Tick("dev")
	if err != nil || !snap.Ready || snap.Runner.PID != 42 || snap.Health.LastVerifiedDetail != "device.apps.state" {
		t.Fatalf("verified %+v err=%v", snap, err)
	}
	snap, err = sup.Tick("dev")
	if err == nil || launches != 0 || snap.Ready || snap.Runner.PID != 42 || snap.Health.Blocker != BlockerTransport {
		t.Fatalf("probe %+v launches=%d err=%v", snap, launches, err)
	}
	if !snap.Health.LastVerified.Equal(verified) || snap.Health.LastVerifiedDetail != "device.apps.state" {
		t.Fatalf("lost verification %+v", snap.Health)
	}
}

func TestEndedConsentWaitsForAttend(t *testing.T) {
	start := time.Date(2026, 12, 19, 10, 41, 0, 0, time.UTC)
	now := start
	var launches int
	cleared := false
	sup := NewSupervisor(&SupervisorArgs{
		Now: func() time.Time { return now },
		Probe: func(string) (Observation, error) {
			if !cleared {
				return Observation{Tethered: true, LockKnown: true, Installed: true, ConsentRequired: true, LastExit: "Timed out while enabling automation mode"}, nil
			}
			return Observation{Tethered: true, LockKnown: true, Installed: true}, nil
		},
		Effects: Effects{
			ResetConsent: func(string) { cleared = true },
			Launch: func(string) (int, error) {
				launches++
				return 0, ErrConsentPending
			},
		},
	})
	snap, err := sup.Tick("dev")
	if err != nil || launches != 0 || snap.Health.Blocker != BlockerConsentRequired || snap.Ready {
		t.Fatalf("ended %+v launches=%d err=%v", snap, launches, err)
	}
	if !strings.Contains(snap.Health.Recovery, "spyder agent retry") || !strings.Contains(snap.Recovery, "spyder agent retry") {
		t.Fatalf("recovery %+v", snap)
	}
	since := snap.Health.BlockedSince
	now = now.Add(time.Minute)
	snap, err = sup.Tick("dev")
	if err != nil || launches != 0 || !snap.Health.BlockedSince.Equal(since) {
		t.Fatalf("second tick relaunched or moved the clock: %+v launches=%d err=%v", snap.Health, launches, err)
	}
	snap, err = sup.Attend("dev")
	if err != nil || launches != 1 || snap.Health.Blocker != BlockerConsentPending || snap.Consent == nil {
		t.Fatalf("attend %+v launches=%d err=%v", snap, launches, err)
	}
	if !strings.Contains(snap.Health.Recovery, "Tap Allow") || !strings.Contains(snap.Health.Recovery, "60 s") {
		t.Fatalf("prompt %q", snap.Health.Recovery)
	}
	if snap.Health.BlockedSince.Equal(since) {
		t.Fatal("blocker change did not move blocked_since")
	}
}

func TestLockDoesNotRelaunch(t *testing.T) {
	var launches int
	sup := NewSupervisor(&SupervisorArgs{
		Probe: func(string) (Observation, error) {
			return Observation{Tethered: true, LockKnown: true, Locked: true, Installed: true}, nil
		},
		Effects: Effects{Launch: func(string) (int, error) {
			launches++
			return 1, nil
		}},
	})
	snap, err := sup.Tick("phone")
	if err != nil || launches != 0 || snap.Health.Blocker != BlockerLocked || !strings.Contains(snap.Health.Recovery, "Unlock phone") {
		t.Fatalf("%+v launches=%d err=%v", snap, launches, err)
	}
}

func TestRestoreKeepsConsentAndAttempts(t *testing.T) {
	var launches int
	consent := true
	newSup := func() *Supervisor {
		return NewSupervisor(&SupervisorArgs{
			Probe: func(string) (Observation, error) {
				if consent {
					return Observation{Tethered: true, LockKnown: true, Installed: true, ConsentRequired: true}, nil
				}
				return Observation{
					Tethered: true, LockKnown: true, Installed: true,
					RunnerAlive: true, Authorized: true, RunnerPID: 43,
					Verified: true, VerifiedDetail: "device.apps.state",
				}, nil
			},
			Effects: Effects{Launch: func(string) (int, error) {
				launches++
				return 1, nil
			}},
		})
	}
	first := newSup()
	first.Restore("dev", RestorePoint{
		Condition: CondConsentRequired,
		Blocker:   BlockerConsentRequired,
		Attempts:  2,
		Recovery:  Action(BlockerConsentRequired, "dev"),
	})
	snap, err := first.Tick("dev")
	if err != nil || launches != 0 || snap.Condition != CondConsentRequired || snap.Attempts != 2 || snap.Ready {
		t.Fatalf("restored %+v launches=%d err=%v", snap, launches, err)
	}
	consent = false
	snap, err = first.Tick("dev")
	if err != nil || launches != 0 || !snap.Ready || snap.Health.Blocker != "" || snap.Health.LastVerifiedDetail != "device.apps.state" {
		t.Fatalf("verified %+v launches=%d err=%v", snap, launches, err)
	}
}

func TestQuoteNameQuotesSpaces(t *testing.T) {
	got := Action(BlockerConsentRequired, "Minicades Test iPhone")
	if !strings.Contains(got, `"Minicades Test iPhone"`) || !strings.Contains(got, "60 s") {
		t.Fatal(got)
	}
	if Command(BlockerConsentRequired, "iPad") != "spyder agent retry iPad" {
		t.Fatal(Command(BlockerConsentRequired, "iPad"))
	}
}

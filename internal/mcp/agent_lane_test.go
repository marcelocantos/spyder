// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/reservations"
)

// blockingProbe holds only its first call. A second probe, or a path
// that does not probe, can finish while the first is still inside.
func blockingProbe(entered chan struct{}, release <-chan struct{}) func(string) (agent.Observation, error) {
	var once sync.Once
	return func(string) (agent.Observation, error) {
		hold := false
		once.Do(func() {
			hold = true
			close(entered)
		})
		if hold {
			<-release
		}
		return agent.Observation{
			Tethered: true, LockKnown: true, Installed: true,
			RunnerAlive: true, Authorized: true, RunnerPID: 1,
		}, nil
	}
}

func finishedWithin(ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

func TestAgentRetryRefusedWhileReserved(t *testing.T) {
	h, store := newHandlerWithReservations(t, &stubAdapter{}, nil)
	if _, err := store.Acquire(labUDID, "job", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	var launches int
	h.agents = agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) {
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true}, nil
		},
		OwnerOf: func(id string) (string, bool) {
			r, ok := store.Get(id)
			if !ok || r.Owner == "" {
				return "", false
			}
			return r.Owner, true
		},
		Effects: agent.Effects{Launch: func(string) (int, error) {
			launches++
			return 42, agent.ErrConsentPending
		}},
	})
	res := dispatchJSON(t, h, "agent_retry", map[string]any{"device": labUDID})
	text := ""
	if len(res.Content) > 0 {
		text = res.Content[0].Text
	}
	if !res.IsError || launches != 0 || !strings.Contains(text, "job") {
		t.Fatalf("reserved retry launched: isError=%v launches=%d body=%s", res.IsError, launches, text)
	}
}

func TestRetryWaitsForInFlightProbe(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var stop sync.Once
	t.Cleanup(func() { stop.Do(func() { close(release) }) })
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: blockingProbe(entered, release),
	})
	go sup.Tick("probe-retry")
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not start")
	}
	done := make(chan struct{})
	go func() {
		_, _ = sup.Attend("probe-retry")
		close(done)
	}()
	if finishedWithin(done, 200*time.Millisecond) {
		t.Fatal("retry finished while the periodic probe was still running")
	}
	stop.Do(func() { close(release) })
	if !finishedWithin(done, 2*time.Second) {
		t.Fatal("retry did not finish after the probe")
	}
}

func TestAcquireWaitsForInFlightProbe(t *testing.T) {
	store, err := reservations.New("")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var stop sync.Once
	t.Cleanup(func() { stop.Do(func() { close(release) }) })
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: blockingProbe(entered, release),
	})
	const id = "probe-acquire"
	go sup.Tick(id)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not start")
	}
	done := make(chan struct{})
	go func() {
		_, _ = store.Acquire(id, "job", time.Hour, "")
		close(done)
	}()
	if finishedWithin(done, 200*time.Millisecond) {
		t.Fatal("acquire finished while the periodic probe was still running")
	}
	stop.Do(func() { close(release) })
	if !finishedWithin(done, 2*time.Second) {
		t.Fatal("acquire did not finish after the probe")
	}
}

func TestAcquireWaitsForAliasProbe(t *testing.T) {
	const udid = "00008103-00AABBCCDDEEFF01"
	store, err := reservations.New("", reservations.WithNormalizer(func(ref string) string {
		if ref == udid || ref == "iPad" {
			return "iPad"
		}
		return ref
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = reservations.New("") })
	entered := make(chan struct{})
	release := make(chan struct{})
	var stop sync.Once
	t.Cleanup(func() { stop.Do(func() { close(release) }) })
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: blockingProbe(entered, release),
	})
	go sup.Tick(udid)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not start")
	}
	done := make(chan struct{})
	go func() {
		_, _ = store.Acquire("iPad", "job", time.Hour, "")
		close(done)
	}()
	if finishedWithin(done, 200*time.Millisecond) {
		t.Fatal("acquire of the alias finished while the UDID probe was still running")
	}
	stop.Do(func() { close(release) })
	if !finishedWithin(done, 2*time.Second) {
		t.Fatal("acquire did not finish after the probe")
	}
}

func TestReconnectWaitsForInFlightProbe(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var stop sync.Once
	t.Cleanup(func() { stop.Do(func() { close(release) }) })
	var resets int
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: blockingProbe(entered, release),
		Effects: agent.Effects{ResetConsent: func(string) {
			resets++
		}},
	})
	go sup.Tick("probe-reconnect")
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not start")
	}
	done := make(chan struct{})
	go func() {
		_, _ = sup.Reconnect("probe-reconnect")
		close(done)
	}()
	if finishedWithin(done, 200*time.Millisecond) || resets != 0 {
		t.Fatalf("reconnect ran during the probe: done=%v resets=%d", finishedWithin(done, 0), resets)
	}
	stop.Do(func() { close(release) })
	if !finishedWithin(done, 2*time.Second) {
		t.Fatal("reconnect did not finish after the probe")
	}
	if resets != 1 {
		t.Fatalf("unreserved reconnect resets=%d", resets)
	}
}

func TestReconnectSkipsFreshBudgetWhileReserved(t *testing.T) {
	var resets int
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) {
			return agent.Observation{
				Tethered: true, LockKnown: true, Installed: true,
				RunnerAlive: true, Authorized: true, RunnerPID: 1,
			}, nil
		},
		OwnerOf: func(string) (string, bool) { return "job", true },
		Effects: agent.Effects{ResetConsent: func(string) { resets++ }},
	})
	snap, err := sup.Reconnect("reserved-reconnect")
	if err != nil || resets != 0 || snap.Condition != agent.CondReconnected {
		t.Fatalf("reserved reconnect %+v err=%v resets=%d", snap, err, resets)
	}
}

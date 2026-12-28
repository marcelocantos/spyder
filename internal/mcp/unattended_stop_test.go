// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/battery"
)

// processTable is a device's one app process, for the stub adapter. A
// stop is only recorded; nothing real is ever signalled.
type processTable struct {
	mu      sync.Mutex
	next    int
	pid     int // 0 = not running
	signals int
	// ignores makes the app survive a stop, as a game that drops its
	// window on SIGTERM and carries on does.
	ignores bool
}

func (p *processTable) start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pid == 0 {
		p.next++
		p.pid = 1000 + p.next
	}
}

func (p *processTable) quit() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pid = 0
}

func (p *processTable) sent() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.signals
}

func newProcessHandler(t *testing.T) (*Handler, *activityAdapter, *processTable) {
	t.Helper()
	h, ad := newInUseHandler(t)
	ad.set(asleep, nil)
	p := &processTable{}
	ad.stubAdapter.launchApp = func(string, string, map[string]string) error { p.start(); return nil }
	ad.stubAdapter.appPID = func(_, bundle string) (int, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.pid == 0 {
			return 0, fmt.Errorf("app %s not running", bundle)
		}
		return p.pid, nil
	}
	ad.stubAdapter.terminateApp = func(string, string) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.signals++
		if p.ignores {
			return errors.New("app is still running")
		}
		p.pid = 0
		return nil
	}
	return h, ad, p
}

func launchFor(t *testing.T, h *Handler, owner string) {
	t.Helper()
	args := map[string]any{"device": "Lab", "bundle_id": appName}
	if owner != "" {
		args["owner"] = owner
	}
	if res := dispatchJSON(t, h, "launch_app", args); res.IsError {
		t.Fatalf("launch_app: %s", resultText(t, &res))
	}
}

func acquire(t *testing.T, h *Handler, owner string) {
	t.Helper()
	if _, err := h.reservations.Acquire("Lab", owner, time.Hour, ""); err != nil {
		t.Fatal(err)
	}
}

func release(t *testing.T, h *Handler, owner string) {
	t.Helper()
	if res, _ := h.handleRelease(map[string]any{"device": "Lab", "owner": owner}); res.IsError {
		t.Fatalf("release: %v", res)
	}
}

// sweeps runs the idle sweep n times, long after any launch.
func sweeps(h *Handler, n int) {
	for i := range n {
		h.sweepIdle(time.Now().Add(time.Duration(i+1)*time.Hour), []battery.Sample{{DeviceID: "LABSERIAL"}})
		time.Sleep(100 * time.Millisecond) // stops run in the background
	}
}

func TestUnattendedStop_LeaseEndStopsWhatItStartedOnce(t *testing.T) {
	h, _, p := newProcessHandler(t)
	acquire(t, h, "agent")
	launchFor(t, h, "agent")
	release(t, h, "agent")
	sweeps(h, 3)
	if got := p.sent(); got != 1 {
		t.Fatalf("stops sent = %d, want 1", got)
	}
}

// The incident: an app that survives the stop must not be signalled
// again, every sweep, for ever.
func TestUnattendedStop_SurvivorIsSignalledOnce(t *testing.T) {
	h, _, p := newProcessHandler(t)
	p.ignores = true
	acquire(t, h, "agent")
	launchFor(t, h, "agent")
	release(t, h, "agent")
	sweeps(h, 4)
	if got := p.sent(); got != 1 {
		t.Fatalf("stops sent = %d, want 1", got)
	}
}

// Launching an app a person already has open brings their instance
// forward; it is not spyder's afterwards.
func TestUnattendedStop_AlreadyRunningAppIsLeftAlone(t *testing.T) {
	h, _, p := newProcessHandler(t)
	p.start() // opened by hand
	acquire(t, h, "agent")
	launchFor(t, h, "agent")
	release(t, h, "agent")
	sweeps(h, 2)
	if got := p.sent(); got != 0 {
		t.Fatalf("stops sent = %d to an app spyder did not start", got)
	}
}

// The app spyder started has gone and a person has opened it again.
func TestUnattendedStop_AppReopenedByHandIsLeftAlone(t *testing.T) {
	h, _, p := newProcessHandler(t)
	acquire(t, h, "agent")
	launchFor(t, h, "agent")
	p.quit()
	p.start()
	release(t, h, "agent")
	sweeps(h, 2)
	if got := p.sent(); got != 0 {
		t.Fatalf("stops sent = %d to an app opened by hand", got)
	}
}

func TestUnattendedStop_LeaseEndLeavesAnotherHoldersApp(t *testing.T) {
	h, _, p := newProcessHandler(t)
	launchFor(t, h, "") // launched with no lease
	acquire(t, h, "agent")
	release(t, h, "agent")
	time.Sleep(200 * time.Millisecond)
	if got := p.sent(); got != 0 {
		t.Fatalf("ending a lease sent %d stops to an app not launched under it", got)
	}
}

// A device someone is touching is left alone, whatever is in front.
func TestUnattendedStop_RecentlyTouchedDeviceIsLeftAlone(t *testing.T) {
	for _, c := range []struct {
		name string
		idle time.Duration
		want int
	}{
		{"touched a moment ago", 20 * time.Second, 0},
		{"untouched for five minutes", 5 * time.Minute, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ad, p := newProcessHandler(t)
			acquire(t, h, "agent")
			launchFor(t, h, "agent")
			ad.set(idleFor(withForeground(awake, "com.other"), c.idle), nil)
			release(t, h, "agent")
			time.Sleep(200 * time.Millisecond)
			if got := p.sent(); got != c.want {
				t.Fatalf("stops sent = %d, want %d", got, c.want)
			}
		})
	}
}

// agent_idle stops only what was launched under the caller's lease.
func TestUnattendedStop_AgentIdleStopsOnlyTheCallersLaunch(t *testing.T) {
	h, _, p := newProcessHandler(t)
	launchFor(t, h, "") // launched with no lease
	acquire(t, h, "agent")
	if err := h.stopIdleApp("LABSERIAL", appName); err == nil || p.sent() != 0 {
		t.Fatalf("stopped an app from before the lease: err=%v stops=%d", err, p.sent())
	}
	if err := h.stopIdleApp("LABSERIAL", "com.never.launched"); err == nil || p.sent() != 0 {
		t.Fatalf("stopped an app spyder never launched: err=%v stops=%d", err, p.sent())
	}
	p.quit()
	launchFor(t, h, "agent")
	if err := h.stopIdleApp("LABSERIAL", appName); err != nil || p.sent() != 1 {
		t.Fatalf("own launch: err=%v stops=%d", err, p.sent())
	}
}

// A lease taken while the guard is asking the device about the app wins.
func TestUnattendedStop_LeaseTakenDuringTheProbes(t *testing.T) {
	h, ad, p := newProcessHandler(t)
	launchFor(t, h, "")
	inner := ad.stubAdapter.appPID
	var once sync.Once
	ad.stubAdapter.appPID = func(id, bundle string) (int, error) {
		once.Do(func() { acquire(t, h, "someone") })
		return inner(id, bundle)
	}
	h.stopApps("LABSERIAL", []string{appName}, "test", false)
	if got := p.sent(); got != 0 {
		t.Fatalf("stops sent = %d on a device leased during the probes", got)
	}
}

// Bringing an earlier launch's app forward does not make it the new
// lease's, to stop when that lease ends.
func TestUnattendedStop_RelaunchDoesNotAdoptAnotherLeasesApp(t *testing.T) {
	h, _, p := newProcessHandler(t)
	launchFor(t, h, "")
	acquire(t, h, "agent")
	launchFor(t, h, "agent")
	release(t, h, "agent")
	time.Sleep(200 * time.Millisecond)
	if got := p.sent(); got != 0 {
		t.Fatalf("stops sent = %d for a process an earlier launch started", got)
	}
}

// An owner name is reused; a later lease under it is a different lease.
func TestUnattendedStop_SameOwnerAgainDoesNotInherit(t *testing.T) {
	h, ad, p := newProcessHandler(t)
	acquire(t, h, "agent")
	launchFor(t, h, "agent")
	ad.set(idleFor(withForeground(awake, "com.other"), time.Second), nil)
	release(t, h, "agent") // in use: left alone
	time.Sleep(200 * time.Millisecond)
	ad.set(asleep, nil)
	acquire(t, h, "agent")
	release(t, h, "agent")
	time.Sleep(200 * time.Millisecond)
	if got := p.sent(); got != 0 {
		t.Fatalf("stops sent = %d by a lease that launched nothing", got)
	}
}

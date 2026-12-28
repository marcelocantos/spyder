// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios/appservice"

	"github.com/marcelocantos/spyder/internal/battery"
	"github.com/marcelocantos/spyder/internal/device"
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
			return 0, fmt.Errorf("app not running: %s", bundle)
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

// The process seen after the launch was in the list beforehand, without
// a path: it may have been running all along.
func TestUnattendedStop_UnidentifiedProcessBeforeLaunchIsNotOurs(t *testing.T) {
	h, ad, p := newProcessHandler(t)
	const exe = "/var/containers/Bundle/Application/X/Game.app/Game"
	lookups := 0
	ad.stubAdapter.appPID = func(id, bundle string) (int, error) {
		lookups++
		path := exe
		if lookups == 1 {
			path = ""
		}
		return device.NewIOSProcessProbeAdapter(device.IOSProcessProbe{
			InstalledExecutable: func(string, string) (string, error) { return exe, nil },
			MajorVersion:        func(string) (int, error) { return 27, nil },
			Acquire: func(string) (device.IOSProcessListConn, func(), error) {
				return processList{{Pid: 1, Path: "/sbin/launchd"}, {Pid: 42, Path: path}}, func() {}, nil
			},
			Invalidate: func(string) {},
		}).AppPID(id, bundle)
	}
	acquire(t, h, "agent")
	launchFor(t, h, "agent")
	release(t, h, "agent")
	time.Sleep(200 * time.Millisecond)
	if got := p.sent(); got != 0 {
		t.Fatalf("stops sent = %d to a process that may not be ours", got)
	}
}

type processList []appservice.Process

func (l processList) ListProcesses() ([]appservice.Process, error) { return l, nil }

// Whoever takes the device while the app is opening did not launch it.
func TestUnattendedStop_LeaseTakenDuringTheLaunchDoesNotOwnIt(t *testing.T) {
	h, ad, p := newProcessHandler(t)
	launch := ad.stubAdapter.launchApp
	ad.stubAdapter.launchApp = func(id, bundle string, env map[string]string) error {
		acquire(t, h, "someone")
		return launch(id, bundle, env)
	}
	launchFor(t, h, "")
	release(t, h, "someone")
	time.Sleep(200 * time.Millisecond)
	if got := p.sent(); got != 0 {
		t.Fatalf("stops sent = %d by a lease that did not launch the app", got)
	}
}

// A lease that expired while the daemon was down was never settled: its
// record stays, and the name alone must not hand it to the next lease.
func TestUnattendedStop_UnsettledRecordIsNotInheritedByName(t *testing.T) {
	h, _, p := newProcessHandler(t)
	p.start()
	h.launched.Note("LABSERIAL", appName, launchEntry{LaunchedAt: time.Now().Add(-time.Hour), PID: p.pid, Holder: "agent"})
	acquire(t, h, "agent")
	release(t, h, "agent")
	time.Sleep(200 * time.Millisecond)
	if got := p.sent(); got != 0 {
		t.Fatalf("stops sent = %d by a later lease of the same name", got)
	}
}

// An unconfirmed stop is a failure whatever words it carries.
func TestUnattendedStop_UnconfirmedStopIsNotSuccess(t *testing.T) {
	h, ad, _ := newProcessHandler(t)
	acquire(t, h, "agent")
	launchFor(t, h, "agent")
	ad.stubAdapter.terminateApp = func(string, string) error {
		return fmt.Errorf("%w: adb: daemon not running", device.ErrStillRunning)
	}
	if err := h.stopIdleApp("LABSERIAL", appName); err == nil {
		t.Fatal("agent_idle reported an unconfirmed stop as done")
	}
}

// A locked screen says nothing about a recording or a playback.
func TestUnattendedStop_SoundingAppIsLeftAlone(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*activityAdapter)
	}{
		{"playing", func(a *activityAdapter) { a.sound(appName, device.AudioPlaying) }},
		{"recording", func(a *activityAdapter) { a.sound(appName, device.AudioRecording) }},
		{"cannot say", func(a *activityAdapter) { a.sound(appName, device.AudioUnknown) }},
		{"probe fails", func(a *activityAdapter) { a.audioErr = errors.New("adb went away") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ad, p := newProcessHandler(t)
			acquire(t, h, "agent")
			launchFor(t, h, "agent")
			c.set(ad)
			release(t, h, "agent")
			time.Sleep(200 * time.Millisecond)
			if got := p.sent(); got != 0 {
				t.Fatalf("stops sent = %d", got)
			}
		})
	}
}

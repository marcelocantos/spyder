// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pending

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// harness is a Manager whose device connects when connect is closed.
type harness struct {
	m       *Manager
	connect chan struct{}
	mu      sync.Mutex
	ran     []string
	reports chan Report
	runErr  error
	// blocked is what Ready reports; empty means usable. readyErr
	// makes Ready fail as if the device went away.
	blocked  string
	readyErr error
	readies  int
	// away is what Idle reports; awayWhy is its reason while not away.
	away    bool
	awayWhy string
	idleErr error
}

func newHarness(t *testing.T, path string) *harness {
	t.Helper()
	h := &harness{connect: make(chan struct{}), reports: make(chan Report, 8)}
	m, err := Open(&Args{
		Path: path,
		Wait: func(ctx context.Context, platform, id string) error {
			select {
			case <-h.connect:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Ready: func(ctx context.Context, platform, id string) (bool, string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.readies++
			return h.blocked == "" && h.readyErr == nil, h.blocked, h.readyErr
		},
		Idle: func(ctx context.Context, a Action) (bool, string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.away, h.awayWhy, h.idleErr
		},
		Run: func(ctx context.Context, a Action) (string, error) {
			h.mu.Lock()
			h.ran = append(h.ran, a.ID)
			h.mu.Unlock()
			return "installed", h.runErr
		},
		Report: func(ctx context.Context, r Report) error { h.reports <- r; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	h.m = m
	return h
}

func (h *harness) start(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.m.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func (h *harness) report(t *testing.T) Report {
	t.Helper()
	select {
	case r := <-h.reports:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no report")
		return Report{}
	}
}

var fold = Request{Device: "Fold", DeviceID: "66211FDDJ000ZX", Platform: "android", Script: "emit(1)", T3Thread: "thread-x"}

func TestRunsOnceWhenTheDeviceConnectsAndReports(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.start(t)
	a, err := h.m.Add(fold)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if h.m.List()[0].State != StateWaiting {
		t.Fatalf("state %s before connect", h.m.List()[0].State)
	}
	close(h.connect)
	r := h.report(t)
	if r.Action.ID != a.ID || r.Action.State != StateDone || r.Action.Output != "installed" {
		t.Fatalf("report %+v", r.Action)
	}
	time.Sleep(50 * time.Millisecond)
	got := h.m.List()[0]
	if !got.Reported || got.Attempts != 1 {
		t.Fatalf("after report %+v", got)
	}
	if len(h.ran) != 1 {
		t.Fatalf("ran %d times", len(h.ran))
	}
}

func TestFailureReportsTheError(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.runErr = errors.New("adb: INSTALL_FAILED_INSUFFICIENT_STORAGE")
	close(h.connect)
	h.start(t)
	if _, err := h.m.Add(fold); err != nil {
		t.Fatal(err)
	}
	r := h.report(t)
	if r.Action.State != StateFailed || r.Action.Error != h.runErr.Error() {
		t.Fatalf("report %+v", r.Action)
	}
}

func TestExpiresAndReports(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.start(t)
	req := fold
	req.TTL = time.Second
	if _, err := h.m.Add(req); err != nil {
		t.Fatal(err)
	}
	r := h.report(t)
	if r.Action.State != StateExpired || len(h.ran) != 0 {
		t.Fatalf("report %+v, ran %v", r.Action, h.ran)
	}
}

func TestCancelStopsWaitingWithoutRunning(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.start(t)
	a, _ := h.m.Add(fold)
	if _, err := h.m.Cancel(a.ID); err != nil {
		t.Fatal(err)
	}
	close(h.connect)
	time.Sleep(100 * time.Millisecond)
	if got := h.m.List()[0]; got.State != StateCancelled || len(h.ran) != 0 {
		t.Fatalf("after cancel %+v, ran %v", got, h.ran)
	}
	if _, err := h.m.Cancel(a.ID); err == nil {
		t.Fatal("cancelling twice should fail")
	}
}

func TestSurvivesRestartAndHidesTheWebhook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.json")
	h := newHarness(t, path)
	req := fold
	req.WebhookURL = "https://example.test/hook"
	a, err := h.m.Add(req)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a daemon that stopped mid-run.
	h.m.mu.Lock()
	r := h.m.records[a.ID]
	r.State = StateRunning
	h.m.records[a.ID] = r
	_ = h.m.saveLocked()
	h.m.mu.Unlock()

	h2 := newHarness(t, path)
	got := h2.m.List()
	if len(got) != 1 || got[0].State != StateWaiting || !got[0].HasWebhook {
		t.Fatalf("after restart %+v", got)
	}
	close(h2.connect)
	h2.start(t)
	if rep := h2.report(t); rep.WebhookURL != req.WebhookURL || rep.Action.State != StateDone {
		t.Fatalf("report %+v", rep)
	}
}

func TestAddValidates(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	for name, mutate := range map[string]func(*Request){
		"no report":      func(r *Request) { r.T3Thread = "" },
		"bad platform":   func(r *Request) { r.Platform = "desktop" },
		"plain http":     func(r *Request) { r.WebhookURL = "http://example.test/hook" },
		"ttl too long":   func(r *Request) { r.TTL = MaxTTL + time.Hour },
		"missing device": func(r *Request) { r.DeviceID = "" },
	} {
		req := fold
		mutate(&req)
		if _, err := h.m.Add(req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func init() { readyPoll = 10 * time.Millisecond }

func (h *harness) set(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f()
}

func (h *harness) ranCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.ran)
}

// A connected device locked behind a PIN holds the action, says why,
// and fires it the moment the owner unlocks (🎯T314).
func TestFiresWhenTheDeviceBecomesUsable(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.blocked = "locked behind a PIN, pattern or password"
	close(h.connect)
	h.start(t)
	a, err := h.m.Add(fold)
	if err != nil {
		t.Fatal(err)
	}
	if a.When != WhenUsable {
		t.Fatalf("when = %q, want the usable default", a.When)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, _ := h.m.get(a.ID)
		if got.Blocked == h.blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("blocked = %q, want the lock reason", got.Blocked)
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if n := h.ranCount(); n != 0 {
		t.Fatalf("ran %d times while locked", n)
	}
	h.set(func() { h.blocked = "" })
	r := h.report(t)
	if r.Action.State != StateDone || r.Action.Blocked != "" || h.ranCount() != 1 {
		t.Fatalf("report = %+v, ran %d", r.Action, h.ranCount())
	}
}

// When the readiness probe cannot reach the device, the job waits for
// it to connect again rather than firing or failing.
func TestUnreachableDeviceGoesBackToWaiting(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.readyErr = errors.New("device unauthorized")
	close(h.connect)
	h.start(t)
	if _, err := h.m.Add(fold); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := h.ranCount(); n != 0 {
		t.Fatalf("ran %d times on an unreachable device", n)
	}
	h.set(func() { h.readyErr = nil })
	if r := h.report(t); r.Action.State != StateDone {
		t.Fatalf("state = %s", r.Action.State)
	}
}

func TestExpiryNamesWhatHeldTheAction(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.blocked = "locked behind a passcode"
	close(h.connect)
	h.start(t)
	req := fold
	req.TTL = 1100 * time.Millisecond
	if _, err := h.m.Add(req); err != nil {
		t.Fatal(err)
	}
	r := h.report(t)
	if r.Action.State != StateExpired || !strings.Contains(r.Action.Error, "did not become usable") || !strings.Contains(r.Action.Error, "locked behind a passcode") {
		t.Fatalf("report = %s: %s", r.Action.State, r.Action.Error)
	}
}

// WhenConnected skips the readiness probe; so does an action stored
// before When existed.
func TestConnectedActionsSkipTheReadinessProbe(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.blocked = "locked behind a PIN, pattern or password"
	close(h.connect)
	h.start(t)
	req := fold
	req.When = WhenConnected
	if _, err := h.m.Add(req); err != nil {
		t.Fatal(err)
	}
	if r := h.report(t); r.Action.State != StateDone {
		t.Fatalf("state = %s", r.Action.State)
	}
	if h.readies != 0 {
		t.Fatalf("readiness probed %d times", h.readies)
	}
}

func TestNotifyOnlyActionNeedsNoScript(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	req := fold
	req.Script = ""
	if _, err := h.m.Add(req); err != nil {
		t.Fatalf("notify-only action refused: %v", err)
	}
	req.When = "booted"
	if _, err := h.m.Add(req); err == nil {
		t.Fatal("unknown when accepted")
	}
}

// when=idle waits for the owner to be away, and says why it has not
// fired (🎯T315).
func TestWhenIdleWaitsForTheOwnerToBeAway(t *testing.T) {
	old, oldIdle := readyPoll, idlePoll
	readyPoll, idlePoll = 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { readyPoll, idlePoll = old, oldIdle })
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.awayWhy = "the screen is on and unlocked"
	close(h.connect)
	h.start(t)
	req := fold
	req.When = WhenIdle
	if _, err := h.m.Add(req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	h.mu.Lock()
	ran := len(h.ran)
	h.mu.Unlock()
	got := h.m.List()[0]
	if ran != 0 || got.State != StateWaiting || got.Blocked != "the screen is on and unlocked" {
		t.Fatalf("ran=%d action=%+v", ran, got)
	}
	// The owner locks the screen: it fires once.
	h.mu.Lock()
	h.away, h.awayWhy = true, ""
	h.mu.Unlock()
	if r := h.report(t); r.Action.State != StateDone {
		t.Fatalf("report %+v", r.Action)
	}
	if len(h.ran) != 1 {
		t.Fatalf("ran %d times", len(h.ran))
	}
}

// A when=usable action does not consult Idle at all.
func TestWhenUsableIgnoresIdle(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.awayWhy = "in use"
	close(h.connect)
	h.start(t)
	req := fold
	req.When = WhenUsable
	if _, err := h.m.Add(req); err != nil {
		t.Fatal(err)
	}
	if r := h.report(t); r.Action.State != StateDone {
		t.Fatalf("report %+v", r.Action)
	}
}

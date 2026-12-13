// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pending

import (
	"context"
	"errors"
	"os"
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
	// runFn, when set, answers Run for the nth run (from 0).
	runFn func(n int, a Action) (string, error)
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
			n, fn := len(h.ran), h.runFn
			h.ran = append(h.ran, a.ID)
			h.mu.Unlock()
			if fn != nil {
				return fn(n, a)
			}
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
	req.Replayable = true // the install/launch shorthand may run again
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

// --- the review of 3dfa55f0..71315d9e -------------------------------------

// Finding 11: a script that the daemon's stop cut short is not run again
// from the top. It may already have done part of its work, so the action
// ends as failed, says why, and is reported; it never runs a second time.
func TestInterruptedScriptIsNotReplayedAfterARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.json")
	h := newHarness(t, path)
	req := fold // Script: emit(1), not marked Replayable
	a, err := h.m.Add(req)
	if err != nil {
		t.Fatal(err)
	}
	h.m.mu.Lock()
	r := h.m.records[a.ID]
	r.State, r.Attempts = StateRunning, 1
	h.m.records[a.ID] = r
	_ = h.m.saveLocked()
	h.m.mu.Unlock()

	h2 := newHarness(t, path)
	got := h2.m.List()
	if len(got) != 1 || got[0].State != StateFailed || !strings.Contains(got[0].Error, "was not run again") {
		t.Fatalf("after restart %+v", got)
	}
	close(h2.connect) // the device is right there
	h2.start(t)
	if rep := h2.report(t); rep.Action.State != StateFailed || rep.Action.ID != a.ID {
		t.Fatalf("report %+v", rep.Action)
	}
	time.Sleep(50 * time.Millisecond)
	if n := h2.ranCount(); n != 0 {
		t.Fatalf("the interrupted script ran again (%d times)", n)
	}
	// And the failure is on disk, so a second restart does not report it again.
	h3 := newHarness(t, path)
	if got := h3.m.List(); got[0].State != StateFailed || !got[0].Reported {
		t.Fatalf("after a second restart %+v", got)
	}
}

// Finding 11: the deadline covers the wait for the device's reservation.
// Run says the action expired there, and it ends as expired, not failed.
func TestExpiryDuringTheReservationWaitIsAnExpiry(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.runFn = func(int, Action) (string, error) {
		return "", &Expired{Reason: "the device stayed leased: held by office"}
	}
	close(h.connect)
	h.start(t)
	if _, err := h.m.Add(fold); err != nil {
		t.Fatal(err)
	}
	rep := h.report(t)
	if rep.Action.State != StateExpired || !strings.Contains(rep.Action.Error, "held by office") {
		t.Fatalf("report %+v", rep.Action)
	}
}

// Finding 3: Run found, under the device's gate and before changing
// anything, that the owner had come back. The action goes back to waiting
// and fires when they are away again; it is not a failure.
func TestOwnerReturningBeforeTheFirstChangeSendsTheActionBackToWaiting(t *testing.T) {
	old, oldIdle := readyPoll, idlePoll
	readyPoll, idlePoll = 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { readyPoll, idlePoll = old, oldIdle })
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.away = true
	seenWaiting := make(chan Action, 1)
	h.runFn = func(n int, a Action) (string, error) {
		if n == 0 {
			return "", &NotYet{Reason: "the screen is on and unlocked (last touch 1s ago)"}
		}
		return "installed", nil
	}
	close(h.connect)
	h.start(t)
	req := fold
	req.When = WhenIdle
	a, err := h.m.Add(req)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			if cur, ok := h.m.get(a.ID); ok && cur.State == StateWaiting && cur.Blocked != "" {
				seenWaiting <- cur.Action
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	rep := h.report(t)
	if rep.Action.State != StateDone || rep.Action.Attempts != 2 {
		t.Fatalf("report %+v", rep.Action)
	}
	if n := h.ranCount(); n != 2 {
		t.Fatalf("ran %d times, want the deferred try and the real one", n)
	}
	select {
	case w := <-seenWaiting:
		if !strings.Contains(w.Blocked, "last touch") {
			t.Fatalf("blocked = %q", w.Blocked)
		}
	default:
	}
}

// Finding 7: when=idle on iOS could never fire, so it is refused.
func TestIdleOnIOSIsRefused(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	req := Request{Device: "Pippa", DeviceID: "00008103-000D39301A6A201E", Platform: "ios", When: WhenIdle, Script: "emit(1)", T3Thread: "t"}
	if _, err := h.m.Add(req); err == nil || !strings.Contains(err.Error(), "iOS") || !strings.Contains(err.Error(), "when=usable") {
		t.Fatalf("idle on iOS: %v", err)
	}
	req.When = WhenUsable
	if _, err := h.m.Add(req); err != nil {
		t.Fatalf("usable on iOS: %v", err)
	}
}

// Finding 9: an action exists only once it is saved, and a cancel that
// cannot be saved says so instead of quietly resurrecting after a restart.
func TestAddAndCancelDoNotHideAFailedSave(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	h := newHarness(t, filepath.Join(dir, "pending.json"))
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.Add(fold); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("Add with an unwritable store: %v", err)
	}
	if got := h.m.List(); len(got) != 0 {
		t.Fatalf("an action that could not be saved is live: %+v", got)
	}
	_ = os.Chmod(dir, 0o700)
	a, err := h.m.Add(fold)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(dir, 0o500)
	got, err := h.m.Cancel(a.ID)
	if err == nil || !strings.Contains(err.Error(), "saving the cancellation failed") {
		t.Fatalf("Cancel with an unwritable store: %v", err)
	}
	if got.State != StateCancelled {
		t.Fatalf("the action was left running: %+v", got)
	}
}

// --- round 2: the review of 71315d9e..3b23d6bc ------------------------------

// P1.7. An action does not run until the file says it is running: run on
// an unsaved "running", it would be found "waiting" after a restart and
// run again from the top.
func TestActionDoesNotRunUntilItsRunningStateIsSaved(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	h := newHarness(t, filepath.Join(dir, "pending.json"))
	a, err := h.m.Add(fold)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	close(h.connect)
	h.start(t)
	time.Sleep(300 * time.Millisecond)
	if n := h.ranCount(); n != 0 {
		t.Fatalf("ran %d time(s) although its running state could not be saved", n)
	}
	if cur, _ := h.m.get(a.ID); cur.State != StateWaiting {
		t.Fatalf("state = %s, want it still waiting", cur.State)
	}
	// The store can be written again: it runs, once.
	_ = os.Chmod(dir, 0o700)
	if rep := h.report(t); rep.Action.State != StateDone {
		t.Fatalf("report %+v", rep.Action)
	}
	if n := h.ranCount(); n != 1 {
		t.Fatalf("ran %d times", n)
	}
}

// P1.7. Mark records a step durably, only for a running action, and
// fails when it cannot, so a step marked before it is taken is not taken.
func TestMarkRecordsAStepDurablyOrFails(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	path := filepath.Join(dir, "pending.json")
	h := newHarness(t, path)
	marked := make(chan error, 2)
	h.runFn = func(_ int, a Action) (string, error) {
		marked <- h.m.Mark(a.ID, "launch")
		_ = os.Chmod(dir, 0o500)
		marked <- h.m.Mark(a.ID, "install")
		_ = os.Chmod(dir, 0o700)
		return "ok", nil
	}
	req := fold
	req.Replayable = true
	a, err := h.m.Add(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.Mark(a.ID, "launch"); err == nil {
		t.Fatal("marked a step of an action that is not running")
	}
	close(h.connect)
	h.start(t)
	if err := <-marked; err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := <-marked; err == nil {
		t.Fatal("Mark reported success although the store could not be written")
	}
	h.report(t)
	got := newHarness(t, path).m.List()[0]
	if len(got.Steps) != 1 || got.Steps[0] != "launch" {
		t.Fatalf("steps on disk = %v, want only the one that was saved", got.Steps)
	}
}

// P1.7. An action that becomes ready only as its deadline passes expires
// instead of running.
func TestActionReadyAtItsDeadlineExpires(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.m.args.Wait = func(ctx context.Context, _, _ string) error {
		// The device turns up at the very end of the wait.
		<-ctx.Done()
		return nil
	}
	req := fold
	req.When, req.TTL = WhenConnected, time.Second
	if _, err := h.m.Add(req); err != nil {
		t.Fatal(err)
	}
	h.start(t)
	if rep := h.report(t); rep.Action.State != StateExpired {
		t.Fatalf("report %+v", rep.Action)
	}
	if n := h.ranCount(); n != 0 {
		t.Fatalf("an expired action ran %d time(s)", n)
	}
}

// --- round 3: the review of 3b23d6bc..6015bd37 ------------------------------

// 5. A cancel that could not be saved can be made to stick by cancelling
// again, and once it has, a restart does not run the action.
func TestFailedCancelCanBeRepeatedAndThenSurvivesARestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	path := filepath.Join(dir, "pending.json")
	h := newHarness(t, path)
	a, err := h.m.Add(fold)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.Cancel(a.ID); err == nil {
		t.Fatal("a cancel that could not be saved reported success")
	}
	// The file still says waiting: a restart now would run it.
	if got := newHarness(t, path).m.List()[0]; got.State != StateWaiting {
		t.Fatalf("on disk after the failed cancel: %s", got.State)
	}
	// Still unwritable: the repeat says so, and says to try again.
	if _, err := h.m.Cancel(a.ID); err == nil || !strings.Contains(err.Error(), "Cancel it again") {
		t.Fatalf("repeat with the store still unwritable: %v", err)
	}
	_ = os.Chmod(dir, 0o700)
	got, err := h.m.Cancel(a.ID)
	if err != nil || got.State != StateCancelled {
		t.Fatalf("the repeated cancel was rejected: %+v %v", got, err)
	}
	// Saved now: a third cancel is the ordinary "already cancelled".
	if _, err := h.m.Cancel(a.ID); err == nil || !strings.Contains(err.Error(), "already cancelled") {
		t.Fatalf("a cancel of a saved cancellation: %v", err)
	}
	// The daemon restarts with the device right there: nothing runs.
	h2 := newHarness(t, path)
	if got := h2.m.List()[0]; got.State != StateCancelled {
		t.Fatalf("after the restart: %s", got.State)
	}
	close(h2.connect)
	h2.start(t)
	time.Sleep(150 * time.Millisecond)
	if n := h2.ranCount(); n != 0 {
		t.Fatalf("a cancelled action ran %d time(s) after the restart", n)
	}
}

func TestSecureLockAllowsOnlyIdleInstall(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "pending.json"))
	h.blocked = "secure lock"
	h.away = true
	h.m.args.Reachable = func(context.Context, string, string) (bool, string, error) { return true, "", nil }
	close(h.connect)
	h.start(t)
	req := fold
	req.When = WhenIdle
	req.Params = map[string]string{"install": "/demo.apk"}
	if _, err := h.m.Add(req); err != nil {
		t.Fatal(err)
	}
	if r := h.report(t); r.Action.State != StateDone {
		t.Fatal(r.Action)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.readies != 0 || len(h.ran) != 1 {
		t.Fatalf("unlock probes %d, runs %d", h.readies, len(h.ran))
	}
}

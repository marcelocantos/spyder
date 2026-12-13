// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package standing

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	t0   = time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	fold = DeviceRef{Alias: "Fold", Platform: "android", ID: "FOLD"}
	pip  = DeviceRef{Alias: "Pippa", Platform: "ios", ID: "PIPPA"}
	lab  = DeviceRef{Alias: "Lab phone", Platform: "android", ID: "LAB"}
)

func TestDecide(t *testing.T) {
	build := Build{VersionCode: "1", BuiltAt: t0}
	older := t0.Add(-time.Hour)
	newer := t0.Add(time.Hour)
	for _, c := range []struct {
		name string
		b    Build
		inst Installed
		last *Ledger
		want bool
	}{
		{"not installed", build, Installed{}, nil, true},
		{"android: built after the device installed", build, Installed{Present: true, VersionCode: "1", UpdatedAt: older}, nil, true},
		{"android: device installed after the build", build, Installed{Present: true, VersionCode: "1", UpdatedAt: newer}, nil, false},
		{"versionCode lower never downgrades", Build{VersionCode: "3", BuiltAt: newer}, Installed{Present: true, VersionCode: "7", UpdatedAt: older}, nil, false},
		{"versionCode higher installs despite an older mtime", Build{VersionCode: "9", BuiltAt: older}, Installed{Present: true, VersionCode: "7", UpdatedAt: newer}, nil, true},
		{"ios: no record installs once", build, Installed{Present: true, VersionCode: "1"}, nil, true},
		{"ios: newer than the ledger", build, Installed{Present: true}, &Ledger{BuiltAt: older}, true},
		{"ios: same age as the ledger", build, Installed{Present: true}, &Ledger{BuiltAt: t0}, false},
		{"ios: older than the ledger never downgrades", build, Installed{Present: true}, &Ledger{BuiltAt: newer}, false},
	} {
		got, why := Decide(c.b, c.inst, c.last)
		if got != c.want {
			t.Errorf("%s: install=%v (%s), want %v", c.name, got, why, c.want)
		}
	}
}

// world is a fake fleet: which devices are usable, what each holds, and
// what the latest build is.
type world struct {
	mu        sync.Mutex
	usable    map[string]bool
	connected map[string]bool
	installed map[string]Installed
	ledger    map[string]Ledger
	build     Build
	busy      string
	installs  []string // device ids, one per install
	failNext  bool
	inUse     string // why the owner is not away; "" when away
	reports   []Report
	probes    map[string]int
}

func newWorld() *world {
	return &world{
		usable: map[string]bool{}, connected: map[string]bool{}, installed: map[string]Installed{}, ledger: map[string]Ledger{},
		probes: map[string]int{},
		build:  Build{Path: "/b/app-1.apk", BundleID: "com.example.app", VersionCode: "1", BuiltAt: t0, Fingerprint: "fp1"},
	}
}

func (w *world) args(path string) *Args {
	return &Args{
		Path: path, Interval: 10 * time.Millisecond,
		Wait: func(ctx context.Context, _, id string) error {
			for {
				w.mu.Lock()
				ok := w.connected[id]
				w.mu.Unlock()
				if ok {
					return nil
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * time.Millisecond):
				}
			}
		},
		Ready: func(_ context.Context, _, id string) (bool, string, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if !w.connected[id] {
				return false, "", errors.New("gone")
			}
			if !w.usable[id] {
				return false, "locked behind a PIN", nil
			}
			return true, "", nil
		},
		Resolve: func(context.Context, Order) (Build, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.build, nil
		},
		Probe: func(_ context.Context, d DeviceRef, _ string) (Installed, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.probes[d.ID]++
			return w.installed[d.ID], nil
		},
		Last: func(d DeviceRef, _ string) (Ledger, bool) {
			w.mu.Lock()
			defer w.mu.Unlock()
			l, ok := w.ledger[d.ID]
			return l, ok
		},
		Busy: func(DeviceRef, string) string {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.busy
		},
		Idle: func(context.Context, DeviceRef, string) (bool, string, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.inUse == "", w.inUse, nil
		},
		Install: func(_ context.Context, _ Order, d DeviceRef, b Build) (string, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.failNext {
				w.failNext = false
				return "", errors.New("adb: INSTALL_FAILED_UPDATE_INCOMPATIBLE")
			}
			w.installs = append(w.installs, d.ID)
			w.installed[d.ID] = Installed{Present: true, VersionCode: b.VersionCode, UpdatedAt: time.Now()}
			w.ledger[d.ID] = Ledger{Fingerprint: b.Fingerprint, BuiltAt: b.BuiltAt}
			return "installed " + b.Path, nil
		},
		Report: func(_ context.Context, r Report) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.reports = append(w.reports, r)
			return nil
		},
	}
}

func (w *world) set(f func()) { w.mu.Lock(); f(); w.mu.Unlock() }

func (w *world) count() int { w.mu.Lock(); defer w.mu.Unlock(); return len(w.installs) }

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func start(t *testing.T, w *world) (*Manager, context.CancelFunc) {
	t.Helper()
	m, err := Open(w.args(filepath.Join(t.TempDir(), "orders.json")))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return m, cancel
}

func order(devs ...DeviceRef) Request {
	return Request{BundleID: "com.example.app", Devices: devs, Source: Source{Glob: "/b/app-*.apk"}, Launch: true, T3Thread: "thread-1"}
}

func TestInstallsOnceThenNothingOnReconnect(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
	m, _ := start(t, w)
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "first install", func() bool { return w.count() == 1 })

	// Unplug and plug in again: nothing more happens.
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = false, false })
	time.Sleep(60 * time.Millisecond)
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
	time.Sleep(150 * time.Millisecond)
	if n := w.count(); n != 1 {
		t.Fatalf("installs after reconnect = %d, want 1", n)
	}
	st := m.List()[0].Status["Fold"]
	if st.State != StateUpToDate || st.Installs != 1 || st.InstalledAt == nil {
		t.Fatalf("status = %+v", st)
	}
	if len(w.reports) != 1 || w.reports[0].State != StateInstalled {
		t.Fatalf("reports = %+v", w.reports)
	}

	// A new build while the device stays usable installs once more.
	w.set(func() {
		w.build = Build{Path: "/b/app-2.apk", BundleID: "com.example.app", VersionCode: "1", BuiltAt: t0.Add(time.Hour), Fingerprint: "fp2"}
	})
	eventually(t, "second install", func() bool { return w.count() == 2 })
	time.Sleep(100 * time.Millisecond)
	if n := w.count(); n != 2 {
		t.Fatalf("installs = %d, want 2", n)
	}
}

func TestWaitsForUsable(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"] = true })
	m, _ := start(t, w)
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if w.count() != 0 {
		t.Fatal("installed on a locked device")
	}
	if st := m.List()[0].Status["Fold"]; st.State != StateBlocked || !strings.Contains(st.Detail, "PIN") {
		t.Fatalf("status = %+v", st)
	}
}

func TestOnlyListedDevices(t *testing.T) {
	w := newWorld()
	w.set(func() {
		for _, id := range []string{"FOLD", "LAB"} {
			w.connected[id], w.usable[id] = true, true
		}
	})
	m, _ := start(t, w)
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "install on the Fold", func() bool { return w.count() == 1 })
	time.Sleep(100 * time.Millisecond)
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range w.installs {
		if id != "FOLD" {
			t.Fatalf("install on unlisted device %s", id)
		}
	}
	if w.probes["LAB"] != 0 {
		t.Fatal("an unlisted device was probed")
	}
}

func TestNoPlatformOrEmptyTargeting(t *testing.T) {
	m, err := Open(newWorld().args(filepath.Join(t.TempDir(), "o.json")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(order()); err == nil || !strings.Contains(err.Error(), "explicitly") {
		t.Fatalf("an order with no devices must be refused, got %v", err)
	}
	r := order(fold)
	r.Source = Source{}
	if _, err := m.Add(r); err == nil {
		t.Fatal("an order with no source must be refused")
	}
	r = order(fold)
	r.T3Thread = ""
	if _, err := m.Add(r); err == nil {
		t.Fatal("an order that reports nowhere must be refused")
	}
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(order(fold, pip)); err == nil || !strings.Contains(err.Error(), "one platform") {
		t.Fatalf("a mixed-platform order must be refused, got %v", err)
	}
	if _, err := m.Add(order(lab, fold)); err == nil || !strings.Contains(err.Error(), "already has order") {
		t.Fatalf("a second order for the same app on the same device must be refused, got %v", err)
	}
}

func TestFailureIsReportedAndRetriedOnNextConnectOnly(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"], w.failNext = true, true, true })
	m, _ := start(t, w)
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "failure report", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.reports) == 1 })
	// The device stays usable: no retry loop, however many checks pass.
	time.Sleep(200 * time.Millisecond)
	w.mu.Lock()
	if len(w.reports) != 1 || w.reports[0].State != StateFailed || !strings.Contains(w.reports[0].Error, "INSTALL_FAILED") {
		t.Fatalf("reports = %+v", w.reports)
	}
	w.mu.Unlock()
	if w.count() != 0 {
		t.Fatal("retried within the same connection")
	}
	st := m.List()[0].Status["Fold"]
	if st.State != StateFailed || st.Error == "" || !st.Reported {
		t.Fatalf("failure not visible: %+v", st)
	}

	// Unplug, wait out the retry gap, plug in: it tries again and succeeds.
	oldGap := retryGap
	retryGap = 20 * time.Millisecond
	defer func() { retryGap = oldGap }()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = false, false })
	time.Sleep(60 * time.Millisecond)
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
	eventually(t, "retry on reconnect", func() bool { return w.count() == 1 })
}

func TestDefersToPendingAction(t *testing.T) {
	w := newWorld()
	w.set(func() {
		w.connected["PIPPA"], w.usable["PIPPA"], w.busy = true, true, "pending action pa-x installs it"
	})
	m, _ := start(t, w)
	if _, err := m.Add(order(pip)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if w.count() != 0 {
		t.Fatal("installed while a pending action was about to")
	}
	if st := m.List()[0].Status["Pippa"]; st.State != StateDeferred {
		t.Fatalf("status = %+v", st)
	}
	// The pending action installs the build and the ledger records it:
	// the order then has nothing to do.
	w.set(func() {
		w.busy = ""
		w.ledger["PIPPA"] = Ledger{Fingerprint: "fp1", BuiltAt: t0}
	})
	eventually(t, "up to date", func() bool { return m.List()[0].Status["Pippa"].State == StateUpToDate })
	if w.count() != 0 {
		t.Fatal("order reinstalled what the pending action installed")
	}
}

func TestPersistence(t *testing.T) {
	w := newWorld()
	path := filepath.Join(t.TempDir(), "orders.json")
	m, err := Open(w.args(path))
	if err != nil {
		t.Fatal(err)
	}
	r := order(fold, lab)
	r.WebhookURL = "https://example.com/hook"
	o, err := m.Add(r)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := Open(w.args(path))
	if err != nil {
		t.Fatal(err)
	}
	got := m2.List()
	if len(got) != 1 || got[0].ID != o.ID || len(got[0].Devices) != 2 || !got[0].HasWebhook {
		t.Fatalf("reloaded = %+v", got)
	}
	if _, err := m2.Remove(o.ID); err != nil {
		t.Fatal(err)
	}
	m3, _ := Open(w.args(path))
	if len(m3.List()) != 0 {
		t.Fatal("removed order came back")
	}
}

func TestInstallWaitsUntilTheOwnerIsAway(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"], w.inUse = true, true, "the screen is on and unlocked" })
	m, _ := start(t, w)
	if _, err := m.Add(order(fold)); err != nil { // idle is the default
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if w.count() != 0 {
		t.Fatal("installed under the owner's hands")
	}
	st := m.List()[0].Status["Fold"]
	if st.State != StateDeferred || !strings.Contains(st.Detail, "screen is on") {
		t.Fatalf("status = %+v", st)
	}
	if len(w.reports) != 0 {
		t.Fatal("a deferred install was reported")
	}
	w.set(func() { w.inUse = "" }) // the screen locks
	eventually(t, "install once the owner is away", func() bool { return w.count() == 1 })
}

func TestWhenUsableInstallsUnderTheOwnersHands(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"], w.inUse = true, true, "in use" })
	m, _ := start(t, w)
	r := order(fold)
	r.When = WhenUsable
	if _, err := m.Add(r); err != nil {
		t.Fatal(err)
	}
	eventually(t, "install", func() bool { return w.count() == 1 })
}

// A deferred order must keep being checked, and say so: checked_at is how
// anyone sees an order that has stopped being re-evaluated.
func TestDeferredOrderIsRecheckedAndSaysWhen(t *testing.T) {
	w := newWorld()
	w.set(func() {
		w.connected["FOLD"], w.usable["FOLD"], w.inUse = true, true, "com.example.app is open on the screen"
	})
	m, _ := start(t, w)
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	checked := func() time.Time {
		if st := m.List()[0].Status["Fold"]; st.State == StateDeferred && st.CheckedAt != nil {
			return *st.CheckedAt
		}
		return time.Time{}
	}
	var first time.Time
	eventually(t, "a first deferred check", func() bool { first = checked(); return !first.IsZero() })
	eventually(t, "checked_at to advance with nothing else changing", func() bool { return checked().After(first) })
	if w.count() != 0 {
		t.Fatal("installed under the owner's hands")
	}
	// The owner switches away: no event reaches the manager, only the
	// poll, and the install follows.
	w.set(func() { w.inUse = "" })
	eventually(t, "install after the owner leaves, with no other trigger", func() bool { return w.count() == 1 })
}

// A lease ending, or any other event the daemon knows of, makes the
// manager check at once instead of at the end of its interval.
func TestRecheckWakesADeferredOrderAtOnce(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"], w.inUse = true, true, "leased by someone" })
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	args.Interval = time.Hour
	m, err := Open(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "deferral", func() bool { return m.List()[0].Status["Fold"].State == StateDeferred })
	w.set(func() { w.inUse = "" })
	m.Recheck()
	eventually(t, "install after a recheck, an hour before the next poll", func() bool { return w.count() == 1 })
}

func TestStatusFailureStillAdvancesCheckedAt(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"], w.failNext = true, true, true })
	m, _ := start(t, w)
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "failure", func() bool { return m.List()[0].Status["Fold"].State == StateFailed })
	at := *m.List()[0].Status["Fold"].CheckedAt
	eventually(t, "checked_at to advance while the failure stands", func() bool {
		st := m.List()[0].Status["Fold"]
		return st.State == StateFailed && st.CheckedAt.After(at)
	})
}

func TestWarnAndRelaunchAreValidatedAndPersisted(t *testing.T) {
	w := newWorld()
	m, _ := start(t, w)
	r := order(fold)
	r.Warn = &Warn{Action: "not an action"}
	if _, err := m.Add(r); err == nil {
		t.Fatal("accepted a malformed warn action")
	}
	r.Warn = &Warn{Action: "com.example.app.ACTION_UPDATE_IMMINENT", Seconds: 60}
	if _, err := m.Add(r); err == nil {
		t.Fatal("accepted a warn wait of a minute")
	}
	r.Warn = &Warn{Action: "com.example.app.ACTION_UPDATE_IMMINENT"}
	r.Relaunch, r.When = true, WhenUsable
	o, err := m.Add(r)
	if err != nil {
		t.Fatal(err)
	}
	if o.Warn == nil || o.Warn.Seconds != DefaultWarnSeconds || !o.Relaunch {
		t.Fatalf("order = %+v", o)
	}
	m2, err := Open(w.args(m.args.Path))
	if err != nil {
		t.Fatal(err)
	}
	if got := m2.List()[0]; got.Warn == nil || got.Warn.Action != r.Warn.Action || !got.Relaunch {
		t.Fatalf("reloaded order = %+v", got)
	}
}

// One order per app per platform (🎯T315): an app is not carried to a new
// device of a platform that already has an order for it, but the Fold's and
// Pippa's orders for the same app coexist.
func TestOneOrderPerAppPerPlatform(t *testing.T) {
	m, err := Open(newWorld().args(filepath.Join(t.TempDir(), "o.json")))
	if err != nil {
		t.Fatal(err)
	}
	o, err := m.Add(order(fold))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(order(lab)); err == nil || !strings.Contains(err.Error(), "one order per platform") {
		t.Fatalf("a second Android order carried the app to another device: %v", err)
	}
	if _, err := m.Add(order(fold, lab)); err == nil {
		t.Fatal("an order widened the device set")
	}
	// The iOS order for the same app is a different platform's order.
	if _, err := m.Add(order(pip)); err != nil {
		t.Fatalf("the iOS order could not coexist: %v", err)
	}
	// Removing the Android order is the deliberate way to change its set.
	if _, err := m.Remove(o.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(order(lab)); err != nil {
		t.Fatal(err)
	}
}

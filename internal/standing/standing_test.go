// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package standing

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
	build := Build{VersionCode: "1", BuiltAt: t0, Fingerprint: "fp"}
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
		{"ios: same version, no record installs once", build, Installed{Present: true, VersionCode: "1"}, nil, true},
		{"ios: same version, newer than the ledger", build, Installed{Present: true, VersionCode: "1"}, &Ledger{Fingerprint: "old", BuiltAt: older}, true},
		{"ios: same version, same age as the ledger", build, Installed{Present: true, VersionCode: "1"}, &Ledger{Fingerprint: "old", BuiltAt: t0}, false},
		{"ios: same version, older than the ledger", build, Installed{Present: true, VersionCode: "1"}, &Ledger{Fingerprint: "old", BuiltAt: newer}, false},
		// Finding 5: iOS reports CFBundleVersion, so an order with no
		// record of its own cannot replace a newer build with an older one.
		{"ios: no record, device holds a higher version", Build{VersionCode: "41", BuiltAt: newer}, Installed{Present: true, VersionCode: "42"}, nil, false},
		{"ios: no record, dotted version lower", Build{VersionCode: "1.4.9", BuiltAt: newer}, Installed{Present: true, VersionCode: "1.10.0"}, nil, false},
		{"ios: no record, dotted version higher", Build{VersionCode: "1.10.0", BuiltAt: older}, Installed{Present: true, VersionCode: "1.4.9"}, nil, true},
		{"the same non-numeric version on both sides is the same version", Build{VersionCode: "2026.12-dev", BuiltAt: t0}, Installed{Present: true, VersionCode: "2026.12-dev"}, nil, true},
		{"the ledger names this build", build, Installed{Present: true, VersionCode: "1"}, &Ledger{Fingerprint: "fp", BuiltAt: t0}, false},
		{"android: the ledger names this build although the device's clock runs behind the host's", build, Installed{Present: true, VersionCode: "1", UpdatedAt: older}, &Ledger{Fingerprint: "fp", BuiltAt: t0}, false},
		{"the ledger names this build but the app is gone", build, Installed{}, &Ledger{Fingerprint: "fp", BuiltAt: t0}, true},
		{"the last install of this build left its expansion files off", build, Installed{Present: true, VersionCode: "1", UpdatedAt: newer}, &Ledger{Fingerprint: "fp", BuiltAt: t0, Incomplete: true}, true},
		// Round 2, P1.9: the downgrade rule has no exceptions.
		{"an incomplete v7 is not preferred over an installed v8", Build{VersionCode: "7", BuiltAt: newer, Fingerprint: "fp7"}, Installed{Present: true, VersionCode: "8", UpdatedAt: older}, &Ledger{Fingerprint: "fp7", BuiltAt: newer, Incomplete: true}, false},
		{"ios: an unreadable device version is not settled by build times", Build{VersionCode: "7", BuiltAt: newer}, Installed{Present: true, VersionCode: "7b3"}, &Ledger{Fingerprint: "old", BuiltAt: older}, false},
		{"ios: a missing device version is not settled by build times", Build{VersionCode: "7", BuiltAt: newer}, Installed{Present: true}, &Ledger{Fingerprint: "old", BuiltAt: older}, false},
		{"ios: a missing build version is not settled by build times", Build{BuiltAt: newer}, Installed{Present: true, VersionCode: "7"}, &Ledger{Fingerprint: "old", BuiltAt: older}, false},
		{"android: an unreadable version is not settled by the device's install time", Build{VersionCode: "x", BuiltAt: newer}, Installed{Present: true, VersionCode: "7", UpdatedAt: older}, nil, false},
		{"no record and nothing to compare", Build{BuiltAt: newer}, Installed{Present: true}, nil, false},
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
	sounding  string // an owner app recording or playing; "" when none
	reports   []Report
	probes    map[string]int
	readies   map[string]int    // how often each device was asked whether it is ready
	link      map[string]string // the attachment each device is on, "" when unknown
	// atGate runs inside Install, where the real one holds the device's
	// gate, before it asks Confirm: what changed while the install waited.
	atGate func()
	// refused collects what Confirm answered when it was not "go ahead".
	refused []error
}

func newWorld() *world {
	return &world{
		usable: map[string]bool{}, connected: map[string]bool{}, installed: map[string]Installed{}, ledger: map[string]Ledger{},
		probes: map[string]int{}, readies: map[string]int{}, link: map[string]string{},
		build: Build{Path: "/b/app-1.apk", BundleID: "com.example.app", VersionCode: "1", BuiltAt: t0, Fingerprint: "fp1"},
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
			w.readies[id]++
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
		Sounding: func(context.Context, DeviceRef, string) string {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.sounding
		},
		Install: func(ctx context.Context, _ Order, d DeviceRef, b Build, confirm Confirm) (string, error) {
			w.mu.Lock()
			atGate := w.atGate
			w.mu.Unlock()
			if atGate != nil {
				atGate()
			}
			if err := confirm(ctx); err != nil {
				w.mu.Lock()
				w.refused = append(w.refused, err)
				w.mu.Unlock()
				return "", err
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.failNext {
				w.failNext = false
				return "", errors.New("adb: INSTALL_FAILED_UPDATE_INCOMPATIBLE")
			}
			w.installs = append(w.installs, d.ID)
			// The device's install time comes from the build's own clock, never
			// the wall clock: a fixed BuiltAt compared with time.Now() turns into
			// a time bomb once the wall clock passes it (it did, 2026-12-13 09:00Z).
			w.installed[d.ID] = Installed{Present: true, VersionCode: b.VersionCode, UpdatedAt: b.BuiltAt.Add(time.Minute)}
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

// A success nobody is told of is sent once, not retried, and is not listed as
// reported or as a report that failed.
func TestAReportToNobodyIsNotRetriedOrCalledReported(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	tries := 0
	args.Report = func(context.Context, Report) error { tries++; return ErrNobodyTold }
	m, err := Open(args)
	if err != nil {
		t.Fatal(err)
	}
	o, err := m.Add(order(fold))
	if err != nil {
		t.Fatal(err)
	}
	m.deliver(context.Background(), o.ID, fold, Report{Order: o, Device: fold, State: StateInstalled})
	if st := m.List()[0].Status["Fold"]; tries != 1 || st.Reported || st.ReportError != "" {
		t.Fatalf("%d tries, status %+v", tries, st)
	}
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
	r := order(pip)
	r.When = WhenUsable
	if _, err := m.Add(r); err != nil {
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
		w.installed["PIPPA"] = Installed{Present: true, VersionCode: "1"}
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

// An owner app recording (a dictation, screen off) or playing (a reply
// being heard) holds every install, when=usable included, and the install
// goes ahead once it stops (an install killed a dictation, 2026-12-13).
func TestNoInstallWhileAnOwnerAppIsRecording(t *testing.T) {
	for _, when := range []string{WhenIdle, WhenUsable} {
		t.Run(when, func(t *testing.T) {
			w := newWorld()
			// The screen is off: by the screen alone the owner is away.
			w.set(func() {
				w.connected["FOLD"], w.usable["FOLD"] = true, true
				w.sounding = "com.canticode.jevons is recording audio"
			})
			m, _ := start(t, w)
			r := order(fold)
			r.When = when
			if _, err := m.Add(r); err != nil {
				t.Fatal(err)
			}
			time.Sleep(120 * time.Millisecond)
			if w.count() != 0 {
				t.Fatal("installed over a dictation")
			}
			if st := m.List()[0].Status["Fold"]; st.State != StateDeferred || !strings.Contains(st.Detail, "recording") {
				t.Fatalf("status = %+v", st)
			}
			w.set(func() { w.sounding = "" }) // the dictation ends
			eventually(t, "install once it stops", func() bool { return w.count() == 1 })
		})
	}
}

// A session that never ends (an app stuck recording) would hold every
// update back in silence. After StarveAfter of deferrals the order says
// so, once, and still installs nothing; a new run of deferrals, after the
// install goes ahead, is reported afresh.
func TestALongDeferralIsReportedOnceAndOverridesNothing(t *testing.T) {
	w := newWorld()
	w.set(func() {
		w.connected["FOLD"], w.usable["FOLD"] = true, true
		w.sounding = "com.canticode.jevons is recording audio"
	})
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	args.StarveAfter = 150 * time.Millisecond
	m, err := Open(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	r := order(fold)
	r.When = WhenUsable
	if _, err := m.Add(r); err != nil {
		t.Fatal(err)
	}
	starved := func() []Report {
		w.mu.Lock()
		defer w.mu.Unlock()
		var out []Report
		for _, r := range w.reports {
			if r.State == ReportStarved {
				out = append(out, r)
			}
		}
		return out
	}
	eventually(t, "the report of the long deferral", func() bool { return len(starved()) == 1 })
	time.Sleep(300 * time.Millisecond) // more checks, still deferred
	if n := len(starved()); n != 1 || w.count() != 0 {
		t.Fatalf("starved reports = %d, installs = %d; want 1 and 0", n, w.count())
	}
	rep := starved()[0]
	if !strings.Contains(rep.Error, "recording") || rep.DeferredSince.IsZero() {
		t.Fatalf("report = %+v", rep)
	}
	st := m.List()[0].Status["Fold"]
	if st.State != StateDeferred || st.DeferredSince == nil || !st.StarveReported {
		t.Fatalf("status = %+v", st)
	}
	// The session ends: the build goes on, and the run of deferrals is over.
	w.set(func() { w.sounding = "" })
	eventually(t, "the install", func() bool { return w.count() == 1 })
	if st := m.List()[0].Status["Fold"]; st.DeferredSince != nil || st.StarveReported {
		t.Fatalf("the run of deferrals outlived the install: %+v", st)
	}
	// A newer build, held back again: a new run, reported again.
	w.set(func() {
		w.sounding = "com.canticode.jevons is playing audio"
		w.build = Build{Path: "/b/app-2.apk", BundleID: "com.example.app", VersionCode: "1", BuiltAt: t0.Add(time.Hour), Fingerprint: "fp2"}
	})
	eventually(t, "the second report", func() bool { return len(starved()) == 2 })
	if w.count() != 1 {
		t.Fatal("installed over the second session")
	}
}

// The audio check is asked last, after the owner-away check, so nothing
// slow comes between it and the install it permits.
func TestTheAudioCheckIsAskedLast(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
	var mu sync.Mutex
	var asked []string
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	idle, sounding := args.Idle, args.Sounding
	args.Idle = func(ctx context.Context, d DeviceRef, b string) (bool, string, error) {
		mu.Lock()
		asked = append(asked, "idle")
		mu.Unlock()
		return idle(ctx, d, b)
	}
	args.Sounding = func(ctx context.Context, d DeviceRef, b string) string {
		mu.Lock()
		asked = append(asked, "sounding")
		mu.Unlock()
		return sounding(ctx, d, b)
	}
	m, err := Open(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "install", func() bool { return w.count() == 1 })
	mu.Lock()
	defer mu.Unlock()
	// The check, then the install's own Confirm: each ends with sounding.
	if len(asked) < 4 || asked[0] != "idle" || asked[1] != "sounding" || asked[2] != "idle" || asked[3] != "sounding" {
		t.Fatalf("asked %v", asked)
	}
}

// 🎯T1541: the app's own updater installed the build between the order's
// probe and its install. The app says so (the Sounding answer); the order
// waits, and once the build is on the device it is up to date and never
// replaces the app a second time.
func TestAnOrderLeavesABuildTheAppIsInstallingItself(t *testing.T) {
	w := newWorld()
	w.set(func() {
		w.connected["FOLD"], w.usable["FOLD"] = true, true
		w.installed["FOLD"] = Installed{Present: true, VersionCode: "0", UpdatedAt: t0.Add(-time.Hour)}
		w.sounding = "com.example.app is installing an update of itself: spyder-busy says its updater is installing version 1"
	})
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	args.Match = func(context.Context, DeviceRef, Build, *Installed) (func() error, string, error) {
		return func() error { return nil }, "", nil
	}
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
	eventually(t, "the order to wait for the app", func() bool {
		st := m.List()[0].Status["Fold"]
		return st.State == StateDeferred && strings.Contains(st.Detail, "installing an update of itself")
	})
	if w.count() != 0 {
		t.Fatal("installed over the app's own install")
	}
	// Android finishes the app's install: the device holds the build.
	w.set(func() {
		w.installed["FOLD"] = Installed{Present: true, VersionCode: "1", UpdatedAt: t0.Add(time.Minute)}
		w.sounding = ""
	})
	eventually(t, "up to date by SHA", func() bool {
		st := m.List()[0].Status["Fold"]
		return st.State == StateUpToDate && strings.Contains(st.Detail, "already on version")
	})
	if w.count() != 0 {
		t.Fatalf("installed a build the device already held: %v", w.installs)
	}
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
	ios := order(pip)
	ios.When = WhenUsable
	if _, err := m.Add(ios); err != nil {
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

// --- the review of 3dfa55f0..71315d9e -------------------------------------

func refusals(w *world) []error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]error(nil), w.refused...)
}

// Finding 3: the owner comes back after the check decided to install and
// before the app is replaced. The install asks again under the gate and
// leaves the device alone.
func TestOwnerReturningBeforeTheInstallDefersIt(t *testing.T) {
	w := newWorld()
	w.set(func() {
		w.connected["FOLD"], w.usable["FOLD"] = true, true
		w.atGate = func() { w.set(func() { w.inUse = "the screen is on and unlocked (last touch 1s ago)" }) }
	})
	m, _ := start(t, w)
	if _, err := m.Add(order(fold)); err != nil { // when=idle
		t.Fatal(err)
	}
	eventually(t, "the install to be refused at the gate", func() bool { return len(refusals(w)) > 0 })
	time.Sleep(60 * time.Millisecond)
	if n := w.count(); n != 0 {
		t.Fatalf("installed %d times after the owner came back", n)
	}
	var skip *Skip
	if err := refusals(w)[0]; !errors.As(err, &skip) || skip.State != StateDeferred || !strings.Contains(skip.Reason, "last touch") {
		t.Fatalf("confirm said %v, want a deferral naming the touch", err)
	}
	st := m.List()[0].Status["Fold"]
	if st.State != StateDeferred || !strings.Contains(st.Detail, "last touch") {
		t.Fatalf("status = %+v", st)
	}
	w.mu.Lock()
	reports := len(w.reports)
	w.mu.Unlock()
	if reports != 0 {
		t.Fatal("a deferral was reported as an outcome")
	}
	// Away again: the next check installs.
	w.set(func() { w.inUse, w.atGate = "", nil })
	eventually(t, "install once the owner is away again", func() bool { return w.count() == 1 })
}

// Finding 3, the installed build: the device gets the build some other
// way while the install waits. Asked again, the order has nothing to do.
func TestDeviceUpdatedWhileTheInstallWaitedIsLeftAlone(t *testing.T) {
	w := newWorld()
	w.set(func() {
		w.connected["FOLD"], w.usable["FOLD"] = true, true
		w.atGate = func() {
			w.set(func() { w.installed["FOLD"] = Installed{Present: true, VersionCode: "1", UpdatedAt: t0.Add(time.Hour)} })
		}
	})
	m, _ := start(t, w)
	r := order(fold)
	r.When = WhenUsable
	if _, err := m.Add(r); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the install to be refused at the gate", func() bool { return len(refusals(w)) > 0 })
	if n := w.count(); n != 0 {
		t.Fatalf("installed %d times over a build that was already there", n)
	}
	eventually(t, "up to date", func() bool { return m.List()[0].Status["Fold"].State == StateUpToDate })
}

// Finding 4: an order removed while its install waits (for the device's
// reservation or gate) must not go on to install from the copy the
// watcher took. Its context is cancelled and Confirm says it is gone.
func TestRemovedOrderDoesNotInstallFromAWatchersCopy(t *testing.T) {
	w := newWorld()
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.set(func() {
		w.connected["FOLD"], w.usable["FOLD"] = true, true
		w.atGate = func() {
			once.Do(func() { close(reached) })
			<-release
		}
	})
	m, _ := start(t, w)
	r := order(fold)
	r.When = WhenUsable
	o, err := m.Add(r)
	if err != nil {
		t.Fatal(err)
	}
	<-reached
	if _, err := m.Remove(o.ID); err != nil {
		t.Fatal(err)
	}
	close(release)
	eventually(t, "the install to be refused", func() bool { return len(refusals(w)) > 0 })
	if err := refusals(w)[0]; !errors.Is(err, ErrRemoved) {
		t.Fatalf("confirm said %v, want ErrRemoved", err)
	}
	time.Sleep(60 * time.Millisecond)
	if n := w.count(); n != 0 {
		t.Fatalf("a removed order installed %d times", n)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.reports) != 0 {
		t.Fatalf("a removed order reported %+v", w.reports)
	}
}

// Finding 4: removing an order cancels the context its install runs
// under, even while another order keeps the device's watcher alive.
func TestRemoveCancelsTheInstallInFlight(t *testing.T) {
	w := newWorld()
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	reached, cancelled := make(chan struct{}), make(chan struct{})
	var once sync.Once
	args.Install = func(ctx context.Context, o Order, _ DeviceRef, _ Build, _ Confirm) (string, error) {
		if o.BundleID != "com.example.app" {
			return "installed the other app", nil
		}
		once.Do(func() { close(reached) })
		<-ctx.Done()
		close(cancelled)
		return "", ctx.Err()
	}
	m, err := Open(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
	// Another app's order on the same device: the device stays watched
	// after the first order goes.
	other := order(fold)
	other.BundleID, other.When = "com.example.other", WhenUsable
	if _, err := m.Add(other); err != nil {
		t.Fatal(err)
	}
	r := order(fold)
	r.When = WhenUsable
	o, err := m.Add(r)
	if err != nil {
		t.Fatal(err)
	}
	<-reached
	if _, err := m.Remove(o.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("removing the order did not cancel its install")
	}
}

// Finding 5: the ledger naming the build is not proof the device holds
// it. An app that was uninstalled is installed again, not "up to date".
func TestUninstalledAppIsNotUpToDateBecauseTheLedgerSaysSo(t *testing.T) {
	w := newWorld()
	w.set(func() {
		w.connected["FOLD"], w.usable["FOLD"] = true, true
		w.ledger["FOLD"] = Ledger{Fingerprint: "fp1", BuiltAt: t0} // spyder installed fp1 once…
		// …and the app is not on the device any more.
	})
	m, _ := start(t, w)
	r := order(fold)
	r.When = WhenUsable
	if _, err := m.Add(r); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the device to be asked", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.probes["FOLD"] > 0 })
	eventually(t, "reinstall of the missing app", func() bool { return w.count() == 1 })
}

// Finding 5: an iOS device holding a higher version is never downgraded
// by an order that has no record of its own.
func TestIOSWithNoLedgerIsNotDowngraded(t *testing.T) {
	w := newWorld()
	w.set(func() {
		w.connected["PIPPA"], w.usable["PIPPA"] = true, true
		w.build = Build{Path: "/b/App.app", BundleID: "com.example.app", VersionCode: "41", BuiltAt: t0, Fingerprint: "fp41"}
		w.installed["PIPPA"] = Installed{Present: true, VersionCode: "42"}
	})
	m, _ := start(t, w)
	r := order(pip)
	r.When = WhenUsable
	if _, err := m.Add(r); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a check", func() bool { return m.List()[0].Status["Pippa"].State == StateUpToDate })
	if n := w.count(); n != 0 {
		t.Fatalf("downgraded the iPad %d times", n)
	}
	if d := m.List()[0].Status["Pippa"].Detail; !strings.Contains(d, "never downgrades") {
		t.Fatalf("detail = %q", d)
	}
}

// Finding 7: an idle order on iOS could never fire (locked is not usable,
// unlocked is in use), so it is refused when it is made, with the reason.
func TestIdleOrderOnIOSIsRefusedAtRegistration(t *testing.T) {
	m, err := Open(newWorld().args(filepath.Join(t.TempDir(), "o.json")))
	if err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"", WhenIdle} {
		r := order(pip)
		r.When = when
		_, err := m.Add(r)
		if err == nil || !strings.Contains(err.Error(), "iOS") || !strings.Contains(err.Error(), "when=usable") {
			t.Fatalf("when=%q on iOS: %v, want a refusal that says to use when=usable", when, err)
		}
	}
	if len(m.List()) != 0 {
		t.Fatal("a refused order was registered")
	}
	r := order(pip)
	r.When = WhenUsable
	if _, err := m.Add(r); err != nil {
		t.Fatalf("when=usable on iOS: %v", err)
	}
}

// Finding 2: a source that runs a host program is not accepted.
func TestCommandSourceIsRefused(t *testing.T) {
	m, err := Open(newWorld().args(filepath.Join(t.TempDir(), "o.json")))
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []Source{{Command: "/bin/sh -c id"}, {Glob: "/b/*.apk", Command: "/usr/bin/true"}} {
		r := order(fold)
		r.Source = src
		if _, err := m.Add(r); err == nil || !strings.Contains(err.Error(), "command sources are not accepted") {
			t.Fatalf("%+v: %v", src, err)
		}
	}
}

// Finding 9: an order is published to the watchers only once it is saved,
// and a remove that cannot be saved leaves the order in place, in memory
// and on disk, instead of coming back after a restart.
func TestAddAndRemoveAreDurableOrDoNotHappen(t *testing.T) {
	w := newWorld()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "orders.json")
	m, err := Open(w.args(path))
	if err != nil {
		t.Fatal(err)
	}
	readOnly := func(ro bool) {
		mode := os.FileMode(0o700)
		if ro {
			mode = 0o500
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { readOnly(false) })

	readOnly(true)
	if _, err := m.Add(order(fold)); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("Add with an unwritable store: %v", err)
	}
	if got := m.List(); len(got) != 0 {
		t.Fatalf("an order that could not be saved is live: %+v", got)
	}
	readOnly(false)
	o, err := m.Add(order(fold))
	if err != nil {
		t.Fatal(err)
	}

	readOnly(true)
	if _, err := m.Remove(o.ID); err == nil || !strings.Contains(err.Error(), "not removed") {
		t.Fatalf("Remove with an unwritable store: %v", err)
	}
	if got := m.List(); len(got) != 1 {
		t.Fatalf("after a failed remove the order is gone from memory but still on disk: %+v", got)
	}
	readOnly(false)
	if m2, _ := Open(w.args(path)); len(m2.List()) != 1 {
		t.Fatal("memory and disk disagree after a failed remove")
	}
	if _, err := m.Remove(o.ID); err != nil {
		t.Fatal(err)
	}
	if m3, _ := Open(w.args(path)); len(m3.List()) != 0 {
		t.Fatal("a removed order came back")
	}
}

// Finding 10: the order Add returns is a copy. Encoding it while the
// watcher records statuses must not race (run with -race).
func TestAddReturnsACopyTheWatcherDoesNotTouch(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
	m, _ := start(t, w)
	r := order(fold)
	r.When = WhenUsable
	o, err := m.Add(r)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := json.Marshal(o); err != nil {
			t.Fatal(err)
		}
		// A new build keeps the watcher writing statuses.
		w.set(func() {
			w.build.BuiltAt = w.build.BuiltAt.Add(time.Hour)
			w.build.Fingerprint += "x"
		})
	}
	if len(o.Status) != 0 {
		t.Fatalf("the returned order changed under the caller: %+v", o.Status)
	}
}

// Round 2, P2.10: what Prepare did is taken back when the order is not
// registered, and Prepare is not called for an order that is refused.
func TestPrepareIsUndoneWhenTheOrderIsNotRegistered(t *testing.T) {
	w := newWorld()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	m, err := Open(w.args(filepath.Join(dir, "orders.json")))
	if err != nil {
		t.Fatal(err)
	}
	prepared, undone := 0, 0
	r := order(fold)
	r.Prepare = func(Order) (func(), error) { prepared++; return func() { undone++ }, nil }

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(r); err == nil {
		t.Fatal("Add with an unwritable store succeeded")
	}
	_ = os.Chmod(dir, 0o700)
	if prepared != 1 || undone != 1 {
		t.Fatalf("prepared=%d undone=%d, want the preparation taken back", prepared, undone)
	}
	if _, err := m.Add(r); err != nil {
		t.Fatal(err)
	}
	if prepared != 2 || undone != 1 {
		t.Fatalf("prepared=%d undone=%d after a successful add", prepared, undone)
	}
	if _, err := m.Add(r); err == nil { // one order per app per platform
		t.Fatal("a second order was registered")
	}
	if prepared != 2 {
		t.Fatal("Prepare ran for an order that was refused")
	}
	r2 := order(lab)
	r2.BundleID = "com.example.other"
	r2.Prepare = func(Order) (func(), error) { return nil, errors.New("no build to adopt") }
	if _, err := m.Add(r2); err == nil || !strings.Contains(err.Error(), "nothing registered") {
		t.Fatalf("err = %v", err)
	}
	if n := len(m.List()); n != 1 {
		t.Fatalf("%d orders, want the one that was registered", n)
	}
}

// Round 3, 6: an install failure stays the reason the owner sees. A
// build directory that cannot be read for one check says "no build
// found" for that check; when it can be read again the retry is still
// held back, and the order must show the failure again, not "no build
// found" for ever.
func TestInstallFailureIsShownAgainAfterATransientResolveFailure(t *testing.T) {
	w := newWorld()
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	var resolveErr error
	inner := args.Resolve
	args.Resolve = func(ctx context.Context, o Order) (Build, error) {
		w.mu.Lock()
		err := resolveErr
		w.mu.Unlock()
		if err != nil {
			return Build{}, err
		}
		return inner(ctx, o)
	}
	m, err := Open(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"], w.failNext = true, true, true })
	r := order(fold)
	r.When = WhenUsable
	if _, err := m.Add(r); err != nil {
		t.Fatal(err)
	}
	status := func() Status { return m.List()[0].Status["Fold"] }
	eventually(t, "the install failure", func() bool { return status().State == StateFailed })
	failure := status().Error
	if !strings.Contains(failure, "INSTALL_FAILED_UPDATE_INCOMPATIBLE") {
		t.Fatalf("failure = %q", failure)
	}
	w.set(func() { resolveErr = errors.New("the source found no build") })
	eventually(t, "the transient resolve failure", func() bool { return status().State == StateNoBuild })
	w.set(func() { resolveErr = nil })
	eventually(t, "the failure to be shown again", func() bool { return status().State == StateFailed })
	if st := status(); st.Error != failure || st.Build != "/b/app-1.apk" {
		t.Fatalf("status = %+v, want the original failure and its build", st)
	}
	if n := w.count(); n != 0 {
		t.Fatalf("retried %d time(s) on the same connection", n)
	}
}

// Pippa, 2026-12-13: an install failed because the device's session
// timed out. A failure of the connection, not of the build, is retried
// on the same connection with a capped backoff, says when, and is
// reported once; a refusal of the build is not retried.
func TestTransientFailureIsRetriedOnTheSameConnection(t *testing.T) {
	old := retrySchedule
	retrySchedule = []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 300 * time.Millisecond}
	t.Cleanup(func() { retrySchedule = old })
	for _, c := range []struct {
		name      string
		err       error
		transient bool
	}{
		{"session timed out", &Transient{Err: errors.New("goios: RSD session timed out")}, true},
		{"install rejected", errors.New("adb: INSTALL_FAILED_UPDATE_INCOMPATIBLE"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld()
			args := w.args(filepath.Join(t.TempDir(), "orders.json"))
			var tries int
			fails := 3
			inner := args.Install
			args.Install = func(ctx context.Context, o Order, d DeviceRef, b Build, confirm Confirm) (string, error) {
				w.mu.Lock()
				tries++
				n := tries
				w.mu.Unlock()
				if n <= fails {
					return "", c.err
				}
				return inner(ctx, o, d, b, confirm)
			}
			m, err := Open(args)
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { m.Run(ctx); close(done) }()
			t.Cleanup(func() { stop(); <-done })
			w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
			r := order(fold)
			r.When = WhenUsable
			if _, err := m.Add(r); err != nil {
				t.Fatal(err)
			}
			status := func() Status { return m.List()[0].Status["Fold"] }
			eventually(t, "the first failure", func() bool { return status().State == StateFailed })
			if !c.transient {
				time.Sleep(700 * time.Millisecond)
				w.mu.Lock()
				defer w.mu.Unlock()
				if tries != 1 {
					t.Fatalf("a refused build was tried %d times on one connection", tries)
				}
				return
			}
			if d := status().Detail; !strings.Contains(d, "retrying at") {
				t.Fatalf("detail = %q, want when it is retried", d)
			}
			eventually(t, "the install after the retries", func() bool { return w.count() == 1 })
			w.mu.Lock()
			defer w.mu.Unlock()
			if tries != fails+1 {
				t.Fatalf("tried %d times, want %d", tries, fails+1)
			}
			failedReports := 0
			for _, rep := range w.reports {
				if rep.State == StateFailed {
					failedReports++
				}
			}
			if failedReports != 1 {
				t.Fatalf("%d failure reports, want the first one only", failedReports)
			}
		})
	}
}

func TestRestartIsNotAReconnect(t *testing.T) {
	for _, transient := range []bool{true, false} {
		w := newWorld()
		args := w.args(filepath.Join(t.TempDir(), "orders.json"))
		generation := "usb:1"
		args.Connection = func(context.Context, string, string) string { return generation }
		tries := 0
		args.Install = func(context.Context, Order, DeviceRef, Build, Confirm) (string, error) {
			tries++
			if transient {
				return "", &Transient{Err: errors.New("broken pipe")}
			}
			return "", errors.New("install failed")
		}
		m, err := Open(args)
		if err != nil {
			t.Fatal(err)
		}
		o, err := m.Add(order(fold))
		if err != nil {
			t.Fatal(err)
		}
		m.checkOrder(t.Context(), o, fold, 4)
		r := m.records[o.ID]
		f := r.Failures[fold.ID]
		f.At = time.Now().Add(-time.Hour)
		r.Failures[fold.ID] = f
		if err := m.saveLocked(); err != nil {
			t.Fatal(err)
		}
		m, err = Open(args)
		if err != nil {
			t.Fatal(err)
		}
		m.checkOrder(t.Context(), o, fold, 1)
		if tries != 1 || m.List()[0].Status[fold.Alias].State != StateFailed {
			t.Fatalf("retry on restart: %d", tries)
		}
		if transient {
			got := m.records[o.ID].Failures[fold.ID]
			if got.Tries != 1 || !got.RetryAt.Equal(f.RetryAt) || got.RetryAt.IsZero() {
				t.Fatalf("lost retry state: %+v", got)
			}
		}
		generation = "usb:2"
		m.checkOrder(t.Context(), o, fold, 1)
		if tries != 2 {
			t.Fatalf("missed reconnect: %d", tries)
		}
	}
}

func TestFailureHoldHasReconnectAndTimeBounds(t *testing.T) {
	for _, tc := range []struct {
		name, initial, next string
		epoch               int
		age                 time.Duration
		want                int
	}{
		{"unavailable at failure", "", "transport:2", 2, time.Hour, 2},
		{"unavailable now", "transport:1", "", 2, time.Hour, 2},
		{"both unavailable", "", "", 2, time.Hour, 2},
		{"no reconnect", "", "transport:2", 1, time.Hour, 1},
		{"upgrade without reconnect", "transport_id:1", "android:12:transport_id:1", 1, time.Hour, 1},
		{"upgrade after reconnect", "usb:1", "ios:12:usb:2", 1, time.Hour, 2},
		{"upgrade with new epoch", "usb:1", "ios:12:usb:1", 2, time.Hour, 2},
		{"recycled transport", "android:11:transport_id:1", "android:12:transport_id:1", 1, time.Hour, 2},
		{"recycled usbmux", "ios:11:usb:1", "ios:12:usb:1", 1, time.Hour, 2},
		{"unchanged before ceiling", "same", "same", 1, retryCeiling - time.Hour, 1},
		{"unchanged after ceiling", "same", "same", 1, retryCeiling + time.Minute, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			path := filepath.Join(t.TempDir(), "orders.json")
			args := w.args(path)
			id := tc.initial
			args.Connection = func(context.Context, string, string) string { return id }
			tries := 0
			args.Install = func(context.Context, Order, DeviceRef, Build, Confirm) (string, error) {
				tries++
				return "", errors.New("install failed")
			}
			m, err := Open(args)
			if err != nil {
				t.Fatal(err)
			}
			o, err := m.Add(order(lab))
			if err != nil {
				t.Fatal(err)
			}
			m.checkOrder(t.Context(), o, lab, 1)
			f := m.records[o.ID].Failures[lab.ID]
			f.At = time.Now().Add(-tc.age)
			m.records[o.ID].Failures[lab.ID] = f
			if err := m.saveLocked(); err != nil {
				t.Fatal(err)
			}
			if raw, err := os.ReadFile(path); err != nil || strings.Contains(strings.Join(strings.Fields(string(raw)), ""), `"Connection":""`) {
				t.Fatalf("invalid persisted failure %s: %v", raw, err)
			}
			m, err = Open(args)
			if err != nil {
				t.Fatal(err)
			}
			id = tc.next
			m.checkOrder(t.Context(), o, lab, tc.epoch)
			if tries != tc.want {
				t.Fatalf("attempts = %d, want %d", tries, tc.want)
			}
		})
	}
}

// Pause fails while an order check runs and stops new ones while held.
func TestPauseExcludesOrderChecks(t *testing.T) {
	m, err := Open(newWorld().args(filepath.Join(t.TempDir(), "o.json")))
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.inflight["o\x00d"] = func() {}
	m.mu.Unlock()
	if r, n := m.Pause(); r != nil || n != 1 {
		t.Fatalf("paused over a running check: %v %d", r != nil, n)
	}
	m.mu.Lock()
	delete(m.inflight, "o\x00d")
	m.mu.Unlock()
	release, _ := m.Pause()
	if release == nil {
		t.Fatal("could not pause an idle manager")
	}
	m.mu.Lock()
	paused := m.paused
	m.mu.Unlock()
	if paused != 1 {
		t.Fatalf("paused = %d", paused)
	}
	release()
	release()
	m.mu.Lock()
	paused = m.paused
	m.mu.Unlock()
	if paused != 0 {
		t.Fatalf("after release paused = %d", paused)
	}
}

// A device that is not connected says why Wi-Fi cannot stand in for USB,
// and the reason follows what discovery last saw (🎯T322).
func TestWaitingDeviceSaysWhyWiFiCannotBeUsed(t *testing.T) {
	defer func(d time.Duration) { absentRefresh = d }(absentRefresh)
	absentRefresh = 5 * time.Millisecond
	w := newWorld()
	var why atomic.Value
	why.Store("it is on Wi-Fi but was never enrolled on this Mac; connect it by USB once to enroll it")
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	args.Absent = func(id string) string { return why.Load().(string) }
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
	eventually(t, "the Wi-Fi reason", func() bool {
		st := m.List()[0].Status["Fold"]
		return st.State == StateWaiting && strings.Contains(st.Detail, "Wi-Fi cannot be used: it is on Wi-Fi but was never enrolled")
	})
	why.Store("")
	eventually(t, "plain not connected", func() bool {
		return m.List()[0].Status["Fold"].Detail == "not connected"
	})
	// Connecting still ends the wait.
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
	eventually(t, "install once connected", func() bool { return w.count() == 1 })
}

// A held failure is the order's whole answer for the build: it makes no
// trip to the device, for the package or for a hash, however often it is
// checked. When the hold ends, the device is asked and outside evidence
// retires the failure without an install.
func TestFailureHoldMakesNoTripToTheDevice(t *testing.T) {
	for _, kind := range []string{"exact", "newer", "unproven"} {
		t.Run(kind, func(t *testing.T) {
			w := newWorld()
			w.failNext = true
			args := w.args(filepath.Join(t.TempDir(), "orders.json"))
			matches := 0
			args.Match = func(_ context.Context, d DeviceRef, b Build, st *Installed) (func() error, string, error) {
				matches++
				if kind != "exact" {
					return nil, "different bytes", nil
				}
				return func() error { return nil }, "", nil
			}
			m, err := Open(args)
			if err != nil {
				t.Fatal(err)
			}
			o, err := m.Add(order(fold))
			if err != nil {
				t.Fatal(err)
			}
			m.checkOrder(t.Context(), o, fold, 1)
			if m.List()[0].Status[fold.Alias].State != StateFailed {
				t.Fatal("expected install failure")
			}
			version := "1"
			if kind == "newer" {
				version = "2"
			}
			w.installed[fold.ID] = Installed{Present: true, VersionCode: version, UpdatedAt: t0.Add(time.Minute)}
			probes := w.probes[fold.ID]
			matches = 0
			for range 5 {
				m.checkOrder(t.Context(), o, fold, 1)
			}
			if w.probes[fold.ID] != probes || matches != 0 || len(w.installs) != 0 {
				t.Fatalf("held order went to the device: probes %d->%d matches=%d installs=%v", probes, w.probes[fold.ID], matches, w.installs)
			}
			if st := m.List()[0].Status[fold.Alias]; st.State != StateFailed {
				t.Fatalf("the held failure was replaced: %+v", st)
			}
			// The hold ends with the connection (a new epoch) and the gap.
			defer func(g time.Duration) { retryGap = g }(retryGap)
			retryGap = 0
			m.checkOrder(t.Context(), o, fold, 2)
			if w.probes[fold.ID] != probes+1 || len(w.installs) != 0 {
				t.Fatalf("after the hold: probes %d->%d installs=%v", probes, w.probes[fold.ID], w.installs)
			}
			_, failed := m.records[o.ID].Failures[fold.ID]
			st := m.List()[0].Status[fold.Alias]
			switch kind {
			case "unproven":
				// Nothing proved the failure over, so it stays on show (a
				// block never replaces it) and nothing is installed.
				if st.State != StateFailed || !failed || !strings.Contains(st.Detail, "Owner action") || strings.Contains(st.Detail, "24-hour retry") {
					t.Fatalf("unproven: %+v failed=%v", st, failed)
				}
			default:
				if failed || st.State != StateUpToDate || st.Installs != 0 {
					t.Fatalf("%s: failed=%v status=%+v", kind, failed, st)
				}
			}
		})
	}
}

// The install runs under a device lease; releasing it makes the daemon
// recheck every order at once (Manager.Recheck). That recheck finds the
// ledger naming the build and replaces "installed" with "up to date"
// within moments, so a caller polling for StateInstalled can miss it for
// good. The durable facts are one install and an up-to-date order. (The
// iOS live journey once waited for "installed" and timed out on a
// device that had in fact updated: 🎯T327.)
func TestRecheckAfterAnInstallReplacesInstalledWithUpToDate(t *testing.T) {
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true })
	m, _ := start(t, w)
	if _, err := m.Add(order(fold)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "first install", func() bool { return w.count() == 1 })
	for range 5 {
		m.Recheck() // a lease on the device ended
		time.Sleep(5 * time.Millisecond)
	}
	eventually(t, "the recheck to settle", func() bool { return m.List()[0].Status["Fold"].State == StateUpToDate })
	st := m.List()[0].Status["Fold"]
	if st.State == StateInstalled || st.Installs != 1 || st.InstalledAt == nil || w.count() != 1 {
		t.Fatalf("after recheck: %+v installs=%d", st, w.count())
	}
}

// A recorded proof belongs to one install. The ledger names the APK path
// it was read at; another path is another install and is read again, even
// when the device reports the same install time.
func TestVerifiedLedgerIsReadAgainWhenTheInstallPathChanges(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		matches    int
	}{{"same install", "/data/app/a/base.apk", 0}, {"another install", "/data/app/b/base.apk", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			w.installed[fold.ID] = Installed{Present: true, VersionCode: "1", UpdatedAt: t0.Add(time.Minute), APKPath: tc.path}
			w.ledger[fold.ID] = Ledger{Fingerprint: "fp1", BuiltAt: t0, InstalledAt: t0.Add(time.Minute), VerifiedSHA256: "abc", VerifiedPath: "/data/app/a/base.apk"}
			args := w.args(filepath.Join(t.TempDir(), "orders.json"))
			matches := 0
			args.Match = func(context.Context, DeviceRef, Build, *Installed) (func() error, string, error) {
				matches++
				return nil, "different bytes", nil
			}
			m, err := Open(args)
			if err != nil {
				t.Fatal(err)
			}
			o, err := m.Add(order(fold))
			if err != nil {
				t.Fatal(err)
			}
			m.checkOrder(t.Context(), o, fold, 1)
			if matches != tc.matches || len(w.installs) != 0 {
				t.Fatalf("matches=%d installs=%v", matches, w.installs)
			}
		})
	}
}

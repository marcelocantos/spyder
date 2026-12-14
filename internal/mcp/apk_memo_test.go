// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/standing"
)

const memoDevice = "R5CR112X76K"

// memoPhone is an adb stub for a phone that holds appName at version 7,
// installed at memoUpdated. digest is what hashing its APK says: a hex
// string, "" for an APK it cannot read (a split install), or fail for a
// device that does not answer.
type memoPhone struct {
	mu      sync.Mutex
	digest  string
	fail    bool
	probes  atomic.Int32 // package questions
	hashes  atomic.Int32 // the dear ones: they hash the APK on the phone
	updated string
}

func (p *memoPhone) install(t *testing.T) {
	t.Helper()
	t.Cleanup(device.SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		hash := strings.Contains(args[3], "sha256sum")
		if hash {
			p.hashes.Add(1)
		} else {
			p.probes.Add(1)
		}
		if p.fail {
			return nil, []byte("offline"), errors.New("offline")
		}
		out := "tz=+0000\npm=ok\npackage:" + appName + "\nPackage [" + appName + "]\nversionCode=7\nversionName=seven\nlastUpdateTime=" + p.updated + "\nprobe=done\n"
		if hash {
			out += "apk=" + p.digest + "  -\n"
		}
		return []byte(out), nil, nil
	}))
}

func (p *memoPhone) set(f func()) { p.mu.Lock(); f(); p.mu.Unlock() }

func memoBuild(t *testing.T) (standing.Build, string) {
	t.Helper()
	apk := writeAPK(t, t.TempDir(), "latest.apk", time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC))
	src, err := identifyBuild(apk, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(apk)
	if err != nil {
		t.Fatal(err)
	}
	return standing.Build{Path: apk, BundleID: appName, Fingerprint: src.Fingerprint, BuiltAt: src.BuiltAt, VersionCode: "7"}, fmt.Sprintf("%x", sha256.Sum256(raw))
}

// The class: a question that costs the phone a hash must not be asked
// again while nothing it depends on has changed, and a failure must back
// off instead of retrying at every check.
func TestMatchStandingHashesAnUncertifiableAppOnce(t *testing.T) {
	other := strings.Repeat("0", 64)
	for _, tc := range []struct {
		name, digest, unproven string
	}{
		{"different bytes", other, "differs"},
		{"split or unreadable", "", "split"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHandler(t)
			h.ledger = openBuildLedger(filepath.Join(t.TempDir(), "ledger.json"))
			now := time.Now()
			h.apkMemo.now = func() time.Time { return now }
			p := &memoPhone{digest: tc.digest, updated: "2026-12-14 01:00:00"}
			p.install(t)
			b, _ := memoBuild(t)
			d := standing.DeviceRef{Platform: "android", ID: memoDevice}
			for i := range 5 {
				st := standing.Installed{Present: true, VersionCode: "7", UpdatedAt: time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)}
				commit, why, err := h.matchStanding(t.Context(), d, b, &st)
				if err != nil || commit != nil || !strings.Contains(why, tc.unproven) {
					t.Fatalf("check %d: commit=%v why=%q err=%v", i, commit != nil, why, err)
				}
			}
			if got := p.hashes.Load(); got != 1 {
				t.Fatalf("the phone hashed its APK %d times in 5 checks, want 1", got)
			}
			// A reinstall moves the package's update time: ask again.
			st := standing.Installed{Present: true, VersionCode: "7", UpdatedAt: time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC)}
			p.set(func() { p.updated = "2026-12-14 02:00:00" })
			if _, _, err := h.matchStanding(t.Context(), d, b, &st); err != nil || p.hashes.Load() != 2 {
				t.Fatalf("reinstall not noticed: hashes=%d err=%v", p.hashes.Load(), err)
			}
			// So does a new build.
			b2 := b
			b2.Fingerprint += "x"
			if _, _, err := h.matchStanding(t.Context(), d, b2, &st); err != nil && !errors.Is(err, errBuildMoving) {
				t.Fatal(err)
			}
			if p.hashes.Load() != 3 {
				t.Fatalf("new build not noticed: hashes=%d", p.hashes.Load())
			}
		})
	}
}

func TestMatchStandingUnreadableAPKIsAskedAgainAfterAWhile(t *testing.T) {
	h := newTestHandler(t)
	now := time.Now()
	h.apkMemo.now = func() time.Time { return now }
	p := &memoPhone{digest: "", updated: "2026-12-14 01:00:00"}
	p.install(t)
	b, _ := memoBuild(t)
	d := standing.DeviceRef{Platform: "android", ID: memoDevice}
	ask := func() {
		st := standing.Installed{Present: true, VersionCode: "7", UpdatedAt: time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)}
		if _, _, err := h.matchStanding(t.Context(), d, b, &st); err != nil {
			t.Fatal(err)
		}
	}
	ask()
	now = now.Add(apkUnreadableRetry - time.Second)
	ask()
	if p.hashes.Load() != 1 {
		t.Fatalf("asked again too soon: %d", p.hashes.Load())
	}
	now = now.Add(2 * time.Second)
	ask()
	if p.hashes.Load() != 2 {
		t.Fatalf("never asked again: %d", p.hashes.Load())
	}
}

func TestMatchStandingBacksOffAFailingDevice(t *testing.T) {
	h := newTestHandler(t)
	now := time.Now()
	h.apkMemo.now = func() time.Time { return now }
	p := &memoPhone{fail: true, updated: "2026-12-14 01:00:00"}
	p.install(t)
	b, _ := memoBuild(t)
	d := standing.DeviceRef{Platform: "android", ID: memoDevice}
	ask := func() error {
		st := standing.Installed{Present: true, VersionCode: "7", UpdatedAt: time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)}
		_, _, err := h.matchStanding(t.Context(), d, b, &st)
		return err
	}
	// Thirty-second checks for an hour: 1m, 2m, 4m, 8m, 16m, 16m... apart.
	for range 120 {
		if ask() == nil {
			t.Fatal("a device that does not answer was believed")
		}
		now = now.Add(30 * time.Second)
	}
	if got := p.probes.Load() + p.hashes.Load(); got > 8 {
		t.Fatalf("%d trips to a failing device in an hour of 30 s checks", got)
	}
	// The device comes back: the next attempt after the backoff succeeds.
	p.set(func() { p.fail, p.digest = false, strings.Repeat("1", 64) })
	now = now.Add(apkErrorRetryMax)
	if err := ask(); err != nil {
		t.Fatalf("recovered device still failing: %v", err)
	}
}

func TestMatchStandingIsNotRememberedAcrossACancelledContext(t *testing.T) {
	h := newTestHandler(t)
	p := &memoPhone{digest: strings.Repeat("0", 64), updated: "2026-12-14 01:00:00"}
	p.install(t)
	b, _ := memoBuild(t)
	d := standing.DeviceRef{Platform: "android", ID: memoDevice}
	st := standing.Installed{Present: true, VersionCode: "7", UpdatedAt: time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := h.matchStanding(ctx, d, b, &st); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled check: %v", err)
	}
	if _, _, err := h.matchStanding(t.Context(), d, b, &st); err != nil {
		t.Fatalf("a cancelled check poisoned the next: %v", err)
	}
}

// orderOnPhone runs a real standing manager on a device that holds the
// build's version, with an install counter, and returns once the order
// has been checked at least checks times.
type orderOnPhone struct {
	m        *standing.Manager
	installs atomic.Int32
	reports  chan standing.Report
	cancel   context.CancelFunc
}

func runOrderOnPhone(t *testing.T, h *Handler, b standing.Build, p *memoPhone, starve time.Duration) *orderOnPhone {
	t.Helper()
	o := &orderOnPhone{reports: make(chan standing.Report, 8)}
	args := h.StandingArgs()
	args.Path = filepath.Join(t.TempDir(), "orders.json")
	args.Interval = 5 * time.Millisecond
	args.StarveAfter = starve
	args.Wait = func(context.Context, string, string) error { return nil }
	args.Ready = func(context.Context, string, string) (bool, string, error) { return true, "", nil }
	args.Resolve = func(context.Context, standing.Order) (standing.Build, error) { return b, nil }
	args.Busy = func(standing.DeviceRef, string) string { return "" }
	args.Idle = nil
	args.Sounding = nil
	args.Install = func(context.Context, standing.Order, standing.DeviceRef, standing.Build, standing.Confirm) (string, error) {
		o.installs.Add(1)
		return "", errors.New("must not install")
	}
	args.Report = func(_ context.Context, r standing.Report) error { o.reports <- r; return nil }
	m, err := standing.Open(&args)
	if err != nil {
		t.Fatal(err)
	}
	o.m = m
	if _, err := m.Add(standing.Request{BundleID: appName, Devices: []standing.DeviceRef{{Alias: "Fold", Platform: "android", ID: memoDevice}}, Source: standing.Source{Glob: b.Path}, When: standing.WhenUsable, T3Thread: "t"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	o.cancel = cancel
	done := make(chan struct{})
	go func() { defer close(done); m.Run(device.AllowWireless(device.WithUnattended(ctx))) }()
	t.Cleanup(func() { cancel(); <-done })
	return o
}

func waitForProbes(t *testing.T, p *memoPhone, n int32) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for p.probes.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("only %d package questions in 10 s", p.probes.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The normal path, with no failure involved: a phone holds the same
// version as the build and the bytes are not the build's. Spyder neither
// installs nor hashes at every check, and says what the owner can do.
func TestStandingSameVersionUnverifiedNamesTheOwnerActionAndAsksOnce(t *testing.T) {
	for _, tc := range []struct{ name, digest string }{{"different bytes", strings.Repeat("0", 64)}, {"split or unreadable", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHandler(t)
			h.ledger = openBuildLedger(filepath.Join(t.TempDir(), "ledger.json"))
			p := &memoPhone{digest: tc.digest, updated: "2026-12-14 01:00:00"} // after the build
			p.install(t)
			b, _ := memoBuild(t)
			o := runOrderOnPhone(t, h, b, p, 150*time.Millisecond)
			waitForProbes(t, p, 8)
			if got := p.hashes.Load(); got != 1 {
				t.Fatalf("the phone hashed %d times over %d checks, want 1", got, p.probes.Load())
			}
			if o.installs.Load() != 0 {
				t.Fatal("installed over an app it could not prove older")
			}
			st := o.m.List()[0].Status["Fold"]
			if st.State != standing.StateBlocked || !strings.Contains(st.Detail, "Owner action") || !strings.Contains(st.Detail, "versionCode") || !strings.Contains(st.Detail, "install_app") {
				t.Fatalf("status does not name the owner action: %+v", st)
			}
			// It gives up visibly: the thread hears of it once.
			select {
			case r := <-o.reports:
				if r.State != standing.ReportStarved || r.Holding != standing.StateBlocked || !strings.Contains(r.Error, "Owner action") {
					t.Fatalf("report: %+v", r)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("a blocked order never told anyone")
			}
			time.Sleep(300 * time.Millisecond)
			select {
			case r := <-o.reports:
				t.Fatalf("reported twice: %+v", r)
			default:
			}
			if !strings.Contains(standingMessage(standing.Report{Order: o.m.List()[0], Device: standing.DeviceRef{Alias: "Fold"}, Build: b, State: standing.ReportStarved, Holding: standing.StateBlocked, Error: st.Detail, DeferredSince: time.Now()}), "Owner action") {
				t.Fatal("the message drops the owner action")
			}
		})
	}
}

// OBB builds cannot be vouched for by an APK hash; the order says so and
// never goes to the phone to hash.
func TestStandingOBBBuildSameVersionNamesTheOwnerActionWithoutAHashTrip(t *testing.T) {
	h := newTestHandler(t)
	h.ledger = openBuildLedger(filepath.Join(t.TempDir(), "ledger.json"))
	p := &memoPhone{digest: strings.Repeat("0", 64), updated: "2026-12-14 01:00:00"}
	p.install(t)
	b, _ := memoBuild(t)
	b.Fingerprint += obbMark + "main:main.1.obb:1:1"
	o := runOrderOnPhone(t, h, b, p, time.Hour)
	waitForProbes(t, p, 4)
	st := o.m.List()[0].Status["Fold"]
	if p.hashes.Load() != 0 || o.installs.Load() != 0 || st.State != standing.StateBlocked || !strings.Contains(st.Detail, "OBB") || !strings.Contains(st.Detail, "Owner action") {
		t.Fatalf("hashes=%d installs=%d status=%+v", p.hashes.Load(), o.installs.Load(), st)
	}
}

// A clock on the phone that runs ahead of the host makes a new build look
// older than the phone's install. The order must not wait in silence.
func TestStandingPhoneClockAheadNamesTheOwnerAction(t *testing.T) {
	h := newTestHandler(t)
	h.ledger = openBuildLedger(filepath.Join(t.TempDir(), "ledger.json"))
	p := &memoPhone{digest: strings.Repeat("0", 64), updated: "2027-01-01 00:00:00"}
	p.install(t)
	b, _ := memoBuild(t)
	o := runOrderOnPhone(t, h, b, p, time.Hour)
	waitForProbes(t, p, 4)
	st := o.m.List()[0].Status["Fold"]
	if st.State != standing.StateBlocked || !strings.Contains(st.Detail, "Owner action") || o.installs.Load() != 0 {
		t.Fatalf("status %+v installs %d", st, o.installs.Load())
	}
}

// The path with no failure and a matching APK: one hash, the order is up
// to date, the ledger holds the proof, and the phone is not asked again.
func TestStandingMatchingAPKIsRecordedOnceAndNotHashedAgain(t *testing.T) {
	h := newTestHandler(t)
	ledgerPath := filepath.Join(t.TempDir(), "ledger.json")
	h.ledger = openBuildLedger(ledgerPath)
	b, digest := memoBuild(t)
	p := &memoPhone{digest: digest, updated: "2026-12-14 01:00:00"}
	p.install(t)
	o := runOrderOnPhone(t, h, b, p, time.Hour)
	waitForProbes(t, p, 8)
	st := o.m.List()[0].Status["Fold"]
	if st.State != standing.StateUpToDate || !strings.Contains(st.Detail, "SHA-256") || o.installs.Load() != 0 || p.hashes.Load() != 1 {
		t.Fatalf("status=%+v installs=%d hashes=%d", st, o.installs.Load(), p.hashes.Load())
	}
	got, ok := openBuildLedger(ledgerPath).last(memoDevice, appName)
	if !ok || got.VerifiedSHA256 != digest || got.Fingerprint != b.Fingerprint {
		t.Fatalf("ledger: %+v", got)
	}
}

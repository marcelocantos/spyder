// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package standing

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A device that holds the newest build, on the attachment it held when
// that was last looked at, has nothing to be asked: every question is
// a radio wake-up on a phone that is on battery. The order reacts to a
// new build (a local file), and looks at the device again when it
// reconnects, when something else may have changed it, and rarely
// otherwise.

type quiet struct {
	t *testing.T
	w *world
	m *Manager
}

func startQuiet(t *testing.T, verifyEvery time.Duration) *quiet {
	t.Helper()
	w := newWorld()
	w.set(func() { w.connected["FOLD"], w.usable["FOLD"] = true, true; w.link["FOLD"] = "wifi:1" })
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	args.Link = func(_ context.Context, _, id string) string {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.link[id]
	}
	args.VerifyEvery = verifyEvery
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
	eventually(t, "first install", func() bool { return w.count() == 1 })
	return &quiet{t, w, m}
}

func (q *quiet) asked() (probes, readies int) {
	q.w.mu.Lock()
	defer q.w.mu.Unlock()
	return q.w.probes["FOLD"], q.w.readies["FOLD"]
}

// settle waits until the order has stopped asking, and returns what it
// had asked by then.
func (q *quiet) settle() (probes, readies int) {
	q.t.Helper()
	last := [2]int{-1, -1}
	stable := 0
	eventually(q.t, "the order to stop asking the device", func() bool {
		p, r := q.asked()
		if [2]int{p, r} == last {
			stable++
		} else {
			stable, last = 0, [2]int{p, r}
		}
		return stable > 25 // 25 polls of 2 ms, five check intervals
	})
	return last[0], last[1]
}

func TestAnUpToDateOrderStopsAskingTheDevice(t *testing.T) {
	q := startQuiet(t, time.Hour)
	p0, r0 := q.settle()
	time.Sleep(300 * time.Millisecond) // thirty check intervals
	p1, r1 := q.asked()
	if p1 != p0 || r1 != r0 {
		t.Fatalf("an order with nothing to install asked the device %d probes and %d readiness checks in thirty intervals", p1-p0, r1-r0)
	}
	if st := q.m.List()[0].Status["Fold"]; st.State != StateUpToDate {
		t.Fatalf("status = %+v", st)
	}
}

func TestAQuietOrderInstallsANewBuildAtOnce(t *testing.T) {
	q := startQuiet(t, time.Hour)
	q.settle()
	q.w.set(func() {
		q.w.build = Build{Path: "/b/app-2.apk", BundleID: "com.example.app", VersionCode: "2", BuiltAt: t0.Add(time.Hour), Fingerprint: "fp2"}
	})
	eventually(t, "the second build", func() bool { return q.w.count() == 2 })
	q.settle()
	if st := q.m.List()[0].Status["Fold"]; st.State != StateUpToDate && st.State != StateInstalled {
		t.Fatalf("status = %+v", st)
	}
}

func TestAQuietOrderLooksAgainWhenTheDeviceReconnects(t *testing.T) {
	q := startQuiet(t, time.Hour)
	p0, _ := q.settle()
	// Someone put an older build on it while it was away.
	q.w.set(func() {
		q.w.link["FOLD"] = "wifi:2"
		q.w.installed["FOLD"] = Installed{Present: true, VersionCode: "0", UpdatedAt: t0}
	})
	eventually(t, "the order to look at the device again", func() bool { p, _ := q.asked(); return p > p0 })
	eventually(t, "the older build to be replaced", func() bool { return q.w.count() == 2 })
}

func TestAQuietOrderDoesNotGuessWhenItCannotTellTheAttachment(t *testing.T) {
	q := startQuiet(t, time.Hour)
	q.settle()
	q.w.set(func() { q.w.link["FOLD"] = "" })
	p0, r0 := q.asked()
	eventually(t, "the order to ask again", func() bool { p, r := q.asked(); return p > p0 && r > r0 })
}

func TestAQuietOrderVerifiesTheDeviceNowAndThen(t *testing.T) {
	q := startQuiet(t, 400*time.Millisecond)
	p0, _ := q.settle()
	q.w.set(func() { q.w.installed["FOLD"] = Installed{Present: true, VersionCode: "0", UpdatedAt: t0} })
	time.Sleep(100 * time.Millisecond)
	if n := q.w.count(); n != 1 {
		t.Fatalf("looked again after %d installs, long before it was due", n)
	}
	eventually(t, "the periodic check", func() bool { return q.w.count() == 2 })
	if p, _ := q.asked(); p-p0 > 3 {
		t.Fatalf("%d probes for one periodic check", p-p0)
	}
}

func TestRecheckMakesAQuietOrderLookAtOnce(t *testing.T) {
	q := startQuiet(t, time.Hour)
	p0, _ := q.settle()
	// A lease ended: whoever held the device may have changed the app.
	q.w.set(func() { q.w.installed["FOLD"] = Installed{Present: true, VersionCode: "0", UpdatedAt: t0} })
	q.m.Recheck()
	eventually(t, "the recheck", func() bool { p, _ := q.asked(); return p > p0 })
	eventually(t, "the older build to be replaced", func() bool { return q.w.count() == 2 })
}

func TestAQuietOrderSeesAnInstallSomethingElseRecorded(t *testing.T) {
	q := startQuiet(t, time.Hour)
	p0, _ := q.settle()
	// install_app put a build there; the ledger changed, not the build.
	q.w.set(func() { q.w.ledger["FOLD"] = Ledger{Fingerprint: "other", BuiltAt: t0, InstalledAt: t0.Add(time.Hour)} })
	eventually(t, "the order to look again", func() bool { p, _ := q.asked(); return p > p0 })
}

func TestAQuietOrderOnADeviceThatWentAwayWaitsForItToComeBack(t *testing.T) {
	q := startQuiet(t, time.Hour)
	q.settle()
	q.w.set(func() { q.w.connected["FOLD"], q.w.usable["FOLD"] = false, false; q.w.link["FOLD"] = "" })
	eventually(t, "the order to notice", func() bool { return q.m.List()[0].Status["Fold"].State == StateWaiting })
	q.w.set(func() { q.w.connected["FOLD"], q.w.usable["FOLD"] = true, true; q.w.link["FOLD"] = "wifi:3" })
	eventually(t, "the order to look again", func() bool { return q.m.List()[0].Status["Fold"].State == StateUpToDate })
}

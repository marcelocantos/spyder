// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Tests for the review of 3dfa55f0..71315d9e (🎯T315). Each is named for
// the fault it would have caught. The ones that turn on timing run under
// -race in the gate.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/androidobb"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/standing"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

// Builds in these tests are written with a build time in the past, as a
// finished build has, so the real settle time (buildSettle) applies and
// nothing here shortens it. Tests about a build that was just written
// wait it out.

// The stand-in APKs are text: "apk <package> <versionCode>".
func init() {
	apkIdentity = func(path string) (device.APKIdentity, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return device.APKIdentity{}, err
		}
		f := strings.Fields(string(b))
		if len(f) < 3 || f[0] != "apk" {
			return device.APKIdentity{}, errors.New("not an APK")
		}
		return device.APKIdentity{Package: f[1], VersionCode: f[2]}, nil
	}
}

// touched records what an adapter was asked to do, and to which id.
type touched struct {
	mu    sync.Mutex
	calls []string
}

func (c *touched) add(s string) { c.mu.Lock(); c.calls = append(c.calls, s); c.mu.Unlock() }
func (c *touched) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

// recordCalls wires the stub's install, launch and terminate to c.
func recordCalls(ad *activityAdapter, c *touched) {
	ad.stubAdapter.installApp = func(id, path string) error { c.add("install " + id); return nil }
	ad.stubAdapter.launchApp = func(id, bundle string, _ map[string]string) error { c.add("launch " + id); return nil }
	ad.stubAdapter.terminateApp = func(id, bundle string) error { c.add("terminate " + id); return nil }
	ad.stubAdapter.appPID = func(string, string) (int, error) { return 0, nil } // gone once terminated
}

func writeInventory(t *testing.T, body string) {
	t.Helper()
	p := filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// A rewrite within the same clock tick must still read as a change.
	later := time.Now().Add(time.Duration(len(body)) * time.Second)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
}

// holdGate takes the lifecycle gate of the device ref names and returns
// a func that lets it go.
func holdGate(t *testing.T, h *Handler, ref string) (release func()) {
	t.Helper()
	holding, let := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.withLifecycle(context.Background(), "install_app", map[string]any{"device": ref}, func(map[string]any) (*mcpgo.CallToolResult, error) {
			close(holding)
			<-let
			return toolText("held")
		})
	}()
	<-holding
	return func() { close(let); <-done }
}

// waitQueued waits until n callers hold or wait for the gate of the device.
func waitQueued(t *testing.T, h *Handler, platform, id string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.lifecycleMu.Lock()
		g := h.lifecycleGates[platform+"\x00"+id]
		refs := 0
		if g != nil {
			refs = g.references
		}
		h.lifecycleMu.Unlock()
		if refs >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("nothing queued at the gate of %s", id)
}

// Finding 1. The alias is re-pointed (or removed) while the action waits
// at the device's gate. The action was pinned to FOLDSERIAL: it must
// refuse, and no adapter call may reach any other serial.
func TestInventoryEditDuringTheGateWaitNeverReachesAnotherDevice(t *testing.T) {
	const swapped = `[
  {"alias": "Fold", "platform": "android", "android_serial": "LABSERIAL"},
  {"alias": "Lab", "platform": "android", "android_serial": "FOLDSERIAL"}
]`
	const removed = `[{"alias": "Lab", "platform": "android", "android_serial": "LABSERIAL"}]`
	const nowIOS = `[{"alias": "Fold", "platform": "ios", "ios_uuid": "00008103-001122334455667A"}]`
	// Round 2: an entry whose alias is the pinned serial, listed first,
	// used to win the lookup of that serial.
	const aliasIsSerial = `[
  {"alias": "FOLDSERIAL", "platform": "android", "android_serial": "LABSERIAL"},
  {"alias": "Fold", "platform": "android", "android_serial": "FOLDSERIAL"}
]`
	root := t.TempDir()
	apk := writeAPK(t, root, "app-1.apk", time.Now().Add(-time.Hour))
	for verb, params := range map[string]map[string]string{
		"install": {"install": apk},
		"launch":  {"launch": appName},
	} {
		for name, edit := range map[string]string{"alias re-pointed at another serial": swapped, "alias removed": removed, "alias now another platform": nowIOS, "another entry takes the serial as its alias": aliasIsSerial} {
			t.Run(verb+"/"+name, func(t *testing.T) {
				h, ad := newInUseHandler(t)
				h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
				ad.set(asleep, nil)
				c := &touched{}
				recordCalls(ad, c)
				a := pending.Action{ID: "pa-race", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android", Script: pendingShorthand, Params: params}

				release := holdGate(t, h, "Fold")
				errc := make(chan error, 1)
				go func() { _, err := h.RunPendingAction(context.Background(), a); errc <- err }()
				waitQueued(t, h, "android", "FOLDSERIAL", 2)
				writeInventory(t, edit) // the inventory changes while the action waits
				release()

				err := <-errc
				if err == nil || !strings.Contains(err.Error(), "not touching it") {
					t.Fatalf("the action went ahead after its alias changed: err=%v calls=%v", err, c.all())
				}
				if calls := c.all(); len(calls) != 0 {
					t.Fatalf("a device was touched after the alias changed: %v", calls)
				}
			})
		}
		// With the inventory left alone the same action acts, on the
		// pinned serial.
		t.Run(verb+"/unchanged", func(t *testing.T) {
			h, ad := newInUseHandler(t)
			h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
			ad.set(asleep, nil)
			c := &touched{}
			recordCalls(ad, c)
			a := pending.Action{ID: "pa-ok", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android", Script: pendingShorthand, Params: params}
			release := holdGate(t, h, "Fold")
			errc := make(chan error, 1)
			go func() { _, err := h.RunPendingAction(context.Background(), a); errc <- err }()
			waitQueued(t, h, "android", "FOLDSERIAL", 2)
			release()
			if err := <-errc; err != nil {
				t.Fatalf("the unchanged action failed: %v", err)
			}
			calls := c.all()
			if len(calls) == 0 {
				t.Fatal("the action did nothing")
			}
			for _, call := range calls {
				if !strings.HasSuffix(call, " FOLDSERIAL") {
					t.Fatalf("an adapter call left the pinned device: %v", calls)
				}
			}
		})
	}
}

// Finding 1, without a race: an action never runs on what its alias means
// now when that differs from what it was pinned to.
func TestActionRefusesADeviceWhoseAliasNowMeansAnotherDevice(t *testing.T) {
	h, ad := newInUseHandler(t)
	c := &touched{}
	recordCalls(ad, c)
	run := func(deviceID string) error {
		a := pending.Action{ID: "order-so-x", Device: "Fold", DeviceID: deviceID, Platform: "android",
			Script: pendingShorthand, Params: map[string]string{"launch": appName}}
		_, err := h.RunPendingAction(context.Background(), a)
		return err
	}
	if err := run("FOLDSERIAL"); err != nil || len(c.all()) != 1 {
		t.Fatalf("the named hardware was refused: %v calls=%v", err, c.all())
	}
	// The ASUS's serial: the alias "Fold" has been re-pointed since the order was made.
	err := run("T1AIOC662722687")
	if err == nil || len(c.all()) != 1 || !strings.Contains(err.Error(), "different device") {
		t.Fatalf("the action went to the wrong device: %v calls=%v", err, c.all())
	}
}

// writeAPK writes a stand-in APK of appName, versionCode 7, built at built.
func writeAPK(t *testing.T, dir, name string, built time.Time) string {
	t.Helper()
	return writeAPKOf(t, dir, name, appName, "7", built)
}

func writeAPKOf(t *testing.T, dir, name, pkg, version string, built time.Time) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("apk "+pkg+" "+version+" "+name), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, built, built); err != nil {
		t.Fatal(err)
	}
	return p
}

// orderWorld is a handler with a real standing manager on the Fold, an
// adb stub and one build.
type orderWorld struct {
	h          *Handler
	ad         *activityAdapter
	m          *standing.Manager
	calls      *touched
	apk        string
	ordersPath string
	mu         sync.Mutex
	broadcast  int
	onWarn     func()
}

func newOrderWorld(t *testing.T) *orderWorld {
	t.Helper()
	w := &orderWorld{calls: &touched{}}
	w.h, w.ad = newInUseHandler(t)
	recordCalls(w.ad, w.calls)
	w.h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	if err := w.h.SetBuildLedger(filepath.Join(t.TempDir(), "ledger.json")); err != nil {
		t.Fatal(err)
	}
	w.apk = writeAPK(t, t.TempDir(), "app-1.apk", time.Now().Add(-time.Hour))
	restore := device.SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "am broadcast"):
			w.mu.Lock()
			w.broadcast++
			hook := w.onWarn
			w.mu.Unlock()
			if hook != nil {
				hook()
			}
			return []byte("Broadcast completed: result=0\n"), nil, nil
		case strings.Contains(joined, "dumpsys package"):
			return []byte("tz=+0000\npm=ok\nprobe=done\n"), nil, nil // the app is not installed
		}
		return nil, nil, nil
	})
	t.Cleanup(restore)
	old := t3ThreadSend
	t3ThreadSend = func(string, string) error { return nil }
	t.Cleanup(func() { t3ThreadSend = old })

	args := w.h.StandingArgs()
	w.ordersPath = filepath.Join(t.TempDir(), "orders.json")
	args.Path = w.ordersPath
	args.Interval = 20 * time.Millisecond
	args.Wait = func(context.Context, string, string) error { return nil }
	args.Ready = func(context.Context, string, string) (bool, string, error) { return true, "", nil }
	m, err := standing.Open(&args)
	if err != nil {
		t.Fatal(err)
	}
	w.m = m
	w.h.SetStanding(m)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return w
}

func (w *orderWorld) warned() int { w.mu.Lock(); defer w.mu.Unlock(); return w.broadcast }

func (w *orderWorld) request() standing.Request {
	return standing.Request{
		BundleID: appName, Devices: []standing.DeviceRef{{Alias: "Fold", Platform: "android", ID: "FOLDSERIAL"}},
		Source: standing.Source{Glob: w.apk}, Launch: false, T3Thread: "thread-1",
		Warn: &standing.Warn{Action: "com.example.app.ACTION_UPDATE_IMMINENT", Seconds: 0.05},
	}
}

func (w *orderWorld) status() standing.Status { return w.m.List()[0].Status["Fold"] }

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Finding 3. An idle order finds the owner away, takes the reservation
// and the gate and warns the app. The owner picks the phone up during the
// warning. Asked again after the warning, the install does not happen.
func TestOwnerReturningDuringTheWarnDefersTheInstall(t *testing.T) {
	w := newOrderWorld(t)
	w.ad.set(asleep, nil)
	w.mu.Lock()
	w.onWarn = func() { w.ad.set(idleFor(withForeground(awake, appName), time.Second), nil) }
	w.mu.Unlock()
	r := w.request() // when=idle
	if _, err := w.m.Add(r); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the warning", func() bool { return w.warned() > 0 })
	waitFor(t, "the deferral", func() bool { return w.status().State == standing.StateDeferred })
	time.Sleep(80 * time.Millisecond)
	if calls := w.calls.all(); len(calls) != 0 {
		t.Fatalf("the app was replaced under the owner's hands: %v", calls)
	}
	if d := w.status().Detail; !strings.Contains(d, "open on the screen") {
		t.Fatalf("detail = %q, want it to say the app is in front", d)
	}
	if _, held := w.h.reservations.Get("Fold"); held {
		t.Fatal("the deferred install kept its reservation")
	}
	// The owner puts it down again: the order installs.
	w.mu.Lock()
	w.onWarn = nil
	w.mu.Unlock()
	w.ad.set(asleep, nil)
	waitFor(t, "the install once the owner is away", func() bool { return len(w.calls.all()) == 1 })
	if calls := w.calls.all(); calls[0] != "install FOLDSERIAL" {
		t.Fatalf("calls = %v", calls)
	}
}

// Finding 3, the lease: someone leases the device after the check. The
// order does not queue behind them with a stale decision; it defers.
func TestOrderDefersBehindALeaseInsteadOfWaitingOnAStaleDecision(t *testing.T) {
	w := newOrderWorld(t)
	w.ad.set(asleep, nil)
	if _, err := w.h.reservations.Acquire("Fold", "office", time.Hour, "journeys"); err != nil {
		t.Fatal(err)
	}
	r := w.request()
	r.When = standing.WhenUsable
	if _, err := w.m.Add(r); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the deferral", func() bool { return w.status().State == standing.StateDeferred })
	if d := w.status().Detail; !strings.Contains(d, "leased") {
		t.Fatalf("detail = %q", d)
	}
	if len(w.calls.all()) != 0 {
		t.Fatal("installed on a leased device")
	}
}

// Finding 4. --adopt records the adopted build before the order exists.
// When the record cannot be written there is no order: one that could run
// first would install the build it was told is already there.
func TestAdoptIsRecordedBeforeTheOrderCanRun(t *testing.T) {
	w := newOrderWorld(t)
	w.ad.set(asleep, nil)
	args := map[string]any{"bundle_id": appName, "devices": []any{"Fold"}, "glob": w.apk, "when": "usable", "t3_thread": "t", "adopt": true}

	dir := filepath.Dir(w.h.ledger.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	r := dispatchJSON(t, w.h, "order_add", args)
	_ = os.Chmod(dir, 0o700)
	if !r.IsError || !strings.Contains(resultText(t, &r), "nothing registered") {
		t.Fatalf("order_add with an unwritable ledger: %s", resultText(t, &r))
	}
	if _, ok := w.h.ledger.last("FOLDSERIAL", appName); ok {
		t.Fatal("a record of the adopted build was left although nothing was registered")
	}
	if n := len(w.m.List()); n != 0 {
		t.Fatalf("%d order(s) registered although the adopted build was not recorded", n)
	}

	r = dispatchJSON(t, w.h, "order_add", args)
	if r.IsError {
		t.Fatalf("order_add: %s", resultText(t, &r))
	}
	if _, ok := w.h.ledger.last("FOLDSERIAL", appName); !ok {
		t.Fatal("the adopted build is not in the ledger")
	}
}

// Finding 2. A command source is refused at the verb, and one stored by
// an older daemon is never run.
func TestCommandSourcesAreRefusedAndNeverRun(t *testing.T) {
	w := newOrderWorld(t)
	marker := filepath.Join(t.TempDir(), "ran")
	cmd := "/usr/bin/touch " + marker
	r := dispatchJSON(t, w.h, "order_add", map[string]any{"bundle_id": appName, "devices": []any{"Fold"}, "command": cmd, "t3_thread": "t"})
	if !r.IsError || !strings.Contains(resultText(t, &r), "command sources are not accepted") {
		t.Fatalf("order_add with a command: %s", resultText(t, &r))
	}
	stored := standing.Order{BundleID: appName, Source: standing.Source{Command: cmd},
		Devices: []standing.DeviceRef{{Alias: "Fold", Platform: "android", ID: "FOLDSERIAL"}}}
	if _, err := w.h.resolveStandingBuild(context.Background(), stored); err == nil || !strings.Contains(err.Error(), "no longer runs") {
		t.Fatalf("a stored command order resolved: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the command ran")
	}
}

// Finding 6. The build is rewritten in place while it is being sent. The
// device must get the build that was decided on, whole, and the ledger
// must name that build, so the rewrite is installed by the next check
// instead of being recorded as already there.
func TestInstallSendsAnImmutableCopyAndRecordsWhatItSent(t *testing.T) {
	h, ad := newInUseHandler(t)
	snapDir := filepath.Join(t.TempDir(), "snap")
	h.SetSnapshotDir(snapDir)
	if err := h.SetBuildLedger(filepath.Join(t.TempDir(), "ledger.json")); err != nil {
		t.Fatal(err)
	}
	ad.set(device.Activity{ScreenOn: false}, nil)
	app := writeApp(t, t.TempDir(), "a", appName, time.Now().Add(-time.Hour))
	before, err := artifactFingerprint(app)
	if err != nil {
		t.Fatal(err)
	}
	plist := filepath.Join(app, "Info.plist")
	original, _ := os.ReadFile(plist)
	var sentPath string
	var sentBytes []byte
	ad.stubAdapter.installApp = func(id, path string) error {
		// The next build lands on top of this one mid-transfer.
		if err := os.WriteFile(plist, append(original, []byte("<!-- rebuilt -->")...), 0o644); err != nil {
			return err
		}
		sentPath = path
		sentBytes, _ = os.ReadFile(filepath.Join(path, "Info.plist"))
		return nil
	}
	const pad = "00008103-001122334455667A"
	a := pending.Action{ID: "pa-snap", Device: "Pad", DeviceID: pad, Platform: "ios",
		Script: pendingShorthand, Params: map[string]string{"install": app}}
	out, err := h.RunPendingAction(context.Background(), a)
	if err != nil {
		t.Fatalf("RunPendingAction: %v", err)
	}
	if sentPath == app || !strings.HasPrefix(sentPath, snapDir) {
		t.Fatalf("installed from %s, want a private copy under %s", sentPath, snapDir)
	}
	if string(sentBytes) != string(original) {
		t.Fatal("the bytes sent are not the build that was decided on")
	}
	e, ok := h.ledger.last(pad, appName)
	if !ok || e.Fingerprint != before || e.Path != app {
		t.Fatalf("ledger = %+v ok=%v, want the fingerprint of the build that was sent (%s)", e, ok, before)
	}
	if now, _ := artifactFingerprint(app); now == e.Fingerprint {
		t.Fatal("the test did not rebuild the app")
	}
	if left, _ := os.ReadDir(snapDir); len(left) != 0 {
		t.Fatalf("the copy was left behind: %v", left)
	}
	if !strings.Contains(out, "installed App.app on Pad") {
		t.Fatalf("output = %q, want the device named by its alias", out)
	}
}

// Finding 6, an install by path (no copy): a build that changes during
// the transfer is not recorded as anything.
func TestDirectInstallOfABuildThatChangedIsNotRecorded(t *testing.T) {
	h, ad := newInUseHandler(t)
	if err := h.SetBuildLedger(filepath.Join(t.TempDir(), "ledger.json")); err != nil {
		t.Fatal(err)
	}
	app := writeApp(t, t.TempDir(), "a", appName, time.Now().Add(-time.Hour))
	ad.stubAdapter.installApp = func(string, string) error {
		return os.WriteFile(filepath.Join(app, "Info.plist"), []byte("half a build"), 0o644)
	}
	installed, err := h.installOn(context.Background(), &installArgs{Adapter: ad, ID: "DEV", Path: app, BundleID: appName})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := h.ledger.last("DEV", appName); ok {
		t.Fatal("a build that changed under the transfer was recorded as installed")
	}
	if got := strings.Join(installed, " "); !strings.Contains(got, "not recorded") {
		t.Fatalf("the result does not say so: %q", got)
	}
}

// obbAdapter is an Android stub whose OBB push can fail.
type obbAdapter struct {
	*stubAdapter
	obbErr error
	// ledgerAtPush is whether the ledger already had the build when the
	// OBB push began.
	ledgerAtPush func() bool
	sawLedger    bool
}

func (a *obbAdapter) InstallExpansion(context.Context, string, string, []androidobb.File) ([]string, error) {
	a.sawLedger = a.ledgerAtPush()
	return nil, a.obbErr
}

// Finding 6. The ledger is written after every part is on the device, and
// an app whose expansion files did not arrive is not "installed".
func TestLedgerIsWrittenOnlyAfterEveryPart(t *testing.T) {
	h := newTestHandler(t)
	if err := h.SetBuildLedger(filepath.Join(t.TempDir(), "ledger.json")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	apk := writeAPK(t, dir, "game.apk", time.Now().Add(-time.Hour))
	if err := os.WriteFile(filepath.Join(dir, "game.main.obb"), []byte("obb"), 0o644); err != nil {
		t.Fatal(err)
	}
	ad := &obbAdapter{stubAdapter: &stubAdapter{}, obbErr: errors.New("device not connected")}
	ad.ledgerAtPush = func() bool { _, ok := h.ledger.last("DEV", appName); return ok }
	_, err := h.installOn(context.Background(), &installArgs{Adapter: ad, ID: "DEV", Path: apk, BundleID: appName})
	if err == nil || !strings.Contains(err.Error(), "OBB push failed") {
		t.Fatalf("err = %v", err)
	}
	if ad.sawLedger {
		t.Fatal("the ledger named the build before its OBB was pushed")
	}
	e, ok := h.ledger.last("DEV", appName)
	if !ok || !e.Incomplete {
		t.Fatalf("ledger = %+v ok=%v, want an incomplete install", e, ok)
	}
	if l, _ := h.lastInstalled(standing.DeviceRef{ID: "DEV"}, appName); !l.Incomplete {
		t.Fatal("the order does not learn the install was incomplete")
	}
	ad.obbErr = nil
	if _, err := h.installOn(context.Background(), &installArgs{Adapter: ad, ID: "DEV", Path: apk, BundleID: appName}); err != nil {
		t.Fatal(err)
	}
	if e, _ := h.ledger.last("DEV", appName); e.Incomplete {
		t.Fatal("a complete install is still marked incomplete")
	}
}

// Finding 6: a build that was written a moment ago is given time to
// settle before it is copied.
func TestSnapshotWaitsForABuildToSettle(t *testing.T) {
	h := newTestHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	app := writeApp(t, t.TempDir(), "a", appName, time.Now())
	start := time.Now()
	snap, err := h.snapshotBuild(context.Background(), app, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.dropSnapshot(snap)
	if waited := time.Since(start); waited < buildSettle-200*time.Millisecond {
		t.Fatalf("copied a build written %v ago, want it left to settle for %v", waited, buildSettle)
	}
}

// Finding 9. A ledger that cannot be decoded is not silently an empty
// one: the error is returned, and the file is kept aside, not overwritten.
func TestUnreadableLedgerIsReportedAndKept(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "installed-builds.json")
	if err := os.WriteFile(path, []byte(`{"DEV|app": {"fingerprint": `), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t)
	err := h.SetBuildLedger(path)
	if err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("SetBuildLedger on a corrupt file: %v", err)
	}
	kept, _ := filepath.Glob(path + ".corrupt-*")
	if len(kept) != 1 {
		t.Fatalf("the corrupt ledger was not kept aside: %v", kept)
	}
	// A write that fails is returned, and the entry still holds in memory
	// so the same build is not installed again.
	app := writeApp(t, t.TempDir(), "a", appName, time.Now().Add(-time.Hour))
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := h.ledger.note("DEV", appName, app); err == nil {
		t.Fatal("a ledger write that failed returned no error")
	}
	if _, ok := h.ledger.last("DEV", appName); !ok {
		t.Fatal("the entry was dropped from memory when the write failed")
	}
}

// Finding 11. The action's deadline covers the wait for the device's
// reservation: it does not sit behind another owner past its expiry.
func TestReservationWaitEndsAtTheActionsDeadline(t *testing.T) {
	h, ad := newInUseHandler(t)
	c := &touched{}
	recordCalls(ad, c)
	if _, err := h.reservations.Acquire("Fold", "office", time.Hour, "journeys"); err != nil {
		t.Fatal(err)
	}
	a := pending.Action{ID: "pa-ttl", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android",
		Script: pendingShorthand, Params: map[string]string{"launch": appName}, ExpiresAt: time.Now().Add(150 * time.Millisecond)}
	start := time.Now()
	_, err := h.RunPendingAction(context.Background(), a)
	var expired *pending.Expired
	if !errors.As(err, &expired) || !strings.Contains(expired.Reason, "leased") {
		t.Fatalf("err = %v, want an expiry that names the lease", err)
	}
	if waited := time.Since(start); waited > 3*time.Second {
		t.Fatalf("waited %v behind the lease, past the deadline", waited)
	}
	if len(c.all()) != 0 {
		t.Fatalf("ran after it expired: %v", c.all())
	}
}

// Finding 10, at the verb: the order order_add returns can be encoded
// while the watcher works (run with -race).
func TestOrderAddResultIsNotSharedWithTheWatcher(t *testing.T) {
	w := newOrderWorld(t)
	w.ad.set(asleep, nil)
	r := w.request()
	r.When = standing.WhenUsable
	o, err := w.m.Add(r)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := json.Marshal(o); err != nil {
			t.Fatal(err)
		}
	}
}

// Finding 8, the other side: a relaunch after the app was replaced in
// front waits out the moment in which Android reports nothing in front,
// and then needs the launcher (or the app) there like any other launch.
func TestRelaunchWaitsForTheDeviceToSayWhatIsInFront(t *testing.T) {
	h, ad := newInUseHandler(t)
	ad.set(unknownForeground(awake), nil)
	go func() {
		time.Sleep(400 * time.Millisecond)
		ad.set(awake, nil) // the launcher comes to the front
	}()
	if why := h.relaunchBlocker(context.Background(), foldTarget, appName); why != "" {
		t.Fatalf("relaunch blocked although the launcher came to the front: %q", why)
	}
	ad.set(unknownForeground(awake), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if why := h.relaunchBlocker(ctx, foldTarget, appName); why != launchUnknown {
		t.Fatalf("relaunch with no evidence of what is in front: %q", why)
	}
}

// --- round 2: the review of 71315d9e..3b23d6bc ------------------------------

// ctxInstaller is an Android stub whose install ends with its context,
// as adb's does.
type ctxInstaller struct {
	*activityAdapter
	started chan struct{}
	ended   chan error
}

func (a *ctxInstaller) InstallAppContext(ctx context.Context, id, path string) error {
	close(a.started)
	<-ctx.Done()
	a.ended <- ctx.Err()
	return ctx.Err()
}

// P0.1. The owner comes back while the build is being prepared: a build
// written a moment ago is left to settle (the real two seconds) before
// it is copied. Nothing decided before that wait may be acted on after
// it: no warning is sent and the app is not replaced.
func TestOwnerReturningWhileTheBuildSettlesIsNotInstalledOver(t *testing.T) {
	w := newOrderWorld(t)
	w.ad.set(asleep, nil)
	// The build lands now; the order sees it at once and has to let it settle.
	now := time.Now()
	if err := os.Chtimes(w.apk, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := w.m.Add(w.request()); err != nil { // when=idle
		t.Fatal(err)
	}
	waitFor(t, "the order to start on the build", func() bool { return w.status().State == standing.StateInstall })
	// Part-way through the settle wait the owner picks the phone up, in the app.
	time.Sleep(buildSettle / 4)
	w.ad.set(idleFor(withForeground(awake, appName), time.Second), nil)
	waitFor(t, "the deferral", func() bool { return w.status().State == standing.StateDeferred })
	time.Sleep(200 * time.Millisecond)
	if n := w.warned(); n != 0 {
		t.Fatalf("the app was warned %d time(s) of a replacement that must not happen", n)
	}
	if calls := w.calls.all(); len(calls) != 0 {
		t.Fatalf("the app was replaced under the owner's hands: %v", calls)
	}
	if d := w.status().Detail; !strings.Contains(d, "open on the screen") {
		t.Fatalf("detail = %q", d)
	}
}

// P0.1, the same window for a pending action with when=idle: it goes
// back to waiting, having touched nothing.
func TestIdleActionWhoseOwnerReturnsWhileTheBuildSettlesGoesBackToWaiting(t *testing.T) {
	h, ad := newInUseHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	c := &touched{}
	recordCalls(ad, c)
	ad.set(asleep, nil)
	apk := writeAPK(t, t.TempDir(), "app-1.apk", time.Now())
	go func() {
		time.Sleep(buildSettle / 4)
		ad.set(idleFor(withForeground(awake, appName), time.Second), nil)
	}()
	a := pending.Action{ID: "pa-settle", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android", When: pending.WhenIdle,
		Script: pendingShorthand, Params: map[string]string{"install": apk}}
	_, err := h.RunPendingAction(context.Background(), a)
	var notYet *pending.NotYet
	if !errors.As(err, &notYet) || !strings.Contains(notYet.Reason, "open on the screen") {
		t.Fatalf("err = %v, want the action sent back to waiting because the app is in front", err)
	}
	if calls := c.all(); len(calls) != 0 {
		t.Fatalf("the device was touched: %v", calls)
	}
}

// P0.3, interactive verbs. A verb that waited for the device's gate does
// not act on what its reference has come to mean meanwhile, and a
// reference that is one entry's alias and another's id names no device.
func TestInteractiveVerbDoesNotFollowAReferenceThatChangedWhileItWaited(t *testing.T) {
	h, ad := newInUseHandler(t)
	c := &touched{}
	recordCalls(ad, c)
	release := holdGate(t, h, "Fold")
	done := make(chan callToolResultForTest, 1)
	go func() {
		done <- dispatchJSON(t, h, "launch_app", map[string]any{"device": "Fold", "bundle_id": appName})
	}()
	waitQueued(t, h, "android", "FOLDSERIAL", 2)
	writeInventory(t, `[
  {"alias": "Fold", "platform": "android", "android_serial": "LABSERIAL"},
  {"alias": "Lab", "platform": "android", "android_serial": "FOLDSERIAL"}
]`)
	release()
	r := <-done
	if !r.IsError || !strings.Contains(resultText(t, &r), "no longer does") {
		t.Fatalf("launch_app followed the edited alias: %s calls=%v", resultText(t, &r), c.all())
	}
	if calls := c.all(); len(calls) != 0 {
		t.Fatalf("a device was touched: %v", calls)
	}

	writeInventory(t, `[
  {"alias": "FOLDSERIAL", "platform": "android", "android_serial": "LABSERIAL"},
  {"alias": "Fold", "platform": "android", "android_serial": "FOLDSERIAL"}
]`)
	r = dispatchJSON(t, h, "launch_app", map[string]any{"device": "FOLDSERIAL", "bundle_id": appName})
	if !r.IsError || !strings.Contains(resultText(t, &r), "ambiguous") {
		t.Fatalf("an alias equal to another device's serial resolved: %s calls=%v", resultText(t, &r), c.all())
	}
	if calls := c.all(); len(calls) != 0 {
		t.Fatalf("a device was touched through an ambiguous reference: %v", calls)
	}
}

// P1.4. The copy is what says which app and version is being installed.
// A build read as one app whose bytes are another is not installed.
func TestTheCopyNamesTheAppFromItsOwnBytes(t *testing.T) {
	h := newTestHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	dir := t.TempDir()
	apk := writeAPKOf(t, dir, "app.apk", "com.example.other", "9", time.Now().Add(-time.Hour))
	// The build was read, at this fingerprint, as com.example.app 7.
	b, err := identifyBuild(apk, nil)
	if err != nil {
		t.Fatal(err)
	}
	identityCache.mu.Lock()
	identityCache.m[b.Fingerprint] = buildIdentity{BundleID: appName, VersionCode: "7"}
	identityCache.mu.Unlock()
	if _, err := h.snapshotBuild(context.Background(), apk, nil); err == nil || !strings.Contains(err.Error(), "the copy says it is com.example.other") {
		t.Fatalf("a copy whose bytes are another app was accepted: %v", err)
	}
}

// P1.4. An order's install is refused when the copy is not the app and
// version the order decided on.
func TestInstallIsRefusedWhenTheCopyIsNotTheBuildThatWasChecked(t *testing.T) {
	h, ad := newInUseHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	c := &touched{}
	recordCalls(ad, c)
	ad.set(asleep, nil)
	apk := writeAPKOf(t, t.TempDir(), "app.apk", appName, "8", time.Now().Add(-time.Hour))
	a := pending.Action{ID: "order-x", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android", Script: pendingShorthand, Params: map[string]string{"install": apk}}
	_, err := h.runAction(context.Background(), a, &actionRunArgs{BundleID: appName, Version: "7"})
	if err == nil || !strings.Contains(err.Error(), "not the com.example.app version \"7\" that was checked") {
		t.Fatalf("err = %v", err)
	}
	// And an action that installs one app and launches another is refused.
	a.Params["launch"] = "com.example.other"
	if _, err := h.RunPendingAction(context.Background(), a); err == nil || !strings.Contains(err.Error(), "one app") {
		t.Fatalf("err = %v", err)
	}
	if calls := c.all(); len(calls) != 0 {
		t.Fatalf("the device was touched: %v", calls)
	}
}

// P1.4. A link that leaves the build is not copied as a link: the copy
// would point at files that can still change. Links inside the build
// (a framework's Versions/Current) are kept.
func TestBuildWithALinkThatLeavesItIsRefused(t *testing.T) {
	h := newTestHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	old := time.Now().Add(-time.Hour)
	app := writeApp(t, t.TempDir(), "a", appName, old)
	if err := os.MkdirAll(filepath.Join(app, "Frameworks", "X.framework", "Versions", "A"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("A", filepath.Join(app, "Frameworks", "X.framework", "Versions", "Current")); err != nil {
		t.Fatal(err)
	}
	age := func() {
		_ = filepath.Walk(app, func(p string, info os.FileInfo, err error) error {
			if err == nil && info.Mode()&os.ModeSymlink == 0 {
				_ = os.Chtimes(p, old, old)
			}
			return nil
		})
	}
	age()
	snap, err := h.snapshotBuild(context.Background(), app, nil)
	if err != nil {
		t.Fatalf("a build with a link inside itself was refused: %v", err)
	}
	if link, err := os.Readlink(filepath.Join(snap.Path, "Frameworks", "X.framework", "Versions", "Current")); err != nil || link != "A" {
		t.Fatalf("the inner link was not kept: %q %v", link, err)
	}
	h.dropSnapshot(snap)

	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"absolute": outside, "climbing out": "../../outside"} {
		link := filepath.Join(app, "escape")
		_ = os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		age()
		if _, err := h.snapshotBuild(context.Background(), app, nil); err == nil || !strings.Contains(err.Error(), "outside the build") {
			t.Fatalf("%s link: %v, want the build refused", name, err)
		}
	}
}

// P1.5. An OBB is part of the build: one that arrives late or is rebuilt
// makes it a different build, built when its newest part was.
func TestALateOrRebuiltOBBIsADifferentBuild(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	apk := writeAPK(t, dir, "game.apk", old)
	alone, err := identifyBuild(apk, nil)
	if err != nil {
		t.Fatal(err)
	}
	obb := filepath.Join(dir, "game.main.obb")
	if err := os.WriteFile(obb, []byte("obb"), 0o644); err != nil {
		t.Fatal(err)
	}
	later := old.Add(time.Hour)
	if err := os.Chtimes(obb, later, later); err != nil {
		t.Fatal(err)
	}
	with, err := identifyBuild(apk, nil)
	if err != nil {
		t.Fatal(err)
	}
	if with.Fingerprint == alone.Fingerprint {
		t.Fatal("an OBB that arrived after the APK did not change the build's identity")
	}
	if !with.BuiltAt.Equal(later) {
		t.Fatalf("built at %v, want the OBB's time %v", with.BuiltAt, later)
	}
	if err := os.WriteFile(obb, []byte("obb rebuilt"), 0o644); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := identifyBuild(apk, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt.Fingerprint == with.Fingerprint {
		t.Fatal("a rebuilt OBB did not change the build's identity")
	}
	// And the order sees it: its build is newer.
	o := standing.Order{BundleID: appName, Source: standing.Source{Glob: filepath.Join(dir, "*.apk")},
		Devices: []standing.DeviceRef{{Alias: "Fold", Platform: "android", ID: "FOLDSERIAL"}}}
	b, err := (&Handler{}).resolveStandingBuild(context.Background(), o)
	if err != nil || b.Fingerprint != rebuilt.Fingerprint {
		t.Fatalf("order build = %+v err=%v, want the fingerprint with the OBB", b, err)
	}
}

// P1.7. An action whose deadline has passed takes nothing, even when the
// device is free.
func TestExpiredActionTakesNothing(t *testing.T) {
	h, ad := newInUseHandler(t)
	c := &touched{}
	recordCalls(ad, c)
	a := pending.Action{ID: "pa-late", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android",
		Script: pendingShorthand, Params: map[string]string{"launch": appName}, ExpiresAt: time.Now().Add(-time.Second)}
	_, err := h.RunPendingAction(context.Background(), a)
	var expired *pending.Expired
	if !errors.As(err, &expired) {
		t.Fatalf("err = %v, want an expiry", err)
	}
	if _, held := h.reservations.Get("Fold"); held || len(c.all()) != 0 {
		t.Fatalf("an expired action took the device: calls=%v", c.all())
	}
}

// P1.7. A run that resumes after the daemon stopped does not open the
// app again, and a launch that cannot be recorded first is not sent.
func TestLaunchIsSentAtMostOnce(t *testing.T) {
	h, ad := newInUseHandler(t)
	c := &touched{}
	recordCalls(ad, c)
	ad.set(awake, nil)
	a := pending.Action{ID: "pa-resume", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android",
		Script: pendingShorthand, Params: map[string]string{"launch": appName}, Steps: []string{stepLaunch}}
	out, err := h.RunPendingAction(context.Background(), a)
	if err != nil || !strings.Contains(out, "not launched again") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	a.Steps = nil
	_, err = h.runAction(context.Background(), a, &actionRunArgs{Mark: func(string) error { return errors.New("disk full") }})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v, want the launch withheld because it could not be recorded", err)
	}
	if calls := c.all(); len(calls) != 0 {
		t.Fatalf("the app was opened: %v", calls)
	}
	// Recorded, then sent, once.
	var marked []string
	if _, err := h.runAction(context.Background(), a, &actionRunArgs{Mark: func(s string) error {
		if len(c.all()) != 0 {
			t.Error("the launch was sent before it was recorded")
		}
		marked = append(marked, s)
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	if calls := c.all(); len(calls) != 1 || calls[0] != "launch FOLDSERIAL" || len(marked) != 1 || marked[0] != stepLaunch {
		t.Fatalf("calls=%v marked=%v", calls, marked)
	}
}

// P1.8. Removing an order abandons the transfer under way: the adapter's
// install runs under the order's context.
func TestRemovingAnOrderAbortsTheTransferUnderWay(t *testing.T) {
	w := newOrderWorld(t)
	w.ad.set(asleep, nil)
	inst := &ctxInstaller{activityAdapter: w.ad, started: make(chan struct{}), ended: make(chan error, 1)}
	w.h.android = inst
	r := w.request()
	r.When, r.Warn = standing.WhenUsable, nil
	o, err := w.m.Add(r)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-inst.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the install never started")
	}
	if _, err := w.m.Remove(o.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-inst.ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the transfer ended with %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("removing the order did not abandon the transfer")
	}
	if _, ok := w.h.ledger.last("FOLDSERIAL", appName); ok {
		t.Fatal("an abandoned transfer was recorded as an install")
	}
}

// P2.10. An adopt leaves no record when the order is not registered.
func TestAdoptLeavesNoRecordWhenTheOrderIsNotRegistered(t *testing.T) {
	w := newOrderWorld(t)
	w.ad.set(asleep, nil)
	args := map[string]any{"bundle_id": appName, "devices": []any{"Fold"}, "glob": w.apk, "when": "usable", "t3_thread": "t", "adopt": true}
	// The order cannot be saved; the ledger can.
	ordersDir := filepath.Dir(w.ordersPath)
	if err := os.Chmod(ordersDir, 0o500); err != nil {
		t.Fatal(err)
	}
	r := dispatchJSON(t, w.h, "order_add", args)
	_ = os.Chmod(ordersDir, 0o700)
	if !r.IsError || !strings.Contains(resultText(t, &r), "not registered") {
		t.Fatalf("order_add with an unwritable order store: %s", resultText(t, &r))
	}
	if _, ok := w.h.ledger.last("FOLDSERIAL", appName); ok {
		t.Fatal("the adopted build stayed in the ledger although the order was not registered")
	}
	// An order that is refused for a reason of its own records nothing either.
	if _, err := w.m.Add(w.request()); err != nil {
		t.Fatal(err)
	}
	r = dispatchJSON(t, w.h, "order_add", args) // one order per app per platform
	if !r.IsError {
		t.Fatalf("a second order was registered: %s", resultText(t, &r))
	}
	if _, ok := w.h.ledger.last("FOLDSERIAL", appName); ok {
		t.Fatal("a refused order adopted a build")
	}
}

// P2.11. Nothing unattended runs without the reservation store.
func TestNothingUnattendedRunsWithoutReservations(t *testing.T) {
	h, ad := newInUseHandler(t)
	c := &touched{}
	recordCalls(ad, c)
	h.reservations = nil
	a := pending.Action{ID: "pa-nores", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android",
		Script: pendingShorthand, Params: map[string]string{"launch": appName}}
	if _, err := h.RunPendingAction(context.Background(), a); err == nil || !strings.Contains(err.Error(), "no reservation store") {
		t.Fatalf("err = %v", err)
	}
	if len(c.all()) != 0 {
		t.Fatalf("ran without reservations: %v", c.all())
	}
}

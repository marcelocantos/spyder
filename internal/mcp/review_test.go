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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/androidobb"
	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/goios"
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
		case strings.Contains(joined, "pidof"):
			return []byte("RUNNING\n"), nil, nil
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
	installed, err := h.installOn(device.WithInteractive(t.Context()), &installArgs{Adapter: ad, ID: "DEV", Path: app, BundleID: appName})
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
	_, err := h.installOn(device.WithInteractive(t.Context()), &installArgs{Adapter: ad, ID: "DEV", Path: apk, BundleID: appName})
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
	if _, err := h.installOn(device.WithInteractive(t.Context()), &installArgs{Adapter: ad, ID: "DEV", Path: apk, BundleID: appName}); err != nil {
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
	if why := h.relaunchBlocker(context.Background(), foldTarget, appName, time.Time{}); why != "" {
		t.Fatalf("relaunch blocked although the launcher came to the front: %q", why)
	}
	ad.set(unknownForeground(awake), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if why := h.relaunchBlocker(ctx, foldTarget, appName, time.Time{}); why != launchUnknown {
		t.Fatalf("relaunch with no evidence of what is in front: %q", why)
	}
}

// --- round 2: the review of 71315d9e..3b23d6bc ------------------------------

// Use the same single-call adapter boundary as any unstaged provider.
type testTransfer struct {
	device.Adapter
	submit func() error
}

func (a testTransfer) InstallApp(string, string) error { return a.submit() }

// ctxInstaller is an Android stub whose install ends with its context,
// as adb's does.
type ctxInstaller struct {
	*activityAdapter
	started chan struct{}
	ended   chan error
}

func (a *ctxInstaller) StageInstall(ctx context.Context, id, path string) (device.Staged, error) {
	return device.StageInstall(ctx, testTransfer{a, func() error {
		close(a.started)
		<-ctx.Done()
		a.ended <- ctx.Err()
		return ctx.Err()
	}}, id, path)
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
		if _, err := h.snapshotBuild(context.Background(), app, nil); err == nil || !strings.Contains(err.Error(), "is a symbolic link to") {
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
		if s == stepLaunchPrepared && len(c.all()) != 0 {
			t.Error("the launch was sent before it was recorded")
		}
		marked = append(marked, s)
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	if calls := c.all(); len(calls) != 1 || calls[0] != "launch FOLDSERIAL" || len(marked) != 2 || marked[0] != stepLaunchPrepared || marked[1] != stepLaunch {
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

// --- round 3: the review of 3b23d6bc..6015bd37 ------------------------------

// stagedInstaller is an Android stub whose install has a preparation
// apart from its submission, as the real adapter's has.
type stagedInstaller struct {
	*activityAdapter
	calls *touched
	// prepare runs as the device preparation.
	prepare func(ctx context.Context) error
}

func (a *stagedInstaller) StageInstall(ctx context.Context, id, path string) (device.Staged, error) {
	a.calls.add("prepare " + id)
	if a.prepare != nil {
		if err := a.prepare(ctx); err != nil {
			return device.Staged{}, err
		}
	}
	return device.StageInstall(ctx, testTransfer{a, func() error { a.calls.add("install " + id); return nil }}, id, path)
}

// The test doubles stage like the real adapters; if an interface drifts,
// this stops compiling instead of the doubles quietly falling back.
var (
	_ device.InstallStager = (*stagedInstaller)(nil)
	_ device.InstallStager = (*ctxInstaller)(nil)
	_ device.InstallStager = (*device.AndroidAdapter)(nil)
	_ device.InstallStager = (*device.IOSAdapter)(nil)
	_ device.LaunchStager  = (*device.AndroidAdapter)(nil)
	_ device.LaunchStager  = (*device.IOSAdapter)(nil)
)

func installs(c *touched) int {
	n := 0
	for _, call := range c.all() {
		if strings.HasPrefix(call, "install ") {
			n++
		}
	}
	return n
}

// 1. The device preparation an install does (on Android, three settings
// writes) comes before the last presence check, not after it. The owner
// comes back while the preparation stalls: the install is not submitted.
func TestOwnerReturningWhileThePreparationStallsIsNotInstalledOver(t *testing.T) {
	w := newOrderWorld(t)
	w.ad.set(asleep, nil)
	staged := &stagedInstaller{activityAdapter: w.ad, calls: w.calls}
	preparing := make(chan struct{})
	staged.prepare = func(ctx context.Context) error {
		close(preparing)
		// The settings writes hang; meanwhile the owner picks the phone up.
		w.ad.set(idleFor(withForeground(awake, appName), time.Second), nil)
		return ctx.Err()
	}
	w.h.android = staged
	r := w.request()
	r.Warn = nil // when=idle
	if _, err := w.m.Add(r); err != nil {
		t.Fatal(err)
	}
	<-preparing
	waitFor(t, "the deferral", func() bool { return w.status().State == standing.StateDeferred })
	time.Sleep(100 * time.Millisecond)
	if n := installs(w.calls); n != 0 {
		t.Fatalf("the install was submitted after the owner came back during the preparation: %v", w.calls.all())
	}
}

// 1. Cancelling during a stalled preparation ends it, and nothing is
// installed: the real adapter's preparation runs under the caller's
// context, and its submission is `adb install` and nothing else.
func TestAndroidInstallPreparationIsCancellableAndTheSubmissionIsOneOperation(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	stall := true
	restore := device.SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		mu.Lock()
		calls = append(calls, strings.Join(args, " "))
		hang := stall && len(args) > 3 && args[3] == "settings"
		mu.Unlock()
		if hang {
			<-ctx.Done()
			return nil, nil, ctx.Err()
		}
		return []byte("Success\n"), nil, nil
	})
	defer restore()
	a := device.NewAndroidAdapter()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := a.StageInstall(device.WithInteractive(ctx), "SERIAL", "/x.apk"); done <- err }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled preparation reported success")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a stalled preparation ignored its cancellation")
	}
	mu.Lock()
	for _, c := range calls {
		if strings.Contains(c, " install -r ") {
			t.Fatalf("an install was issued: %v", calls)
		}
	}
	calls, stall = nil, false
	mu.Unlock()

	prepared := 0
	err := device.Mutate(context.Background(), "SERIAL", "install", func(context.Context) error {
		mu.Lock()
		prepared = len(calls)
		mu.Unlock()
		return nil
	}, func(ctx context.Context) (device.Staged, error) { return a.StageInstall(ctx, "SERIAL", "/x.apk") })
	if err != nil {
		t.Fatal(err)
	}
	if prepared == 0 {
		t.Fatal("the preparation did nothing; the test does not see it")
	}
	mu.Lock()
	defer mu.Unlock()
	// The build was transferred in the preparation, before the last
	// guard; the submission is the install of that staged copy alone.
	pushed := false
	for _, c := range calls[:prepared] {
		pushed = pushed || strings.HasPrefix(c, "-s SERIAL push /x.apk /data/local/tmp/spyder-")
	}
	if after := calls[prepared:]; !pushed || len(after) != 1 || !strings.HasPrefix(after[0], "-s SERIAL shell pm install -r /data/local/tmp/spyder-") {
		t.Fatalf("prepared %v, then submitted %v; want the transfer before the last check and the install alone after it", calls[:prepared], after)
	}
}

// 2. A launch by an action that waited for the owner to be away needs
// the owner still away and the launcher (or the app) in front, on a lab
// device as on a personal one, and with no guard in its parameters.
func TestIdleLaunchNeedsTheOwnerAwayOnEveryDevice(t *testing.T) {
	lab := deviceTarget{Alias: "Lab", Platform: "android", ID: "LABSERIAL"}
	for _, c := range []struct {
		name     string
		act      device.Activity
		launched bool
	}{
		{"someone is in another app", idleFor(withForeground(awake, "com.other"), 5*time.Minute), false},
		{"at home, touched a moment ago", idleFor(awake, 2*time.Second), false},
		{"the device cannot say what is in front", idleFor(unknownForeground(awake), 5*time.Minute), false},
		{"locked: nothing to open it over", asleep, false},
		{"at home, untouched for five minutes", idleFor(awake, 5*time.Minute), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ad := newInUseHandler(t)
			calls := &touched{}
			recordCalls(ad, calls)
			ad.set(c.act, nil)
			a := pending.Action{ID: "pa-lab", Device: lab.Alias, DeviceID: lab.ID, Platform: "android", When: pending.WhenIdle,
				Script: pendingShorthand, Params: map[string]string{"launch": appName}} // no launch guard: a lab device
			out, err := h.RunPendingAction(context.Background(), a)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(calls.all()) == 1; got != c.launched {
				t.Fatalf("launched=%v, want %v (output %q)", got, c.launched, out)
			}
			if !c.launched && !strings.Contains(out, "not launched") {
				t.Fatalf("output does not say why: %q", out)
			}
		})
	}
}

// 2. The owner comes back while the build is being transferred. The app
// has been replaced; it is not then opened over what they are doing.
func TestOwnerReturningDuringTheTransferIsNotLaunchedOver(t *testing.T) {
	h, ad := newInUseHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	calls := &touched{}
	recordCalls(ad, calls)
	ad.set(idleFor(awake, 5*time.Minute), nil)
	ad.stubAdapter.installApp = func(id, path string) error {
		calls.add("install " + id)
		ad.set(idleFor(withForeground(awake, "com.android.settings"), time.Second), nil) // mid-transfer
		return nil
	}
	apk := writeAPK(t, t.TempDir(), "app-1.apk", time.Now().Add(-time.Hour))
	a := pending.Action{ID: "pa-xfer", Device: "Lab", DeviceID: "LABSERIAL", Platform: "android", When: pending.WhenIdle,
		Script: pendingShorthand, Params: map[string]string{"install": apk, "launch": appName}}
	out, err := h.RunPendingAction(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if got := calls.all(); len(got) != 1 || got[0] != "install LABSERIAL" {
		t.Fatalf("calls = %v, want the install and no launch", got)
	}
	if !strings.Contains(out, "not launched") {
		t.Fatalf("output = %q", out)
	}
}

// 2. The owner comes back while the action waits for the device's gate:
// nothing is installed and nothing launched; the action waits again.
func TestOwnerReturningDuringTheGateWaitSendsAnIdleLaunchBackToWaiting(t *testing.T) {
	h, ad := newInUseHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	calls := &touched{}
	recordCalls(ad, calls)
	ad.set(idleFor(awake, 5*time.Minute), nil)
	apk := writeAPK(t, t.TempDir(), "app-1.apk", time.Now().Add(-time.Hour))
	a := pending.Action{ID: "pa-gate", Device: "Lab", DeviceID: "LABSERIAL", Platform: "android", When: pending.WhenIdle,
		Script: pendingShorthand, Params: map[string]string{"install": apk, "launch": appName}}
	release := holdGate(t, h, "Lab")
	errc := make(chan error, 1)
	go func() { _, err := h.RunPendingAction(context.Background(), a); errc <- err }()
	waitQueued(t, h, "android", "LABSERIAL", 2)
	ad.set(idleFor(awake, time.Second), nil)
	release()
	var notYet *pending.NotYet
	if err := <-errc; !errors.As(err, &notYet) {
		t.Fatalf("err = %v, want the action sent back to waiting", err)
	}
	if got := calls.all(); len(got) != 0 {
		t.Fatalf("the device was touched: %v", got)
	}
}

// 3. Removing an order while the launch is still setting up the app
// channel (its USB reverse) stops the launch: the context reaches the
// launch, and the last check comes after the setup.
func TestRemovingAnOrderDuringChannelSetupDoesNotLaunch(t *testing.T) {
	w := newOrderWorld(t)
	w.ad.set(awake, nil) // unlocked, at home: a launch would be allowed
	w.h.appChannel = appchannel.NewManager()
	reached, let := make(chan struct{}), make(chan struct{})
	var once sync.Once
	oldReverse := reverseAppChannel
	t.Cleanup(func() { reverseAppChannel = oldReverse })
	removed := make(chan struct{})
	reverseAppChannel = func(context.Context, string, int) (func() error, error) {
		once.Do(func() { close(reached) })
		<-let
		return func() error { close(removed); return nil }, nil
	}
	r := w.request()
	r.When, r.Warn, r.Launch = standing.WhenUsable, nil, true
	o, err := w.m.Add(r)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the launch never reached its channel setup")
	}
	if _, err := w.m.Remove(o.ID); err != nil {
		t.Fatal(err)
	}
	close(let)
	select {
	case <-removed:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled launch did not unwind its USB reverse")
	}
	for _, call := range w.calls.all() {
		if strings.HasPrefix(call, "launch ") {
			t.Fatalf("a removed order launched its app: %v", w.calls.all())
		}
	}
}

// 4. The deadline covers the wait for the device's gate, and an action
// whose deadline passes before its first change reports expired.
func TestDeadlineCoversTheGateWaitAndThePreparation(t *testing.T) {
	h, ad := newInUseHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	calls := &touched{}
	recordCalls(ad, calls)
	ad.set(asleep, nil)
	apk := writeAPK(t, t.TempDir(), "app-1.apk", time.Now().Add(-time.Hour))
	action := func(id string, ttl time.Duration) pending.Action {
		return pending.Action{ID: id, Device: "Lab", DeviceID: "LABSERIAL", Platform: "android",
			Script: pendingShorthand, Params: map[string]string{"install": apk}, ExpiresAt: time.Now().Add(ttl)}
	}
	// Someone else's operation holds the gate past the deadline.
	release := holdGate(t, h, "Lab")
	start := time.Now()
	_, err := h.RunPendingAction(context.Background(), action("pa-gate-ttl", 300*time.Millisecond))
	release()
	var expired *pending.Expired
	if !errors.As(err, &expired) || !strings.Contains(expired.Reason, "waited for another operation") {
		t.Fatalf("err = %v, want an expiry at the gate", err)
	}
	if waited := time.Since(start); waited > 3*time.Second {
		t.Fatalf("waited %v at the gate, past the deadline", waited)
	}
	// The deadline passes while the device is being prepared.
	staged := &stagedInstaller{activityAdapter: ad, calls: calls}
	staged.prepare = func(context.Context) error { time.Sleep(400 * time.Millisecond); return nil }
	h.android = staged
	_, err = h.RunPendingAction(context.Background(), action("pa-prep-ttl", 200*time.Millisecond))
	if !errors.As(err, &expired) || !strings.Contains(expired.Reason, "before its first change") {
		t.Fatalf("err = %v, want an expiry before the first change", err)
	}
	if n := installs(calls); n != 0 {
		t.Fatalf("an expired action installed: %v", calls.all())
	}
	if _, held := h.reservations.Get("Lab"); held {
		t.Fatal("the expired action kept its reservation")
	}
}

// 7. Taking an adoption back removes only that adoption's own record:
// an install that finished meanwhile wrote a newer one, and it stays.
func TestRevokingAnAdoptionKeepsANewerInstallRecord(t *testing.T) {
	l := openBuildLedger(filepath.Join(t.TempDir(), "ledger.json"))
	resolved := installedBuild{Path: "/b/app.apk", Fingerprint: "resolved-fp", BuiltAt: time.Now().Add(-time.Hour)}
	a, err := l.adopt("DEV", appName, resolved)
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := l.last("DEV", appName); e.Fingerprint != "resolved-fp" || !e.BuiltAt.Equal(resolved.BuiltAt) {
		t.Fatalf("the adoption recorded %+v, want the identity that was resolved", e)
	}
	// A real install lands before the order's registration fails.
	if err := l.record("DEV", appName, installedBuild{Path: "/b/app.apk", Fingerprint: "installed-fp", BuiltAt: time.Now()}, false); err != nil {
		t.Fatal(err)
	}
	if err := l.revoke(a); err != nil {
		t.Fatal(err)
	}
	if e, ok := l.last("DEV", appName); !ok || e.Fingerprint != "installed-fp" {
		t.Fatalf("revoking the adoption erased the install's record: %+v ok=%v", e, ok)
	}
	// With nothing in between, it is taken back.
	b, err := l.adopt("OTHER", appName, resolved)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.revoke(b); err != nil {
		t.Fatal(err)
	}
	if _, ok := l.last("OTHER", appName); ok {
		t.Fatal("the adoption was not taken back")
	}
}

// 8. The copy is checked by content, not by names and sizes: a change
// that keeps every name and size is still a change.
func TestTheCopyIsVerifiedByContent(t *testing.T) {
	h := newTestHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	apk := writeAPK(t, t.TempDir(), "app-1.apk", time.Now().Add(-time.Hour))
	snap, err := h.snapshotBuild(context.Background(), apk, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.dropSnapshot(snap)
	if err := snap.intact(); err != nil {
		t.Fatalf("an untouched copy is not intact: %v", err)
	}
	b, _ := os.ReadFile(snap.Path)
	b[len(b)-1] ^= 0xff // same name, same size
	if err := os.WriteFile(snap.Path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := snap.intact(); err == nil {
		t.Fatal("a copy whose bytes changed (same name and size) passed as intact")
	}
}

// 8. Link containment is by where a link really leads. A link to a link
// that leaves the build leaves the build.
func TestALinkIsFollowedToWhereItReallyLeads(t *testing.T) {
	h := newTestHandler(t)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	old := time.Now().Add(-time.Hour)
	app := writeApp(t, t.TempDir(), "a", appName, old)
	outside := t.TempDir()
	// "a" points at "z" (inside); "z" points out of the build.
	if err := os.Symlink("z", filepath.Join(app, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(app, "z")); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(app, old, old)
	_, err := h.snapshotBuild(context.Background(), app, nil)
	if err == nil || !strings.Contains(err.Error(), "App.app/a is a symbolic link") {
		t.Fatalf("err = %v, want the first link refused for where it really leads", err)
	}
}

// Read-only plans. What scripts were mostly used for (is it running,
// its crashes, its logs) is a fixed plan that changes nothing: no
// reservation, no install, no launch.
func TestReadOnlyChecksReportWithoutTouchingTheDevice(t *testing.T) {
	h, ad := newInUseHandler(t)
	calls := &touched{}
	recordCalls(ad, calls)
	ad.stubAdapter.appPID = func(string, string) (int, error) { return 4242, nil }
	ad.stubAdapter.resolveExecutable = func(string, string) (string, bool, error) { return "app", true, nil }
	ad.stubAdapter.crashes = func(id string, since time.Time, process string) ([]device.CrashReport, error) {
		return []device.CrashReport{{Process: process, Reason: "SIGSEGV", Timestamp: time.Now()}}, nil
	}
	var logcat string
	restore := device.SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "list packages -U"):
			return []byte("package:" + appName + " uid:10234\npackage:" + appName + ".debug uid:10999\n"), nil, nil
		case strings.Contains(joined, "logcat"):
			logcat = joined
			at := time.Now().Add(-time.Minute)
			return []byte(fmt.Sprintf("--------- beginning of main\n%d.000  4242  4242 I GameView: ready\n", at.Unix())), nil, nil
		}
		return nil, nil, nil
	})
	defer restore()
	// Someone else holds the device: a read does not wait for them.
	if _, err := h.reservations.Acquire("Fold", "office", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	a := pending.Action{ID: "pa-read", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android", CreatedAt: time.Now().Add(-time.Hour),
		Script: pendingShorthand, Params: map[string]string{checksParam: "is_running,crashes,logs", checkBundleParam: appName}}
	out, err := h.RunPendingAction(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"running: yes (pid 4242)", "crashes since", "SIGSEGV", "1 line(s)", "GameView: ready"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// Round 4, finding 10: the log is the device's history (-d), selected
	// by the app's own uid, not a live stream and not a tag match.
	if !strings.Contains(logcat, "logcat -d") || !strings.Contains(logcat, "--uid=10234") {
		t.Fatalf("the log was read with %q", logcat)
	}
	// On iOS there is no history to read, and the check says so instead
	// of reporting "no lines".
	ios := a
	ios.ID, ios.Device, ios.DeviceID, ios.Platform = "pa-read-ios", "Pad", "00008103-001122334455667A", "ios"
	ios.Params = map[string]string{checksParam: "logs", checkBundleParam: appName}
	out, err = h.RunPendingAction(context.Background(), ios)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "not available on ios") || strings.Contains(out, "no lines") {
		t.Fatalf("iOS log check: %q", out)
	}
	if got := calls.all(); len(got) != 0 {
		t.Fatalf("a read-only plan changed the device: %v", got)
	}
	if r, _ := h.reservations.Get("Fold"); r.Owner != "office" {
		t.Fatalf("a read-only plan took the device's reservation: %+v", r)
	}

	m, err := pending.Open(&pending.Args{Path: t.TempDir() + "/pending.json"})
	if err != nil {
		t.Fatal(err)
	}
	h.SetPending(m)
	r := dispatchJSON(t, h, "pending_add", map[string]any{"device": "Fold", "checks": []any{"is_running", "logs"}, "bundle_id": appName, "t3_thread": "t"})
	if r.IsError {
		t.Fatalf("pending_add with checks: %s", resultText(t, &r))
	}
	for want, args := range map[string]map[string]any{
		"unknown check":      {"device": "Fold", "checks": []any{"input_tap"}, "bundle_id": appName, "t3_thread": "t"},
		"checks need an app": {"device": "Fold", "checks": []any{"logs"}, "t3_thread": "t"},
	} {
		r := dispatchJSON(t, h, "pending_add", args)
		if !r.IsError || !strings.Contains(resultText(t, &r), want) {
			t.Errorf("%v: %s, want %q", args, resultText(t, &r), want)
		}
	}
}

// The Fold, 2026-12-13: the install's notice (system UI) was in focus
// over the app after it was replaced, and the relaunch said "the owner
// is in com.android.systemui". A system surface over the app is not the
// owner elsewhere: the relaunch waits it out briefly and then brings the
// app back. A plain launch (the app was not in front) still does not
// open it over something it cannot see.
func TestSystemUIOverTheReplacedAppDoesNotStopTheRelaunch(t *testing.T) {
	h, ad := newInUseHandler(t)
	shade := awake
	shade.Home, shade.ForegroundKnown, shade.Transient = false, false, true
	// The install's notice came up by itself: nobody has touched the
	// screen since the app was replaced, a second ago.
	replaced := time.Now().Add(-time.Second)
	ad.set(idleFor(shade, 10*time.Second), nil)
	ctx, cancel := context.WithTimeout(context.Background(), relaunchSettle+2*time.Second)
	defer cancel()
	start := time.Now()
	if why := h.relaunchBlocker(ctx, foldTarget, appName, replaced); why != "" {
		t.Fatalf("relaunch blocked by system UI over the app: %q", why)
	}
	if waited := time.Since(start); waited < relaunchSettle-time.Second {
		t.Fatalf("relaunched after %v, without waiting for the notice to clear", waited)
	}
	if why := h.launchBlocker(context.Background(), foldTarget, appName, false); why == "" {
		t.Fatal("a plain launch opened the app under a system surface it cannot see past")
	}
	// Another real app in front still stops the relaunch.
	ad.set(withForeground(awake, "com.android.settings"), nil)
	if why := h.relaunchBlocker(context.Background(), foldTarget, appName, time.Time{}); !strings.Contains(why, "com.android.settings") {
		t.Fatalf("relaunch over Settings: %q", why)
	}
	// And a probe that says nothing is still no permission.
	ad.set(unknownForeground(awake), nil)
	ctx2, cancel2 := context.WithTimeout(context.Background(), relaunchSettle+2*time.Second)
	defer cancel2()
	if why := h.relaunchBlocker(ctx2, foldTarget, appName, time.Time{}); why != launchUnknown {
		t.Fatalf("relaunch with no evidence: %q", why)
	}
}

// Transient or not: a failure on the way to the device is retried, a
// refusal of the build is not.
func TestTransientDeviceErrorClassification(t *testing.T) {
	for msg, want := range map[string]bool{
		"goios: RSD session for X timed out after 15s (tunnel/usbmuxd may be wedged)": true,
		"device not connected: R58T61ER0ZB":                                           true,
		"install App.app on X: read tcp: connection reset by peer":                    true,
		"adb install failed: Failure [INSTALL_FAILED_UPDATE_INCOMPATIBLE]":            false,
		"adb install failed: Failure [INSTALL_FAILED_VERIFICATION_TIMEOUT]":           false,
		"install App.app on X: dial tcp [fd00::1]:58783: connect: connection refused": true,
		"install App.app on X: ApplicationVerificationFailed: signature invalid":      false,
		"refused: \"Fold\" now resolves to a different device":                        false,
		"the copy says it is com.other":                                               false,
		// CoreDevice over Wi-Fi: the link went, not the build.
		"CoreDevice install on X: exit status 1: ERROR: Connection with the remote side was unexpectedly closed. (CoreDeviceError error 4000.)": true,
		"CoreDevice install on X: exit status 1: ERROR: The network connection was lost":                                                        true,
		"CoreDevice install on X: exit status 1: ERROR: The connection to the device was interrupted":                                           true,
		"CoreDevice install on X: exit status 1: ERROR: The device disconnected immediately after connecting":                                   true,
		"CoreDevice install on X: exit status 1: ERROR: The device is not available":                                                            true,
		"CoreDevice install on X: signal: killed: ":                                                                                             true,
		"CoreDevice install on X: exit status 1: ERROR: The application's signature is invalid (CoreDeviceError error 3002)":                    false,
	} {
		if got := transientDeviceError(errors.New(msg)); got != want {
			t.Errorf("%q: transient=%v, want %v", msg, got, want)
		}
	}
	unread := fmt.Errorf("%w: cannot read the user restrictions on X: exit status 1", device.ErrDeviceUnreadable)
	if !transientDeviceError(unread) {
		t.Error("a read of the device that got no answer is retried")
	}
	if !transientDeviceError(fmt.Errorf("wrapped: %w", goios.ErrResolveTimeout)) {
		t.Error("a resolve timeout is transient")
	}
	if transientDeviceError(standing.Deferred("the owner is back")) {
		t.Error("a deferral is not a failure to retry")
	}
}

// Round 4, finding 6: the owner pulling the shade down is not an install
// notice. A touch since the app was replaced stops the relaunch.
func TestTheOwnerInTheShadeStopsTheRelaunch(t *testing.T) {
	h, ad := newInUseHandler(t)
	shade := awake
	shade.Home, shade.ForegroundKnown, shade.Transient = false, false, true
	replaced := time.Now().Add(-3 * time.Second)
	ad.set(idleFor(shade, time.Second), nil) // touched a second ago
	ctx, cancel := context.WithTimeout(context.Background(), relaunchSettle+2*time.Second)
	defer cancel()
	if why := h.relaunchBlocker(ctx, foldTarget, appName, replaced); !strings.Contains(why, "touched") {
		t.Fatalf("relaunch over the owner's shade: %q", why)
	}
}

// Round 4, finding 6: an idle standing order (which carries Confirm) has
// its launch held to the idle rule like an idle pending action.
func TestIdleStandingOrderLaunchKeepsTheIdleRule(t *testing.T) {
	h, ad := newInUseHandler(t)
	calls := &touched{}
	recordCalls(ad, calls)
	ad.set(idleFor(awake, 2*time.Second), nil) // at home, touched a moment ago
	a := pending.Action{ID: "order-idle", Device: "Lab", DeviceID: "LABSERIAL", Platform: "android", When: pending.WhenIdle,
		Script: pendingShorthand, Params: map[string]string{"launch": appName, launchGuardParam: launchGuarded}}
	out, err := h.runAction(context.Background(), a, &actionRunArgs{Confirm: func(context.Context) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls.all()) != 0 || !strings.Contains(out, "not launched") {
		t.Fatalf("an idle order launched under the owner's hands: calls=%v out=%q", calls.all(), out)
	}
}

// Round 4, finding 9: a failure message states only the policy that
// applies to it.
func TestFailureMessageStatesOnlyItsOwnRetryPolicy(t *testing.T) {
	r := standing.Report{Order: standing.Order{ID: "so-x", BundleID: appName}, Device: standing.DeviceRef{Alias: "Pippa"}, Build: standing.Build{Path: "/b/App.app"}, State: standing.StateFailed, Error: "session timed out"}
	refused := standingMessage(r)
	r.RetryAt = time.Date(2026, 12, 13, 15, 4, 0, 0, time.Local)
	transient := standingMessage(r)
	if !strings.Contains(refused, "next connects") || strings.Contains(refused, "retried at") {
		t.Fatalf("a refusal's message: %q", refused)
	}
	if !strings.Contains(transient, "retried at 15:04") || strings.Contains(transient, "next connects") {
		t.Fatalf("a transient failure's message: %q", transient)
	}
}

// 26 Dec 2026: 23 "updated" messages in a day reached one agent's thread, and
// 18 of them got no more than an acknowledgement. The thread hears of what
// did not work; the webhook, which costs nobody a turn, of both.
func TestAStandingOrdersThreadIsToldOnlyWhatDidNotWork(t *testing.T) {
	var sent []string
	old := t3ThreadSend
	t3ThreadSend = func(_, msg string) error { sent = append(sent, msg); return nil }
	t.Cleanup(func() { t3ThreadSend = old })
	posts := 0
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { posts++ }))
	defer hook.Close()
	h := &Handler{}
	r := standing.Report{Order: standing.Order{ID: "so-x", BundleID: appName, T3Thread: "thread-1"}, Device: standing.DeviceRef{Alias: "Fold"}, Build: standing.Build{Path: "/b/app.apk"}, State: standing.StateInstalled}
	if err := h.reportStanding(context.Background(), r); !errors.Is(err, standing.ErrNobodyTold) || len(sent) != 0 {
		t.Fatalf("an update that worked: %v, sent %q", err, sent)
	}
	r.WebhookURL = hook.URL
	if err := h.reportStanding(context.Background(), r); err != nil || len(sent) != 0 || posts != 1 {
		t.Fatalf("with a webhook: %v, sent %q, %d posts", err, sent, posts)
	}
	r.State, r.Error = standing.StateFailed, "INSTALL_FAILED_INSUFFICIENT_STORAGE"
	if err := h.reportStanding(context.Background(), r); err != nil || len(sent) != 1 || posts != 2 {
		t.Fatalf("a failure: %v, sent %q, %d posts", err, sent, posts)
	}
	r.State, r.Holding, r.Error, r.DeferredSince = standing.ReportStarved, standing.StateDeferred, "the app is recording", time.Now().Add(-6*time.Hour)
	if err := h.reportStanding(context.Background(), r); err != nil || len(sent) != 2 || !strings.Contains(sent[1], "the app is recording") {
		t.Fatalf("held back for hours: %v, sent %q", err, sent)
	}
	if !strings.Contains(sent[0], "INSUFFICIENT_STORAGE") || !strings.Contains(sent[0], "order list") {
		t.Fatalf("the failure's message: %q", sent[0])
	}
}

// Round 4, finding 11: every link in the finished copy is checked where
// it now lives, against the copy itself.
func TestLinksAreCheckedInTheFinishedCopy(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "copy")
	if err := os.MkdirAll(filepath.Join(inside, "A"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("A", filepath.Join(inside, "Current")); err != nil {
		t.Fatal(err)
	}
	if err := linksStayInside(inside); err != nil {
		t.Fatalf("a link inside the copy was refused: %v", err)
	}
	if err := os.Symlink("../elsewhere", filepath.Join(inside, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "elsewhere"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := linksStayInside(inside); err == nil || !strings.Contains(err.Error(), "outside it") {
		t.Fatalf("a link leading out of the copy: %v", err)
	}
}

// Round 4, finding 2: a launch's own preparation (the app channel's USB
// reverse) runs inside the unattended preparation stage, under the
// plan's context, so the stage rule and cancellation reach it.
func TestLaunchPreparationRunsInsideTheStage(t *testing.T) {
	h, ad := newInUseHandler(t)
	calls := &touched{}
	recordCalls(ad, calls)
	ad.set(awake, nil)
	h.appChannel = appchannel.NewManager()
	oldReverse := reverseAppChannel
	t.Cleanup(func() { reverseAppChannel = oldReverse })
	var staged, unattended, sawCall bool
	reverseAppChannel = func(ctx context.Context, _ string, _ int) (func() error, error) {
		sawCall, staged, unattended = true, device.InStage(ctx), device.Unattended(ctx)
		return func() error { return nil }, nil
	}
	a := pending.Action{ID: "pa-stage", Device: "Lab", DeviceID: "LABSERIAL", Platform: "android",
		Script: pendingShorthand, Params: map[string]string{"launch": appName}}
	if _, err := h.RunPendingAction(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if !sawCall || !staged || !unattended {
		t.Fatalf("the reverse ran with called=%v staged=%v unattended=%v; it must run in the plan's preparation stage", sawCall, staged, unattended)
	}
}

func TestIdleLaunchTouchDuringDurableMark(t *testing.T) {
	h, ad := newInUseHandler(t)
	ad.set(idleFor(awake, 5*time.Minute), nil)
	calls := &touched{}
	recordCalls(ad, calls)
	a := pending.Action{ID: "test", Device: "Lab", Platform: "android", DeviceID: "LABSERIAL", When: pending.WhenIdle, Script: pendingShorthand, Params: map[string]string{"launch": appName}}
	var marks []string
	out, err := h.runAction(t.Context(), a, &actionRunArgs{Mark: func(step string) error {
		marks = append(marks, step)
		ad.set(idleFor(awake, time.Second), nil)
		return nil
	}})
	if err != nil || len(calls.all()) != 0 || !strings.Contains(out, "never submitted") || strings.Join(marks, ",") != "launch-prepared,launch-never-submitted" {
		t.Fatalf("marks=%v calls=%v out=%q err=%v", marks, calls.all(), out, err)
	}
	a.Steps = marks
	out, err = h.RunPendingAction(t.Context(), a)
	if err != nil || !strings.Contains(out, "never submitted") || len(calls.all()) != 0 {
		t.Fatalf("resume: %s %v", out, err)
	}
}

func TestIdleStopWaitsAndRechecks(t *testing.T) {
	for _, change := range []string{"foreground", "new lease", "new launch", "handed over", "activity"} {
		t.Run(change, func(t *testing.T) {
			h, ad := newInUseHandler(t)
			const id = "LABSERIAL"
			ad.set(asleep, nil)
			h.launched.Note(id, appName, ran(time.Now().Add(-time.Hour)))
			release := holdGate(t, h, "Lab")
			done := make(chan struct{})
			go func() { defer close(done); h.stopApps(id, []string{appName}, "idle", false) }()
			waitQueued(t, h, "android", id, 2)
			switch change {
			case "foreground":
				ad.set(withForeground(awake, appName), nil)
			case "new lease":
				if _, err := h.reservations.Acquire("Lab", "other", time.Hour, ""); err != nil {
					t.Fatal(err)
				}
			case "new launch":
				h.launched.Note(id, appName, ran(time.Now()))
			case "handed over":
				h.launched.Forget(id, appName)
			case "activity":
				h.launched.Touch(id, time.Now())
			}
			release()
			<-done
			if len(ad.stoppedApps()) != 0 {
				t.Fatal("stale idle stop was sent")
			}
		})
	}
}

func TestUnattendedWirelessEndpointsRefused(t *testing.T) {
	for _, id := range []string{"10.0.0.1:5555", "[::1]:5555", "phone.local:1234", "adb-123._adb-tls-connect._tcp"} {
		h, ad := newInUseHandler(t)
		c := &touched{}
		recordCalls(ad, c)
		writeInventory(t, strings.ReplaceAll(inUseInventory, "LABSERIAL", id))
		pm, err := pending.Open(&pending.Args{Path: filepath.Join(t.TempDir(), "pending.json")})
		if err != nil {
			t.Fatal(err)
		}
		h.SetPending(pm)
		sm, err := standing.Open(&standing.Args{Path: filepath.Join(t.TempDir(), "orders.json")})
		if err != nil {
			t.Fatal(err)
		}
		h.SetStanding(sm)
		for _, verb := range []string{"pending_add", "order_add"} {
			r := dispatchJSON(t, h, verb, map[string]any{"device": "Lab", "devices": []any{"Lab"}, "bundle_id": appName, "launch": true, "glob": "/b/*.apk", "t3_thread": "t"})
			if !r.IsError || !strings.Contains(resultText(t, &r), "wireless") {
				t.Errorf("%s %s: %s", verb, id, resultText(t, &r))
			}
		}
		_, err = h.RunPendingAction(t.Context(), pending.Action{ID: "old", Device: "Lab", DeviceID: id, Platform: "android", Script: pendingShorthand, Params: map[string]string{"launch": appName}})
		if err == nil || !strings.Contains(err.Error(), "wireless") || len(c.all()) > 0 {
			t.Fatalf("%s: %v %v", id, err, c.all())
		}
	}
}

func stubReverseServer(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lsof"), []byte("#!/bin/sh\necho 42\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestLaunchIdentityFailureDoesNotUnreverse(t *testing.T) {
	h, _ := newInUseHandler(t)
	h.appChannel = appchannel.NewManager()
	defer h.appChannel.Close()
	old := reverseAppChannel
	defer func() { reverseAppChannel = old }()
	reverseAppChannel = func(context.Context, string, int) (func() error, error) {
		return func() error { t.Fatal("attempted removal after identity failure"); return nil }, nil
	}
	defer device.SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		return nil, nil, adbserver.ErrIdentity
	})()
	err := h.launchOn(device.WithUnattended(t.Context()), &launchArgs{Adapter: device.NewAndroidAdapter(), Platform: "android", ID: "LABSERIAL", BundleID: appName, Final: func(context.Context) error { return nil }})
	if !errors.Is(err, adbserver.ErrIdentity) || len(h.reverses) > 0 || len(h.appChannel.KeyedListeners()) > 0 {
		t.Fatalf("identity loss left a listener or a restore: %v", err)
	}
}

func TestLaunchRefusalUnwindsOnlyNewReverse(t *testing.T) {
	stubReverseServer(t)
	h, _ := newInUseHandler(t)
	h.appChannel = appchannel.NewManager()
	defer h.appChannel.Close()
	var writes []string
	var spec string
	restore := device.SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		switch {
		case args[0] == "devices":
			return []byte("LABSERIAL device transport_id:1\n"), nil, nil
		case args[2] == "reverse" && args[3] == "--no-rebind":
			spec = args[4]
		case args[2] == "reverse" && args[3] == "--list":
			return []byte("UsbFfs " + spec + " " + spec + "\n"), nil, nil
		case args[2] == "reverse" && args[3] == "--remove":
			if !device.Unattended(ctx) || !device.InStage(ctx) {
				t.Fatal("manual cleanup")
			}
		}
		if strings.Contains(strings.Join(args, " "), "resolve-activity") {
			return []byte("com.example.app/.Main"), nil, nil
		}
		if len(args) > 4 && args[2] == "shell" && args[3] == "dumpsys" && args[4] == "package" {
			return nil, nil, nil // the debug-build probe: not installed, not debuggable, no write
		}
		writes = append(writes, strings.Join(args, " "))
		return nil, nil, nil
	})
	defer restore()
	no := errors.New("owner returned")
	a := &launchArgs{Adapter: device.NewAndroidAdapter(), Platform: "android", ID: "LABSERIAL", BundleID: appName, Final: func(ctx context.Context) error {
		if device.Operation(ctx) == "launch" {
			return no
		}
		return nil
	}}
	if err := h.launchOn(device.WithUnattended(t.Context()), a); !errors.Is(err, no) {
		t.Fatal(err)
	}
	if len(writes) != 2 || !strings.Contains(writes[0], "reverse --no-rebind") || !strings.Contains(writes[1], "reverse --remove") || len(h.reverses) > 0 || len(h.appChannel.KeyedListeners()) > 0 {
		t.Fatalf("reverse leaked: %v", writes)
	}
}

type deferredExpansion struct {
	*stubAdapter
	check func()
}

func (a *deferredExpansion) InstallExpansion(ctx context.Context, id, path string, parts []androidobb.File) ([]string, error) {
	a.check()
	return nil, standing.Deferred("owner returned")
}
func TestDeferredExpansionStaysIncomplete(t *testing.T) {
	h := newTestHandler(t)
	if err := h.SetBuildLedger(filepath.Join(t.TempDir(), "ledger.json")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	apk := writeAPK(t, dir, "game.apk", time.Now().Add(-time.Hour))
	if err := os.WriteFile(filepath.Join(dir, "game.main.obb"), []byte("demo"), 0600); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if e, ok := h.ledger.last("DEV", appName); !ok || !e.Incomplete {
			t.Fatalf("lost incomplete APK: %+v %v", e, ok)
		}
	}
	ad := &deferredExpansion{&stubAdapter{}, check}
	_, err := h.installOn(device.WithUnattended(t.Context()), &installArgs{Adapter: ad, ID: "DEV", BundleID: appName, Path: apk, Final: func(context.Context) error { return nil }})
	var deferred *standing.Skip
	if !errors.As(err, &deferred) {
		t.Fatalf("lost deferral: %v", err)
	}
	check()
}

func TestReusedChannelRepairsOnlyMissingReverse(t *testing.T) {
	stubReverseServer(t)
	for _, mode := range []string{"missing", "present", "conflict", "refused"} {
		t.Run(mode, func(t *testing.T) {
			h, _ := newInUseHandler(t)
			h.appChannel = appchannel.NewManager()
			key := appchannel.AppKey{DeviceID: "LABSERIAL", BundleID: appName}
			l, err := h.appChannel.GetOrCreateListener(key)
			if err != nil {
				t.Fatal(err)
			}
			spec := fmt.Sprintf("tcp:%d", l.Port)
			var writes, guards []string
			restore := device.SetAndroidAdbForTest(func(_ context.Context, a ...string) ([]byte, []byte, error) {
				if a[0] == "devices" {
					return []byte("LABSERIAL device transport_id:1\n"), nil, nil
				}
				op := strings.Join(a[2:], " ")
				switch {
				case op == "reverse --list":
					if len(writes) > 0 {
						return []byte("UsbFfs " + spec + " " + spec + "\n"), nil, nil
					}
					switch mode {
					case "present":
						return []byte("UsbFfs " + spec + " " + spec + "\n"), nil, nil
					case "conflict":
						return []byte("UsbFfs " + spec + " tcp:9\n"), nil, nil
					}
					return nil, nil, nil
				case strings.Contains(op, "resolve-activity"):
					return []byte("com.example.app/.Main"), nil, nil
				case strings.HasPrefix(op, "shell dumpsys package "):
					return nil, nil, nil // the debug-build probe: not debuggable, no write
				default:
					writes = append(writes, op)
					return nil, nil, nil
				}
			})
			defer restore()
			defer h.appChannel.Close()
			no := errors.New("owner returned")
			err = h.launchOn(device.WithUnattended(t.Context()), &launchArgs{Adapter: device.NewAndroidAdapter(), Platform: "android", ID: key.DeviceID, BundleID: key.BundleID, Final: func(ctx context.Context) error {
				op := device.Operation(ctx)
				guards = append(guards, op)
				if mode == "refused" && op == "launch" {
					return no
				}
				return nil
			}})
			if same, ok := h.appChannel.LookupKeyed(key); !ok || same != l {
				t.Fatal("discarded shared listener")
			}
			switch mode {
			case "conflict":
				if err == nil || len(writes) > 0 || len(guards) > 0 {
					t.Fatalf("took over another reverse: %v %v", err, writes)
				}
			case "present":
				if err != nil || len(writes) != 1 || strings.Join(guards, ",") != "launch" {
					t.Fatalf("replaced live reverse: %v %v", err, writes)
				}
			default:
				if len(writes) != 2 || writes[0] != "reverse --no-rebind "+spec+" "+spec || strings.Join(guards, ",") != "port reverse,launch" {
					t.Fatalf("repair: %v %v %v", err, writes, guards)
				}
				if mode == "refused" {
					if !errors.Is(err, no) || writes[1] != "reverse --remove "+spec || len(h.reverses) != 0 {
						t.Fatalf("failed rollback: %v %v", err, writes)
					}
					l.Stop()
					if len(writes) != 2 {
						t.Fatalf("duplicate rollback %v", writes)
					}
				} else if err != nil || len(h.reverses) != 1 {
					t.Fatalf("repair lost: %v %v", err, writes)
				}
			}
		})
	}
}

func TestInteractiveDispatchAndScriptBoundaries(t *testing.T) {
	for _, script := range []bool{false, true} {
		h, ad := newInUseHandler(t)
		ad.appPID = func(string, string) (int, error) { return 0, nil }
		for _, manual := range []bool{false, true} {
			ctx := t.Context()
			if !manual {
				ctx = device.WithUnattended(ctx)
			}
			var res *mcpgo.CallToolResult
			var err error
			if script {
				res, err = h.handleAppExecContext(ctx, map[string]any{"script": `terminate_app(device="Lab", bundle_id="com.example.app")`})
			} else {
				res, err = h.Dispatch(ctx, "terminate_app", map[string]any{"device": "Lab", "bundle_id": appName})
			}
			if err != nil || res == nil || res.IsError == manual || len(ad.stoppedApps()) != map[bool]int{false: 0, true: 1}[manual] {
				t.Fatalf("script=%t manual=%t: %v %+v stopped=%v", script, manual, err, res, ad.stoppedApps())
			}
		}
	}
}

type versionedActivityAdapter struct {
	*activityAdapter
	state device.PackageState
	err   error
}

func (a *versionedActivityAdapter) PackageState(context.Context, string, string) (device.PackageState, error) {
	return a.state, a.err
}

func TestAndroidInstallRefusesOlderAPK(t *testing.T) {
	h, ad := newInUseHandler(t)
	ad.set(asleep, nil)
	calls := &touched{}
	recordCalls(ad, calls)
	h.android = &versionedActivityAdapter{activityAdapter: ad, state: device.PackageState{Present: true, VersionCode: "380"}}
	apk := writeAPKOf(t, t.TempDir(), "old.apk", appName, "377", time.Now().Add(-time.Hour))

	for _, verb := range []string{"install_app", "deploy_app"} {
		result, err := h.Dispatch(context.Background(), verb, map[string]any{"device": "Fold", "path": apk, "bundle_id": appName})
		if err != nil || !result.IsError || !strings.Contains(fmt.Sprint(result.Content), "377") || !strings.Contains(fmt.Sprint(result.Content), "380") {
			t.Errorf("%s: want refusal with both versions, got %v, %v", verb, result, err)
		}
	}
	a := pending.Action{ID: "pa-old", Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android",
		Script: pendingShorthand, Params: map[string]string{"install": apk, "launch": appName}}
	if _, err := h.RunPendingAction(context.Background(), a); err == nil || !strings.Contains(err.Error(), "377") || !strings.Contains(err.Error(), "380") {
		t.Errorf("pending install: want refusal with both versions, got %v", err)
	}
	if got := calls.all(); len(got) != 0 {
		t.Fatalf("a refused plan touched the app: %v", got)
	}
}

func TestPendingRefusesAnAPKRebuiltAfterRegistration(t *testing.T) {
	h, ad := newInUseHandler(t)
	ad.set(asleep, nil)
	calls := &touched{}
	recordCalls(ad, calls)
	m, err := pending.Open(&pending.Args{Path: filepath.Join(t.TempDir(), "pending.json")})
	if err != nil {
		t.Fatal(err)
	}
	h.SetPending(m)
	dir := t.TempDir()
	path := writeAPKOf(t, dir, "app.apk", appName, "377", time.Now().Add(-time.Hour))
	result, err := h.handlePendingAdd(map[string]any{"device": "Fold", "install": path, "t3_thread": "test"})
	if err != nil || result.IsError {
		t.Fatalf("register action: %v, %v", result, err)
	}
	a := m.List()[0]
	writeAPKOf(t, dir, "app.apk", appName, "380", time.Now().Add(-time.Minute))
	if _, err := h.RunPendingAction(context.Background(), a); err == nil || !strings.Contains(err.Error(), "changed since it was queued") {
		t.Errorf("pending install: want changed-artifact refusal, got %v", err)
	}
	if got := calls.all(); len(got) != 0 {
		t.Fatalf("a refused action touched the app: %v", got)
	}
}

func TestAndroidInstallChecksAtSubmissionAndOnlyForcesOnRequest(t *testing.T) {
	for _, tc := range []struct {
		name, installed, wantCommand string
		force, wantRefusal           bool
	}{
		{name: "stale at submission", installed: "380", wantRefusal: true},
		{name: "upgrade", installed: "376", wantCommand: "pm install -r /data/local/tmp/"},
		{name: "equal version", installed: "377", wantCommand: "pm install -r /data/local/tmp/"},
		{name: "forced downgrade", installed: "380", force: true, wantCommand: "pm install -r -d /data/local/tmp/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newInUseHandler(t)
			h.android = device.NewAndroidAdapter()
			apk := writeAPKOf(t, t.TempDir(), "incoming.apk", appName, "377", time.Now().Add(-time.Hour))
			var staged, cleaned bool
			var submitted string
			defer device.SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
				cmd := strings.Join(args, " ")
				switch {
				case strings.Contains(cmd, " push "):
					staged = true
				case strings.Contains(cmd, "dumpsys package"):
					version := "376"
					if staged {
						version = tc.installed
					}
					return []byte("pm=ok\npackage:" + appName + "\nPackage [" + appName + "]\nversionCode=" + version + "\nprobe=done\n"), nil, nil
				case strings.Contains(cmd, "pm install "):
					submitted = cmd
				case strings.Contains(cmd, "shell rm -f "):
					cleaned = true
				}
				return []byte("Success\n"), nil, nil
			})()
			result, err := h.Dispatch(context.Background(), "install_app", map[string]any{
				"device": "Fold", "path": apk, "allow_downgrade": tc.force,
			})
			if err != nil || result.IsError != tc.wantRefusal {
				t.Fatalf("install: %v, %v", result, err)
			}
			if tc.wantRefusal {
				if !staged || !cleaned || submitted != "" || !strings.Contains(fmt.Sprint(result.Content), "installed versionCode 380") {
					t.Fatalf("stale transfer not refused and cleaned: staged=%t cleaned=%t submitted=%q result=%v", staged, cleaned, submitted, result)
				}
			} else if !strings.Contains(submitted, tc.wantCommand) {
				t.Fatalf("install submitted %q, want %q", submitted, tc.wantCommand)
			}
		})
	}
}

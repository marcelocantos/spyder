// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/marcelocantos/spyder/internal/battery"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/selector"
)

const inUseInventory = `[
  {"alias": "Fold", "platform": "android", "android_serial": "FOLDSERIAL", "tags": ["personal"]},
  {"alias": "Lab", "platform": "android", "android_serial": "LABSERIAL"},
  {"alias": "Pad", "platform": "ios", "ios_uuid": "00008103-001122334455667A", "attrs": {"availability": "personal-daily"}}
]`

// ran is the record of an app spyder started: the stub adapters report
// it as process 1234.
func ran(at time.Time) launchEntry { return launchEntry{LaunchedAt: at, PID: 1234} }

// activityAdapter is a stub adapter that says what its people are doing
// and records what it was asked to stop.
type activityAdapter struct {
	*stubAdapter
	mu      sync.Mutex
	act     device.Activity
	err     error
	stopped []string
	// sounding is what AudioInUse says of each package; a package not
	// listed is silent. audioErr fails the probe.
	sounding map[string]string
	audioErr error
	// onAudio runs once, while the sound probe is out.
	onAudio func()
}

func (a *activityAdapter) AudioInUse(_ context.Context, _ string, packages []string) ([]device.AudioUse, error) {
	a.mu.Lock()
	during := a.onAudio
	a.onAudio = nil
	a.mu.Unlock()
	if during != nil {
		during()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.audioErr != nil {
		return nil, a.audioErr
	}
	var uses []device.AudioUse
	for _, p := range packages {
		kind := a.sounding[p]
		if kind == "" {
			kind = device.AudioSilent
		}
		uses = append(uses, device.AudioUse{Package: p, Kind: kind, Source: device.AudioFromApp, Detail: "stub says " + kind})
	}
	return uses, nil
}

func (a *activityAdapter) sound(pkg, kind string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sounding == nil {
		a.sounding = map[string]string{}
	}
	a.sounding[pkg] = kind
}

func (a *activityAdapter) Activity(context.Context, string) (device.Activity, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.act, a.err
}

func (a *activityAdapter) set(act device.Activity, err error) {
	a.mu.Lock()
	a.act, a.err = act, err
	a.mu.Unlock()
}

func (a *activityAdapter) stoppedApps() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.stopped)
}

func newInUseHandler(t *testing.T) (*Handler, *activityAdapter) {
	t.Helper()
	ad := &activityAdapter{stubAdapter: &stubAdapter{}}
	ad.stubAdapter.terminateApp = func(_, bundle string) error {
		ad.mu.Lock()
		ad.stopped = append(ad.stopped, bundle)
		ad.mu.Unlock()
		return nil
	}
	h, _ := newHandlerWithReservations(t, ad, ad)
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json"), []byte(inUseInventory), 0o600); err != nil {
		t.Fatal(err)
	}
	return h, ad
}

var (
	// awake is an Android device at its home screen; asleep has its screen off.
	awake   = device.Activity{ScreenOn: true, Unlocked: true, Home: true, ForegroundKnown: true, ForegroundSupported: true}
	asleep  = device.Activity{ScreenOn: false, Unlocked: false, Home: true, ForegroundKnown: true, ForegroundSupported: true}
	appName = "com.example.app"
	// foldTarget is the Fold as an action pins it.
	foldTarget = deviceTarget{Alias: "Fold", Platform: "android", ID: "FOLDSERIAL"}
)

func withForeground(a device.Activity, pkg string) device.Activity {
	a.Foreground, a.Home, a.ForegroundKnown = pkg, false, true
	return a
}

// unknownForeground is an Android device whose foreground probe failed.
func unknownForeground(a device.Activity) device.Activity {
	a.Foreground, a.Home, a.ForegroundKnown, a.ForegroundSupported = "", false, false, true
	return a
}

// Rule A: spyder never stops an app in use (🎯T315).
func TestStopApps_NeverStopsAnAppInUse(t *testing.T) {
	for _, c := range []struct {
		name        string
		device      string
		act         device.Activity
		err         error
		battery     bool // the battery step-in, which may cut into anything
		wantStopped bool
	}{
		{"the foreground app of a lab phone", "LABSERIAL", withForeground(awake, appName), nil, false, false},
		{"another app is in front on a lab phone nobody has touched", "LABSERIAL", idleFor(withForeground(awake, "com.other"), 5*time.Minute), nil, false, true},
		{"another app is in front on a lab phone someone just touched", "LABSERIAL", idleFor(withForeground(awake, "com.other"), 20*time.Second), nil, false, false},
		{"nobody at a lab phone", "LABSERIAL", asleep, nil, false, true},
		{"personal phone, screen on and unlocked", "FOLDSERIAL", awake, nil, false, false},
		{"personal phone, other app in front", "FOLDSERIAL", withForeground(awake, "com.other"), nil, false, false},
		{"personal phone, screen off", "FOLDSERIAL", asleep, nil, false, true},
		{"personal phone, cannot tell", "FOLDSERIAL", device.Activity{}, context.DeadlineExceeded, false, false},
		{"personal iPad, unlocked", "00008103-001122334455667A", awake, nil, false, false},
		{"personal iPad, locked", "00008103-001122334455667A", asleep, nil, false, true},
		{"battery step-in stops even the foreground app", "FOLDSERIAL", withForeground(awake, appName), nil, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ad := newInUseHandler(t)
			ad.set(c.act, c.err)
			h.launched.Note(c.device, appName, ran(time.Now().Add(-time.Hour)))
			h.stopApps(c.device, []string{appName}, "test", c.battery)
			if got := slices.Contains(ad.stoppedApps(), appName); got != c.wantStopped {
				t.Fatalf("stopped = %v, want %v", got, c.wantStopped)
			}
		})
	}
}

// A lease ending on a device whose app is in use leaves the app alone,
// and the idle sweep does too (the 08:23 incident).
func TestLeaseReleaseAndIdleSweepSpareTheAppInUse(t *testing.T) {
	h, ad := newInUseHandler(t)
	ad.set(awake, nil)
	h.launched.Note("FOLDSERIAL", appName, ran(time.Now().Add(-time.Hour)))
	if _, err := h.reservations.Acquire("Fold", "hw-ptt", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	if res, _ := h.handleRelease(map[string]any{"device": "Fold", "owner": "hw-ptt"}); res.IsError {
		t.Fatalf("release failed: %v", res)
	}
	h.sweepIdle(time.Now().Add(time.Hour), []battery.Sample{{DeviceID: "FOLDSERIAL"}})
	time.Sleep(200 * time.Millisecond) // stops run in the background
	if got := ad.stoppedApps(); len(got) != 0 {
		t.Fatalf("stopped %v on a personal phone in use", got)
	}
}

func TestInstallBlocker(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name     string
		act      device.Activity
		lease    string
		wantWait bool
	}{
		{"screen off", asleep, "", false},
		{"locked", device.Activity{ScreenOn: true, Unlocked: false, ForegroundKnown: true}, "", false},
		{"screen off with the app still in front", withForeground(asleep, appName), "", false},
		{"on, unlocked, touched a moment ago", idleFor(awake, 20*time.Second), "", true},
		{"on, unlocked, at home, untouched for five minutes", idleFor(awake, 5*time.Minute), "", false},
		{"on, unlocked, another app in front, untouched for five minutes", idleFor(withForeground(awake, "com.android.settings"), 5*time.Minute), "", false},
		{"on, unlocked, the app in front, untouched for an hour", idleFor(withForeground(awake, appName), time.Hour), "", true},
		// Finding 8: when the device does not say what is in front, two
		// idle minutes are not evidence the owner is not reading the app.
		{"on, unlocked, foreground unknown, untouched for five minutes", idleFor(unknownForeground(awake), 5*time.Minute), "", true},
		{"on, unlocked, input age unknown", awake, "", true},
		{"asleep but an agent holds a lease", asleep, "hw-ptt", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ad := newInUseHandler(t)
			ad.set(c.act, nil)
			if c.lease != "" {
				if _, err := h.reservations.Acquire("Fold", c.lease, time.Hour, ""); err != nil {
					t.Fatal(err)
				}
			}
			why, err := h.installBlocker(ctx, foldTarget, []string{appName})
			if err != nil {
				t.Fatal(err)
			}
			if (why != "") != c.wantWait {
				t.Fatalf("blocker = %q, want wait=%v", why, c.wantWait)
			}
		})
	}
	// A lease taken by spyder's own pending action does not block it.
	h, ad := newInUseHandler(t)
	ad.set(asleep, nil)
	if _, err := h.reservations.Acquire("Fold", "pending:pa-x", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	if why, _ := h.installBlocker(ctx, foldTarget, []string{appName}); why != "" {
		t.Fatalf("spyder's own lease blocked an install: %q", why)
	}
}

func TestPendingIdleUsesTheInstallBlocker(t *testing.T) {
	h, ad := newInUseHandler(t)
	ad.set(awake, nil)
	a := pending.Action{Device: "Fold", DeviceID: "FOLDSERIAL", Platform: "android", Params: map[string]string{"launch": appName}}
	if ok, why, err := h.PendingIdle(context.Background(), a); ok || why == "" || err != nil {
		t.Fatalf("idle = %v %q %v with the owner at the phone", ok, why, err)
	}
	ad.set(asleep, nil)
	if ok, _, _ := h.PendingIdle(context.Background(), a); !ok {
		t.Fatal("not idle with the screen off")
	}
}

func TestLaunchBlocker(t *testing.T) {
	for _, c := range []struct {
		name  string
		act   device.Activity
		err   error
		block bool
	}{
		{"the owner is in another app", withForeground(awake, "com.other"), nil, true},
		// Finding 8: a system app is someone's app, not the home screen.
		{"the owner is in Settings", withForeground(awake, "com.android.settings"), nil, true},
		{"locked: nothing to open it over", asleep, nil, true},
		{"home screen", awake, nil, false},
		{"the app itself is in front", withForeground(awake, appName), nil, false},
		{"foreground unknown (iOS)", device.Activity{ScreenOn: true, Unlocked: true}, nil, true},
		{"foreground probe failed (Android)", unknownForeground(awake), nil, true},
		{"cannot tell", device.Activity{}, context.DeadlineExceeded, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ad := newInUseHandler(t)
			ad.set(c.act, c.err)
			if got := h.launchBlocker(context.Background(), foldTarget, appName, false); (got != "") != c.block {
				t.Fatalf("launchBlocker = %q, want block=%v", got, c.block)
			}
		})
	}
}

// A relaunch is the app coming back after it was replaced in front of
// someone: it needs the screen on and unlocked and no other app in
// front, but does not need the foreground app to be knowable.
func TestRelaunchBlockerAndWasInFront(t *testing.T) {
	ios := device.Activity{ScreenOn: true, Unlocked: true}
	for _, c := range []struct {
		name       string
		act        device.Activity
		block      bool
		wasInFront bool
	}{
		{"app in front", withForeground(awake, appName), false, true},
		{"launcher after the install killed the app", awake, false, false},
		{"another app in front", withForeground(awake, "com.other"), true, false},
		{"Settings in front", withForeground(awake, "com.android.settings"), true, false},
		{"locked", asleep, true, false},
		{"foreground unknown (iOS), unlocked", ios, false, true},
		// Finding 8: Android can say what is in front; when it did not,
		// that is not permission to take the screen.
		{"foreground probe failed (Android)", unknownForeground(awake), true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ad := newInUseHandler(t)
			ad.set(c.act, nil)
			if got := h.launchBlocker(context.Background(), foldTarget, appName, true); (got != "") != c.block {
				t.Fatalf("relaunch blocker = %q, want block=%v", got, c.block)
			}
			if got := h.wasInFront(context.Background(), foldTarget, appName); got != c.wasInFront {
				t.Fatalf("wasInFront = %v, want %v", got, c.wasInFront)
			}
		})
	}
}

func idleFor(a device.Activity, d time.Duration) device.Activity {
	a.InputIdle, a.InputIdleKnown = d, true
	return a
}

func TestBatteryEmergencyDoesNotWaitForDeploy(t *testing.T) {
	h, ad := newInUseHandler(t)
	ad.set(withForeground(awake, appName), nil)
	h.launched.Note("LABSERIAL", appName, ran(time.Now()))
	release := holdGate(t, h, "Lab")
	defer release()
	done := make(chan struct{})
	go func() { defer close(done); h.stopApps("LABSERIAL", []string{appName}, "critical", true) }()
	select {
	case <-done:
		if !slices.Equal(ad.stoppedApps(), []string{appName}) {
			t.Fatalf("stopped %v", ad.stoppedApps())
		}
	case <-time.After(time.Second):
		t.Fatal("critical step-in blocked on a deploy")
	}
}

func TestIdleStopWithoutActivity(t *testing.T) {
	h, ad := newInUseHandler(t)
	for _, a := range []device.Adapter{device.NewSimulatorAdapter(), device.NewDesktopAdapter(nil)} {
		if reason := h.appInUse(t.Context(), a, "LABSERIAL", appName); reason != "" {
			t.Errorf("%T: %s", a, reason)
		}
		if h.appInUse(t.Context(), a, "FOLDSERIAL", appName) == "" {
			t.Fatal("personal device without an activity signal")
		}
	}
	ad.set(device.Activity{}, context.DeadlineExceeded)
	if h.appInUse(t.Context(), ad, "LABSERIAL", appName) == "" {
		t.Fatal("failed mobile probe allowed a stop")
	}
}

func TestBackgroundListsDoNotQueryWirelessAndroid(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CALLS", filepath.Join(dir, "calls"))
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(`#!/bin/sh
echo "$*" >> "$CALLS"
echo "List of devices attached"
echo "192.0.2.1:5555 device model:phone transport_id:4"
`), 0755); err != nil {
		t.Fatal(err)
	}
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, device.NewAndroidAdapter())
	h.lanTargets("")
	if _, err := h.listMobileDevices(); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(os.Getenv("CALLS"))
	if err != nil || string(calls) != "devices -l\ndevices -l\n" {
		t.Fatalf("unexpected background adb calls: %s (%v)", calls, err)
	}
}

func TestIdleSweepLeavesUnsampledPersonalDeviceAlone(t *testing.T) {
	h, ad := newInUseHandler(t)
	ad.set(asleep, nil)
	now := time.Now()
	h.launched.Note("FOLDSERIAL", appName, ran(now.Add(-time.Hour)))
	synctest.Test(t, func(t *testing.T) {
		h.sweepIdle(now, nil)
		synctest.Wait()
		if got := ad.stoppedApps(); len(got) != 0 {
			t.Fatalf("contacted unsampled phone: %v", got)
		}
		h.sweepIdle(now, []battery.Sample{{DeviceID: "FOLDSERIAL"}})
		synctest.Wait()
		if got := ad.stoppedApps(); len(got) != 1 {
			t.Fatalf("expected cleanup on return: %v", got)
		}
	})
}

// Keeping Wi-Fi out of the background lists must not take the same
// phone off them when it is on USB: its battery is still sampled, its
// buffers still sized, its LAN still probed.
func TestBackgroundListsStillReadAPhoneOnUSB(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CALLS", filepath.Join(dir, "calls"))
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(`#!/bin/sh
echo "$*" >> "$CALLS"
case "$*" in
"devices -l")
  echo "List of devices attached"
  echo "FOLDSERIAL device usb:1-1 product:yogi model:Pixel_11_Pro_Fold device:yogi transport_id:3"
  echo "192.0.2.1:5555 device model:Pixel_11_Pro_Fold transport_id:4"
  ;;
*"ro.product.model"*) echo "Pixel 11 Pro Fold" ;;
*"ro.build.version.release"*) echo "17" ;;
esac
`), 0755); err != nil {
		t.Fatal(err)
	}
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, device.NewAndroidAdapter())
	devs, err := h.listMobileDevices()
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 1 || devs[0].UUID != "FOLDSERIAL" || devs[0].WirelessADB {
		t.Fatalf("battery sampling lost the phone on USB: %+v", devs)
	}
	if lan := h.lanTargets(""); len(lan) != 1 || lan[0].UUID != "FOLDSERIAL" {
		t.Fatalf("the LAN probe lost the phone on USB: %+v", lan)
	}
	calls, _ := os.ReadFile(os.Getenv("CALLS"))
	if strings.Contains(string(calls), "192.0.2.1") || strings.Contains(string(calls), "transport_id:4") {
		t.Fatalf("a wireless row was read: %s", calls)
	}
	if !strings.Contains(string(calls), "getprop") {
		t.Fatalf("the USB phone was not read: %s", calls)
	}
}

// A selector never leases the owner's phone, so finding candidates must
// not read its model and version either: over Wi-Fi each read wakes it,
// and a queued reserve asks every few seconds.
func TestSelectorCandidatesDoNotReadThePersonalPhone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CALLS", filepath.Join(dir, "calls"))
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(`#!/bin/sh
echo "$*" >> "$CALLS"
case "$*" in
"devices -l")
  echo "List of devices attached"
  echo "FOLDSERIAL device usb:1-1 product:yogi model:Fold device:yogi transport_id:3"
  echo "LABSERIAL device usb:1-2 product:p model:Lab device:p transport_id:4"
  ;;
*"ro.product.model"*) echo "Phone" ;;
*"ro.build.version.release"*) echo "17" ;;
esac
`), 0755); err != nil {
		t.Fatal(err)
	}
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, device.NewAndroidAdapter())
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json"), []byte(inUseInventory), 0o600); err != nil {
		t.Fatal(err)
	}
	got := h.selectorCandidates(selector.Selector{Platform: "android"})
	if len(got) != 1 || got[0].Info.UUID != "LABSERIAL" || got[0].Info.OS != "Android 17" {
		t.Fatalf("a selector should still find the lab phone, and only it: %+v", got)
	}
	calls, _ := os.ReadFile(os.Getenv("CALLS"))
	if strings.Contains(string(calls), "FOLDSERIAL") && strings.Contains(string(calls), "getprop") {
		for _, line := range strings.Split(string(calls), "\n") {
			if strings.Contains(line, "FOLDSERIAL") && strings.Contains(line, "getprop") {
				t.Fatalf("read the owner's phone to throw it away: %s", line)
			}
		}
	}
}

// Resolving a name that is not in the inventory only asks which serials
// are connected. It must not read every phone's model and version to do
// it: the idle sweep retries a stale launch record every minute, and each
// round used to wake the owner's phone over Wi-Fi.
func TestResolvingAnUnknownRefReadsNoPhoneProperties(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CALLS", filepath.Join(dir, "calls"))
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(`#!/bin/sh
echo "$*" >> "$CALLS"
case "$*" in
"devices -l")
  echo "List of devices attached"
  echo "FOLDSERIAL device usb:1-1 product:yogi model:Fold device:yogi transport_id:3"
  echo "LABSERIAL device usb:1-2 product:p model:Lab device:p transport_id:4"
  ;;
*"ro.product.model"*) echo "Phone" ;;
*"ro.build.version.release"*) echo "17" ;;
esac
`), 0755); err != nil {
		t.Fatal(err)
	}
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, device.NewAndroidAdapter())
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json"), []byte(inUseInventory), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, platform, id, err := h.resolveUninventoried("LABSERIAL"); err != nil || platform != "android" || id != "LABSERIAL" {
		t.Fatalf("a connected serial should still resolve: %q %q %v", platform, id, err)
	}
	if _, _, _, err := h.resolveUninventoried("/no/such/binary"); err == nil {
		t.Fatal("an unknown ref should be refused")
	}
	calls, _ := os.ReadFile(os.Getenv("CALLS"))
	if strings.Contains(string(calls), "getprop") {
		t.Fatalf("resolving a ref read phone properties:\n%s", calls)
	}
}

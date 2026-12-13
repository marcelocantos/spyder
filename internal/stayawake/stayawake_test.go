// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package stayawake

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// Real output from the lab S21 (2026-12-13), trimmed.
const s21History = `  History (stay_on_while_plugged_in)
    time:12-13 18:24:04.211 mode:update oldValue:0 newValue:2 package:android
    time:12-13 18:25:09.543 mode:update oldValue:2 newValue:0 package:android
    time:12-13 18:27:34.550 mode:update oldValue:0 newValue:2 package:android
    time:12-13 18:28:41.435 mode:update oldValue:2 newValue:0 package:android
    time:12-13 19:24:29.749 mode:update oldValue:0 newValue:15 package:android

_id:64 name:navigationbar_unlock_with_home_button pkg:android value:0
`

func TestParseHistory(t *testing.T) {
	now := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)
	got := ParseHistory(s21History, now, time.UTC)
	if len(got) != 5 {
		t.Fatalf("want 5 changes, got %d: %+v", len(got), got)
	}
	want := Change{At: time.Date(2026, 12, 13, 18, 25, 9, 543e6, time.UTC), Old: 2, New: 0, Package: "android"}
	if got[1] != want {
		t.Fatalf("second change: got %+v want %+v", got[1], want)
	}
	c, ok := LastClear(got)
	if !ok || !c.At.Equal(time.Date(2026, 12, 13, 18, 28, 41, 435e6, time.UTC)) {
		t.Fatalf("last clear: %+v %v", c, ok)
	}
	if w := OwnValue(15, got); w != 15 {
		t.Fatalf("own value %d, want 15", w)
	}
	// Rigs toggled 0↔2 earlier; none of that is merged in.
	if w := OwnValue(0, got[:4]); w != 2 {
		t.Fatalf("own value after a clear of 2: %d, want 2", w)
	}
}

// A rig's `svc power stayon usb` writes 2 over the owner's 15 (the A9,
// 2026-12-13): not off, but narrowed, so it counts as a clear and the
// restore target stays 15.
func TestNarrowedCountsAsCleared(t *testing.T) {
	hist := []Change{
		{At: time.Unix(100, 0), Old: 0, New: 15},
		{At: time.Unix(200, 0), Old: 15, New: 2},
	}
	if Covers(2, 15) {
		t.Fatal("2 must not cover 15")
	}
	if !Covers(15, 15) || !Covers(15, 2) || Covers(0, 2) {
		t.Fatal("Covers")
	}
	c, ok := LastClear(hist)
	if !ok || c.New != 2 {
		t.Fatalf("narrowing not found as a clear: %+v", c)
	}
	if w := OwnValue(2, hist); w != 15 {
		t.Fatalf("own value %d, want 15", w)
	}
	// A holder that widened 2 to 6 is not an own value to keep.
	if w := OwnValue(6, []Change{{Old: 2, New: 6}}); w != 6 {
		t.Fatalf("a widening ends the walk: %d", w)
	}
}

func TestDeviceTimeYearRollover(t *testing.T) {
	now := time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	got := ParseHistory("History (stay_on_while_plugged_in)\n time:12-31 23:59:00.000 mode:update oldValue:15 newValue:0 package:android\n", now, time.UTC)
	if len(got) != 1 || got[0].At.Year() != 2026 {
		t.Fatalf("got %+v", got)
	}
}

func TestParseAsleep(t *testing.T) {
	out := "  mWakefulness=Asleep\n  mWakefulness=0\n User \"Owner\" (id=0, flags=0x13) (current): trusted=0, trustManaged=0, deviceLocked=0, isActiveUnlockRunning=0, strongAuthRequired=0\n"
	asleep, unlocked, err := ParseAsleep(out)
	if err != nil || !asleep || !unlocked {
		t.Fatalf("asleep=%v unlocked=%v err=%v", asleep, unlocked, err)
	}
	asleep, unlocked, _ = ParseAsleep("mWakefulness=Awake\n (current): deviceLocked=1,\n")
	if asleep || unlocked {
		t.Fatalf("awake and locked: asleep=%v unlocked=%v", asleep, unlocked)
	}
}

func TestParseAttached(t *testing.T) {
	out := "List of devices attached\nR5CR112X76K\tdevice\nemulator-5554\tdevice\n192.168.1.5:5555\tdevice\nadb-X._adb-tls-connect._tcp\tdevice\nRFCX\tunauthorized\nR8YY\tdevice\n\n"
	got := ParseAttached(out)
	if len(got) != 2 || got[0] != "R5CR112X76K" || got[1] != "R8YY" {
		t.Fatalf("got %v", got)
	}
}

// History moves device timestamps onto the Mac's clock: a device whose
// clock is 400 ms behind stamps a change 400 ms early.
func TestHistoryCorrectsClockOffset(t *testing.T) {
	adb := func(ctx context.Context, args ...string) ([]byte, error) {
		dev := time.Now().Add(-400 * time.Millisecond)
		return []byte("device_now_ms=" + strconv.FormatInt(dev.UnixMilli(), 10) + "\n  History (stay_on_while_plugged_in)\n    time:12-13 18:25:09.543 mode:update oldValue:15 newValue:0 package:android\n"), nil
	}
	now := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)
	got, err := History(context.Background(), adb, "X", now, time.UTC)
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %v", got, err)
	}
	want := time.Date(2026, 12, 13, 18, 25, 9, 943e6, time.UTC)
	if d := got[0].At.Sub(want); d < -50*time.Millisecond || d > 50*time.Millisecond {
		t.Fatalf("corrected to %v, want about %v", got[0].At, want)
	}
}

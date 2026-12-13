// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/reservations"
)

// fakeStayOnDevice is an Android device's stay-awake setting, its
// settings history, and its screen.
type fakeStayOnDevice struct {
	value    int
	history  []string
	asleep   bool
	unlocked bool
	writes   []int
	woken    int
}

type fakeStayOn struct {
	mu   sync.Mutex
	now  *time.Time
	devs map[string]*fakeStayOnDevice
}

// clear simulates a rig's teardown writing v at the current time.
func (f *fakeStayOn) set(serial string, v int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.devs[serial]
	f.devs[serial].history = append(d.history, fmt.Sprintf("    time:%s mode:update oldValue:%d newValue:%d package:android",
		f.now.UTC().Format("01-02 15:04:05.000"), d.value, v))
	d.value = v
}

func (f *fakeStayOn) adb(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	serial, cmd := args[1], strings.Join(args[3:], " ")
	d, ok := f.devs[serial]
	if !ok {
		return nil, errors.New("device not found")
	}
	switch {
	case cmd == "settings get global stay_on_while_plugged_in":
		return []byte(strconv.Itoa(d.value) + "\n"), nil
	case strings.HasPrefix(cmd, "settings put global stay_on_while_plugged_in "):
		v, _ := strconv.Atoi(strings.TrimPrefix(cmd, "settings put global stay_on_while_plugged_in "))
		d.writes = append(d.writes, v)
		d.value = v
		return nil, nil
	case strings.Contains(cmd, "History (stay_on_while_plugged_in)"):
		return []byte("  History (stay_on_while_plugged_in)\n" + strings.Join(d.history, "\n") + "\n\n_id:1 name:x\n"), nil
	case strings.Contains(cmd, "mWakefulness"):
		wake, locked := "Awake", "1"
		if d.asleep {
			wake = "Asleep"
		}
		if d.unlocked {
			locked = "0"
		}
		return []byte("  mWakefulness=" + wake + "\n User (current): trusted=0, deviceLocked=" + locked + ", x=0\n"), nil
	case cmd == "input keyevent KEYCODE_WAKEUP":
		d.woken++
		d.asleep = false
		return nil, nil
	}
	return nil, errors.New("unexpected adb " + cmd)
}

type recordingBanner struct {
	mu   sync.Mutex
	msgs []string
}

func (r *recordingBanner) Notify(key, title, message string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, title+" | "+message)
	return nil
}
func (r *recordingBanner) Clear(string) error { return nil }

// TestStayAwake_RestoredAndBlamed: a lab phone whose stay-awake a holder
// clears gets its own value back on the next pass, its screen is woken
// before it locks, and a notification names the holder. A narrowed value
// (svc power stayon usb: 15 → 2) is restored to 15, not left at 2. The
// owner's Fold and an opted-out device are never touched.
func TestStayAwake_RestoredAndBlamed(t *testing.T) {
	h := newTestHandler(t)
	inv := `[
  {"alias": "S21", "platform": "android", "android_serial": "R5CR112X76K"},
  {"alias": "Fold", "platform": "android", "android_serial": "FOLD1", "tags": ["personal"], "attrs": {"availability": "personal-daily"}},
  {"alias": "Kept", "platform": "android", "android_serial": "OPT1", "attrs": {"stay_awake": "off"}}
]`
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json"), []byte(inv), 0o600); err != nil {
		t.Fatal(err)
	}
	h.android = &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{
			{UUID: "R5CR112X76K", Platform: "android", Model: "SM-G9980"},
			{UUID: "FOLD1", Platform: "android", Model: "Pixel Fold"},
			{UUID: "OPT1", Platform: "android", Model: "Pixel"},
		}, nil
	}}
	store, err := reservations.New("", reservations.WithNormalizer(h.canonicalDevice))
	if err != nil {
		t.Fatal(err)
	}
	h.reservations = store

	now := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	f := &fakeStayOn{now: &now, devs: map[string]*fakeStayOnDevice{
		"R5CR112X76K": {value: 15},
		"FOLD1":       {value: 0},
		"OPT1":        {value: 0},
	}}
	banner := &recordingBanner{}
	pass := h.SetStayAwakeForTest(f.adb, func() time.Time { return now }, banner)
	statePath := filepath.Join(t.TempDir(), "stay-awake.json")
	h.SetStayAwakeStatePath(statePath)

	pass(context.Background()) // first sight: learns 15, writes nothing
	if w := f.devs["R5CR112X76K"].writes; len(w) != 0 {
		t.Fatalf("first sight wrote %v", w)
	}

	// A run reserves the phone, its teardown clears stay-awake, and the
	// screen sleeps before spyder's next pass, still unlocked.
	if _, err := store.Acquire("S21", "pad-lab-123", time.Hour, "smoke"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	f.set("R5CR112X76K", 0)
	f.devs["R5CR112X76K"].asleep, f.devs["R5CR112X76K"].unlocked = true, true
	now = now.Add(2 * time.Second)
	if err := store.Release("S21", "pad-lab-123"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Second)
	pass(context.Background())

	s21 := f.devs["R5CR112X76K"]
	if s21.value != 15 || len(s21.writes) != 1 || s21.writes[0] != 15 {
		t.Fatalf("S21 not restored to 15: value %d writes %v", s21.value, s21.writes)
	}
	if s21.woken != 1 {
		t.Fatalf("S21 screen not woken before it locked: woken %d", s21.woken)
	}
	if len(banner.msgs) != 1 || !strings.Contains(banner.msgs[0], "pad-lab-123") || !strings.Contains(banner.msgs[0], "S21") {
		t.Fatalf("notification should name the device and the holder: %v", banner.msgs)
	}
	st := h.stayAwakeStatusFor("R5CR112X76K")
	if st == nil || st.Restores != 1 || !strings.Contains(st.LastClearedBy, "pad-lab-123") || st.LastClearedAt == nil {
		t.Fatalf("device row status: %+v", st)
	}

	// Long after the release, svc power stayon usb narrows 15 to 2:
	// restored to 15, and no holder is blamed.
	now = now.Add(10 * time.Minute)
	f.set("R5CR112X76K", 2)
	now = now.Add(time.Second)
	pass(context.Background())
	if s21.value != 15 {
		t.Fatalf("narrowed value left at %d, want 15", s21.value)
	}
	if !strings.Contains(h.stayAwakeStatusFor("R5CR112X76K").LastClearedBy, "outside any reservation") {
		t.Fatalf("blame without a holder: %q", h.stayAwakeStatusFor("R5CR112X76K").LastClearedBy)
	}

	for _, serial := range []string{"FOLD1", "OPT1"} {
		if d := f.devs[serial]; len(d.writes) != 0 || d.value != 0 {
			t.Fatalf("%s touched: %+v", serial, d)
		}
		if h.stayAwakeStatusFor(serial) != nil {
			t.Fatalf("%s shows a stay_awake block", serial)
		}
	}

	// The learned value survives a restart, after rigs have pushed the
	// owner's 15 out of Android's short history.
	data, err := os.ReadFile(statePath)
	if err != nil || !strings.Contains(string(data), `"R5CR112X76K": 15`) {
		t.Fatalf("state not persisted: %s %v", data, err)
	}
}

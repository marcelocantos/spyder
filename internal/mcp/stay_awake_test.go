// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
	now  func() time.Time
	devs map[string]*fakeStayOnDevice
	// readDelay makes every settings read take this long (cadence test).
	readDelay time.Duration
	// putGate, when set, blocks every settings write until it is closed;
	// putStarted is signalled when a write begins.
	putGate    chan struct{}
	putStarted chan string
}

// set simulates a rig writing v at the current time.
func (f *fakeStayOn) set(serial string, v int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.devs[serial]
	d.history = append(d.history, fmt.Sprintf("    time:%s mode:update oldValue:%d newValue:%d package:android",
		f.now().UTC().Format("01-02 15:04:05.000"), d.value, v))
	d.value = v
}

func (f *fakeStayOn) get(serial string) fakeStayOnDevice {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.devs[serial]
}

func (f *fakeStayOn) adb(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) == 1 && args[0] == "devices" {
		f.mu.Lock()
		defer f.mu.Unlock()
		serials := make([]string, 0, len(f.devs))
		for s := range f.devs {
			serials = append(serials, s)
		}
		sort.Strings(serials)
		out := "List of devices attached\n"
		for _, s := range serials {
			out += s + "\tdevice\n"
		}
		return []byte(out + "emulator-5554\tdevice\n"), nil
	}
	serial, cmd := args[1], strings.Join(args[3:], " ")
	switch {
	case cmd == "settings get global stay_on_while_plugged_in":
		if f.readDelay > 0 {
			time.Sleep(f.readDelay)
		}
	case strings.HasPrefix(cmd, "settings put global stay_on_while_plugged_in "):
		if f.putGate != nil {
			if f.putStarted != nil {
				f.putStarted <- serial
			}
			select {
			case <-f.putGate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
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

func (r *recordingBanner) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

// stayAwakeRig is a handler with a lab inventory, a reservation store
// and fake devices. The S21 starts at its own value, 15.
type stayAwakeRig struct {
	h      *Handler
	store  *reservations.Store
	f      *fakeStayOn
	banner *recordingBanner
	pass   func(context.Context)
	clock  *testClock
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newStayAwakeRig(t *testing.T, extra string, devs map[string]*fakeStayOnDevice) *stayAwakeRig {
	t.Helper()
	h := newTestHandler(t)
	inv := `[
  {"alias": "S21", "platform": "android", "android_serial": "R5CR112X76K"},
  {"alias": "Fold", "platform": "android", "android_serial": "FOLD1", "tags": ["personal"], "attrs": {"availability": "personal-daily"}},
  {"alias": "Kept", "platform": "android", "android_serial": "OPT1", "attrs": {"stay_awake": "off"}}` + extra + `
]`
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json"), []byte(inv), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &testClock{t: time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)}
	store, err := reservations.New("", reservations.WithNormalizer(h.canonicalDevice), reservations.WithNow(clock.now))
	if err != nil {
		t.Fatal(err)
	}
	h.reservations = store
	if devs == nil {
		devs = map[string]*fakeStayOnDevice{}
	}
	for serial, d := range map[string]*fakeStayOnDevice{
		"R5CR112X76K": {value: 15},
		"FOLD1":       {value: 0},
		"OPT1":        {value: 0},
	} {
		if devs[serial] == nil {
			devs[serial] = d
		}
	}
	f := &fakeStayOn{now: clock.now, devs: devs}
	banner := &recordingBanner{}
	pass := h.SetStayAwakeForTest(f.adb, clock.now, banner)
	return &stayAwakeRig{h: h, store: store, f: f, banner: banner, pass: pass, clock: clock}
}

// TestStayAwake_RestoredAndBlamed: a lab phone whose stay-awake its
// holder clears gets its own value back on the next pass, its screen is
// woken before it locks, and a notification names the holder. A narrowed
// value (svc power stayon usb: 15 → 2) is restored to 15. The owner's
// Fold and an opted-out device are never touched, and the own value
// survives a restart.
func TestStayAwake_RestoredAndBlamed(t *testing.T) {
	r := newStayAwakeRig(t, "", nil)
	statePath := filepath.Join(t.TempDir(), "stay-awake.json")
	r.h.SetStayAwakeStatePath(statePath)

	r.pass(context.Background()) // first sight: learns 15, writes nothing
	if w := r.f.get("R5CR112X76K").writes; len(w) != 0 {
		t.Fatalf("first sight wrote %v", w)
	}

	if _, err := r.store.Acquire("S21", "pad-lab-123", time.Hour, "smoke"); err != nil {
		t.Fatal(err)
	}
	r.clock.add(time.Minute)
	r.f.set("R5CR112X76K", 0)
	r.f.mu.Lock()
	r.f.devs["R5CR112X76K"].asleep, r.f.devs["R5CR112X76K"].unlocked = true, true
	r.f.mu.Unlock()
	r.clock.add(3 * time.Second)
	r.pass(context.Background())

	s21 := r.f.get("R5CR112X76K")
	if s21.value != 15 || len(s21.writes) != 1 || s21.writes[0] != 15 {
		t.Fatalf("S21 not restored to 15: value %d writes %v", s21.value, s21.writes)
	}
	if s21.woken != 1 {
		t.Fatalf("S21 screen not woken before it locked: woken %d", s21.woken)
	}
	if msgs := r.banner.all(); len(msgs) != 1 || !strings.Contains(msgs[0], "pad-lab-123") || !strings.Contains(msgs[0], "S21") {
		t.Fatalf("notification should name the device and the holder: %v", msgs)
	}
	st := r.h.stayAwakeStatusFor("R5CR112X76K")
	if st == nil || st.Restores != 1 || !strings.HasPrefix(st.LastClearedBy, "reservation holder pad-lab-123 (via") || st.LastClearedAt == nil {
		t.Fatalf("device row status: %+v", st)
	}
	if err := r.store.Release("S21", "pad-lab-123"); err != nil {
		t.Fatal(err)
	}

	// Long after, with nobody holding it, svc power stayon usb narrows 15
	// to 2: restored to 15, and no holder is blamed.
	r.clock.add(10 * time.Minute)
	r.f.set("R5CR112X76K", 2)
	r.clock.add(time.Second)
	r.pass(context.Background())
	if v := r.f.get("R5CR112X76K").value; v != 15 {
		t.Fatalf("narrowed value left at %d, want 15", v)
	}
	if by := r.h.stayAwakeStatusFor("R5CR112X76K").LastClearedBy; !strings.Contains(by, "outside any reservation") {
		t.Fatalf("blame without a holder: %q", by)
	}

	for _, serial := range []string{"FOLD1", "OPT1"} {
		if d := r.f.get(serial); len(d.writes) != 0 || d.value != 0 {
			t.Fatalf("%s touched: %+v", serial, d)
		}
		if r.h.stayAwakeStatusFor(serial) != nil {
			t.Fatalf("%s shows a stay_awake block", serial)
		}
	}
	data, err := os.ReadFile(statePath)
	var wants map[string]int
	if err != nil || json.Unmarshal(data, &wants) != nil || wants["R5CR112X76K"] != 15 {
		t.Fatalf("state not persisted: %s %v", data, err)
	}
}

// TestStayAwake_HandoffWaitsForRestore forces the interleaving: the
// holder clears stay-awake and releases while a waiter queues; spyder's
// restore is held mid-write. Until it finishes, the device is settling:
// the waiter is not granted and a poller cannot take it. Once the
// restore finishes, the waiter gets a device with stay-awake back.
func TestStayAwake_HandoffWaitsForRestore(t *testing.T) {
	shortQueueTimes(t)
	r := newStayAwakeRig(t, "", nil)
	r.pass(context.Background()) // learn 15
	if _, err := r.store.Acquire("S21", "holder", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	r.f.set("R5CR112X76K", 0) // teardown clears it

	type result struct {
		text  string
		isErr bool
	}
	waiter := make(chan result, 1)
	text, isErr, err := queueCall(r.h, "reserve", map[string]any{"device": "S21", "owner": "next", "wait_seconds": 60.0})
	if err != nil || isErr {
		t.Fatalf("join: %v %s", err, text)
	}
	var st queueStatus
	_ = json.Unmarshal([]byte(text), &st)
	go func() {
		for {
			text, isErr, _ := queueCall(r.h, "reserve", map[string]any{"device": "S21", "owner": "next", "ticket": st.Ticket})
			if isErr || !strings.Contains(text, `"queued": true`) {
				waiter <- result{text, isErr}
				return
			}
		}
	}()

	r.f.mu.Lock()
	r.f.putGate = make(chan struct{})
	r.f.putStarted = make(chan string, 1)
	r.f.mu.Unlock()
	released := make(chan struct{})
	go func() {
		_, _, _ = queueCall(r.h, "release", map[string]any{"device": "S21", "owner": "holder"})
		close(released)
	}()
	select {
	case <-r.f.putStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("restore never started")
	}
	// Mid-restore: settling, nobody gets it.
	if cur, ok := r.store.Get("S21"); !ok || !cur.IsSettling() {
		t.Fatalf("device not settling mid-restore: %+v", cur)
	}
	if _, err := r.store.Acquire("S21", "poller", time.Minute, ""); !reservations.IsConflict(err) {
		t.Fatalf("poller took the device mid-restore: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	select {
	case res := <-waiter:
		t.Fatalf("waiter served before the restore finished: %s", res.text)
	default:
	}
	close(r.f.putGate)
	<-released
	select {
	case res := <-waiter:
		if res.isErr || !strings.Contains(res.text, `"owner": "next"`) {
			t.Fatalf("waiter not served: %s", res.text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter never served")
	}
	if v := r.f.get("R5CR112X76K").value; v != 15 {
		t.Fatalf("handed over with stay-awake at %d", v)
	}
}

// TestStayAwake_AllowSleepLease: a holder testing sleep reserves with
// allow_sleep and narrows the setting; spyder leaves it alone for that
// lease, restores the own value (15, not the holder's 1) when the lease
// ends, and does not learn the holder's value.
func TestStayAwake_AllowSleepLease(t *testing.T) {
	r := newStayAwakeRig(t, "", nil)
	r.pass(context.Background())
	text, isErr, err := queueCall(r.h, "reserve", map[string]any{"device": "S21", "owner": "sleep-test", "allow_sleep": true})
	if err != nil || isErr || !strings.Contains(text, `"allow_sleep": true`) {
		t.Fatalf("reserve allow_sleep: %v %s", err, text)
	}
	r.f.set("R5CR112X76K", 1)
	r.pass(context.Background())
	if v := r.f.get("R5CR112X76K").value; v != 1 {
		t.Fatalf("restored during an allow_sleep lease: %d", v)
	}
	if st := r.h.stayAwakeStatusFor("R5CR112X76K"); st.PausedBy != "sleep-test" || st.Value != 1 {
		t.Fatalf("status does not say who paused it: %+v", st)
	}
	r.f.set("R5CR112X76K", 0)
	if _, isErr, _ := queueCall(r.h, "release", map[string]any{"device": "S21", "owner": "sleep-test"}); isErr {
		t.Fatal("release failed")
	}
	if v := r.f.get("R5CR112X76K").value; v != 15 {
		t.Fatalf("not restored to the own value on release: %d", v)
	}
	if st := r.h.stayAwakeStatusFor("R5CR112X76K"); st.Want != 15 || st.PausedBy != "" {
		t.Fatalf("holder's value learned or pause kept: %+v", st)
	}
}

// TestStayAwake_PassCadence: eight lab devices whose reads take 400 ms
// each are all checked within one pass well inside the 5 s cycle,
// because a pass checks several at once and lists devices cheaply.
func TestStayAwake_PassCadence(t *testing.T) {
	var extra strings.Builder
	devs := map[string]*fakeStayOnDevice{}
	for i := range 7 {
		serial := fmt.Sprintf("LAB%d", i)
		fmt.Fprintf(&extra, ",\n  {\"alias\": \"Lab%d\", \"platform\": \"android\", \"android_serial\": %q}", i, serial)
		devs[serial] = &fakeStayOnDevice{value: 15}
	}
	r := newStayAwakeRig(t, extra.String(), devs)
	r.f.readDelay = 400 * time.Millisecond
	start := time.Now()
	r.pass(context.Background())
	took := time.Since(start)
	s := r.h.stayAwake()
	s.mu.Lock()
	stats := s.lastPass
	s.mu.Unlock()
	if stats.Devices != 8 {
		t.Fatalf("pass checked %d devices, want 8 (7 lab + S21)", stats.Devices)
	}
	if took > 2*time.Second {
		t.Fatalf("pass over 8 devices took %v; serial checks would take 3.2s", took)
	}
	t.Logf("pass over 8 devices with 400 ms reads: %v", took.Round(time.Millisecond))
}

// TestStayAwake_BlamePrefersExactLease: a clear inside B's lease, 10 s
// after A released, is B's, not A's.
func TestStayAwake_BlamePrefersExactLease(t *testing.T) {
	r := newStayAwakeRig(t, "", nil)
	base := r.clock.now()
	note := func(kind, owner string, at time.Time) {
		r.clock.mu.Lock()
		r.clock.t = at
		r.clock.mu.Unlock()
		r.h.noteLeaseForStayAwake(kind, reservations.Reservation{Device: "S21", Owner: owner})
	}
	note("acquired", "A", base)
	note("released", "A", base.Add(10*time.Minute))
	note("acquired", "B", base.Add(10*time.Minute+5*time.Second))
	clearedAt := base.Add(10*time.Minute + 10*time.Second)
	r.clock.add(time.Hour) // B still holds it now
	if by := r.h.blameStayAwake("R5CR112X76K", clearedAt, "android"); !strings.HasPrefix(by, "reservation holder B (via") {
		t.Fatalf("blamed %q, want B", by)
	}
	// Between the two leases, 3 s after A ended and 2 s before B began:
	// the nearer lease, B, flagged as near rather than exact.
	if by := r.h.blameStayAwake("R5CR112X76K", base.Add(10*time.Minute+3*time.Second), "android"); !strings.Contains(by, "holder B (within 2s") {
		t.Fatalf("near blame: %q", by)
	}
}

// TestSettle_HolderStateEndsBeforeHandoff: a lease is not over until its
// cleanup is. The holder's player forward is torn down while the device
// is settling, before the next holder gets it, and the next holder's own
// forward survives the handoff. Expiry goes through the same settling.
func TestSettle_HolderStateEndsBeforeHandoff(t *testing.T) {
	r := newStayAwakeRig(t, "", nil)
	var mu sync.Mutex
	var order []string
	log := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
	r.store.AddOnChange(func(kind string, res reservations.Reservation) {
		if kind == "settled" || kind == "acquired" {
			log(kind + ":" + res.Owner)
		}
	})

	if _, err := r.store.Acquire("S21", "A", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	r.h.playerForwards.replace("R5CR112X76K", func() { log("forward-A-cleaned") })
	if _, isErr, _ := queueCall(r.h, "release", map[string]any{"device": "S21", "owner": "A"}); isErr {
		t.Fatal("release failed")
	}
	if _, err := r.store.Acquire("S21", "B", time.Hour, ""); err != nil {
		t.Fatalf("not handed on after release: %v", err)
	}
	bCleaned := false
	r.h.playerForwards.replace("R5CR112X76K", func() { bCleaned = true })
	mu.Lock()
	got := strings.Join(order, " ")
	mu.Unlock()
	if !strings.Contains(got, "forward-A-cleaned settled:"+reservations.SettlingOwner+" acquired:B") {
		t.Fatalf("cleanup not before handoff: %s", got)
	}
	if bCleaned {
		t.Fatal("the next holder's forward was torn down")
	}

	// B's lease expires: settling ends B's forward too, then hands on.
	// The daemon's own pollers may notice the expiry and finish settling
	// before this goroutine looks, so the proof that expiry went through
	// settling is the "settled" event, not catching the hold in place.
	mu.Lock()
	before := len(order)
	mu.Unlock()
	r.clock.add(2 * time.Hour)
	if res, ok := r.store.Get("S21"); ok && !res.IsSettling() {
		t.Fatalf("expired lease neither settling nor settled: %+v", res)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		if _, ok := r.store.Get("S21"); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired lease never settled")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !bCleaned {
		t.Fatal("expiry did not end the holder's forward")
	}
	mu.Lock()
	after := strings.Join(order[before:], " ")
	mu.Unlock()
	if !strings.Contains(after, "settled:"+reservations.SettlingOwner) {
		t.Fatalf("expiry did not pass through settling: %s", after)
	}
}

// TestSettle_HolderWideningUndone: a device whose own value is 2; its
// holder widens it to 3 and releases. Settling puts back exactly 2 (the
// device was still held then), and 3 is never taken as its own value.
func TestSettle_HolderWideningUndone(t *testing.T) {
	r := newStayAwakeRig(t, "", map[string]*fakeStayOnDevice{"R5CR112X76K": {value: 2}})
	r.pass(context.Background()) // learns 2
	if _, err := r.store.Acquire("S21", "widener", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	r.f.set("R5CR112X76K", 3)
	r.pass(context.Background()) // held: 3 covers 2, left alone, not adopted
	if st := r.h.stayAwakeStatusFor("R5CR112X76K"); st.Want != 2 {
		t.Fatalf("holder's widening adopted during the lease: %+v", st)
	}
	if _, isErr, _ := queueCall(r.h, "release", map[string]any{"device": "S21", "owner": "widener"}); isErr {
		t.Fatal("release failed")
	}
	if v := r.f.get("R5CR112X76K").value; v != 2 {
		t.Fatalf("settling left the holder's %d, want the own value 2", v)
	}
	r.pass(context.Background())
	if st := r.h.stayAwakeStatusFor("R5CR112X76K"); st.Want != 2 || st.Value != 2 {
		t.Fatalf("after handoff: %+v", st)
	}
}

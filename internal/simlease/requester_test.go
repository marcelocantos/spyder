// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package simlease

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/requester"
)

const reqSimUDID = "AAAAAAAA-0000-4000-8000-0000000000a1"

func acquireWith(t *testing.T, m *Manager, r *requester.Info) Lease {
	t.Helper()
	l, err := m.Acquire(ctx, AcquireArgs{DeviceType: "iPhone 16 Pro", Runtime: "18.6", Owner: "agent-a", Requester: r})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLeaseRecordsRequesterPersistsAndSurvivesRenew(t *testing.T) {
	f := &fakeSimctl{}
	f.add(reqSimUDID, "mine", iphone16, runtime18, "Shutdown")
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	path := filepath.Join(t.TempDir(), "leases.json")
	m := newManager(t, f, c, path)

	asked := requester.Info{PID: 4242, T3ThreadID: "thread-1", Name: "claude"}
	l := acquireWith(t, m, &asked)
	if l.Requester == nil || *l.Requester != asked {
		t.Fatalf("requester = %+v, want %+v", l.Requester, asked)
	}

	// Mutating the caller's value afterwards must not change the lease.
	asked.PID = 1
	// Renewal, explicit and by re-acquire from someone else's requester,
	// leaves it alone.
	c.t = c.t.Add(time.Minute)
	if _, err := m.Renew(l.ID, "agent-a", time.Hour); err != nil {
		t.Fatal(err)
	}
	other := requester.Info{PID: 9, Name: "other"}
	acquireWith(t, m, &other)

	want := requester.Info{PID: 4242, T3ThreadID: "thread-1", Name: "claude"}
	if got := m.Status(ctx).Leases[0].Requester; got == nil || *got != want {
		t.Fatalf("after renew requester = %+v, want %+v", got, want)
	}

	// A fresh Manager on the same file (a daemon restart) still has it.
	m2 := newManager(t, f, c, path)
	if got := m2.Status(ctx).Leases[0].Requester; got == nil || *got != want {
		t.Fatalf("after reload requester = %+v, want %+v", got, want)
	}
}

func TestUnknownRequesterIsOmitted(t *testing.T) {
	f := &fakeSimctl{}
	f.add(reqSimUDID, "mine", iphone16, runtime18, "Shutdown")
	m := newManager(t, f, &clock{t: time.Unix(1_800_000_000, 0)}, "")
	for name, r := range map[string]*requester.Info{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			m.mu.Lock()
			m.leases = map[string]*Lease{}
			m.mu.Unlock()
			l := acquireWith(t, m, r)
			if l.Requester != nil {
				t.Fatalf("requester = %+v, want nil", l.Requester)
			}
			raw, _ := json.Marshal(l)
			for _, key := range []string{`"requester"`, `"avd"`, `"pid"`} {
				if strings.Contains(string(raw), key) {
					t.Fatalf("%s present in %s", key, raw)
				}
			}
		})
	}
}

func TestPartialRequesterOmitsUnknownFields(t *testing.T) {
	f := &fakeSimctl{}
	f.add(reqSimUDID, "mine", iphone16, runtime18, "Shutdown")
	m := newManager(t, f, &clock{t: time.Unix(1_800_000_000, 0)}, "")
	l := acquireWith(t, m, &requester.Info{PID: 77})
	raw, _ := json.Marshal(l.Requester)
	if string(raw) != `{"pid":77}` {
		t.Fatalf("requester JSON = %s", raw)
	}
}

func TestAttachEmulatorRecordsAVDAndPID(t *testing.T) {
	f := &fakeSimctl{}
	f.add(reqSimUDID, "mine", iphone16, runtime18, "Shutdown")
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	path := filepath.Join(t.TempDir(), "leases.json")
	droid := &fakeAndroid{avds: []AVD{
		{Name: "spyder_fold", Running: true, PID: 31337},
		{Name: "idle_avd"},
	}}
	m, err := New(&Args{Simctl: f, Path: path, Now: c.now, Android: droid})
	if err != nil {
		t.Fatal(err)
	}
	l := acquireWith(t, m, nil)

	if err := m.AttachEmulator(ctx, l.ID, "spyder_fold"); err != nil {
		t.Fatal(err)
	}
	got := m.Status(ctx).Leases[0]
	if got.AVD != "spyder_fold" || got.PID != 31337 {
		t.Fatalf("lease avd/pid = %q/%d", got.AVD, got.PID)
	}

	// A stopped AVD records its name and no pid.
	if err := m.AttachEmulator(ctx, l.ID, "idle_avd"); err != nil {
		t.Fatal(err)
	}
	if got := m.Status(ctx).Leases[0]; got.AVD != "idle_avd" || got.PID != 0 {
		t.Fatalf("stopped AVD lease avd/pid = %q/%d", got.AVD, got.PID)
	}
	raw, _ := json.Marshal(m.Status(ctx).Leases[0])
	if strings.Contains(string(raw), `"pid"`) {
		t.Fatalf("unknown pid serialised: %s", raw)
	}

	// Persisted, and untouched by a renewal.
	if err := m.AttachEmulator(ctx, l.ID, "spyder_fold"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Renew(l.ID, "agent-a", time.Hour); err != nil {
		t.Fatal(err)
	}
	m2, err := New(&Args{Simctl: f, Path: path, Now: c.now, Android: droid})
	if err != nil {
		t.Fatal(err)
	}
	if got := m2.Status(ctx).Leases[0]; got.AVD != "spyder_fold" || got.PID != 31337 {
		t.Fatalf("after reload avd/pid = %q/%d", got.AVD, got.PID)
	}

	if err := m.AttachEmulator(ctx, "nope", "spyder_fold"); err == nil {
		t.Fatal("unknown lease must fail")
	}
}

// --- emulator boot records (🎯T307) -----------------------------------

// RunningEmulators makes fakeAndroid an EmulatorLister.
func (f *fakeAndroid) RunningEmulators(context.Context) (map[string]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for _, a := range f.avds {
		if a.Running {
			out[a.Name] = a.PID
		}
	}
	return out, nil
}

func newBootManager(t *testing.T, droid *fakeAndroid, f *fakeSimctl, c *clock, alive func(int) bool) (*Manager, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "leases.json")
	m, err := New(&Args{Simctl: f, Path: path, Now: c.now, Android: droid, PIDAlive: alive})
	if err != nil {
		t.Fatal(err)
	}
	return m, path
}

func TestBootRecordCarriesRequesterAVDAndPID(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	droid := &fakeAndroid{avds: []AVD{{Name: "spyder_fold", Running: true, PID: 31337}}}
	m, path := newBootManager(t, droid, &fakeSimctl{}, c, func(int) bool { return true })

	asked := requester.Info{PID: 4242, T3ThreadID: "thread-1", Name: "claude"}
	m.RecordEmulatorBoot(EmulatorBoot{AVD: "spyder_fold", PID: 500, Owner: "agent", Requester: &asked})

	// Listing swaps the launcher pid for the qemu pid.
	rows := m.Status(ctx).Leases
	if len(rows) != 1 {
		t.Fatalf("leases = %+v", rows)
	}
	r := rows[0]
	if r.AVD != "spyder_fold" || r.PID != 31337 || r.Name != "spyder_fold" || r.Owner != "agent" ||
		r.Action != ActionBooted || r.Requester == nil || *r.Requester != asked || !r.Descriptive {
		t.Fatalf("row = %+v", r)
	}
	raw, _ := json.Marshal(r)
	t.Logf("android sim_leases row: %s", raw)

	// Persisted.
	m2, err := New(&Args{Simctl: f0(), Path: path, Now: c.now, Android: droid})
	if err != nil {
		t.Fatal(err)
	}
	if got := m2.Status(ctx).Leases; len(got) != 1 || got[0].AVD != "spyder_fold" || got[0].PID != 31337 {
		t.Fatalf("after reload = %+v", got)
	}
}

func f0() *fakeSimctl { return &fakeSimctl{} }

func TestForgetEmulatorRemovesRecord(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	m, path := newBootManager(t, &fakeAndroid{}, &fakeSimctl{}, c, func(int) bool { return true })
	m.RecordEmulatorBoot(EmulatorBoot{AVD: "a", PID: 5, Owner: "o"})
	m.RecordEmulatorBoot(EmulatorBoot{AVD: "b", PID: 6, Owner: "o"})
	m.ForgetEmulator("a")
	rows := m.Status(ctx).Leases
	if len(rows) != 1 || rows[0].AVD != "b" {
		t.Fatalf("rows = %+v", rows)
	}
	m2, _ := New(&Args{Simctl: f0(), Path: path, Now: c.now, PIDAlive: func(int) bool { return true }})
	if got := m2.Status(ctx).Leases; len(got) != 1 || got[0].AVD != "b" {
		t.Fatalf("persisted = %+v", got)
	}
}

func TestRebootReplacesRecordForSameAVD(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	m, _ := newBootManager(t, &fakeAndroid{}, &fakeSimctl{}, c, func(int) bool { return true })
	m.RecordEmulatorBoot(EmulatorBoot{AVD: "a", PID: 5, Owner: "o"})
	m.RecordEmulatorBoot(EmulatorBoot{AVD: "a", PID: 9, Owner: "o"})
	if rows := m.Status(ctx).Leases; len(rows) != 1 || rows[0].PID != 9 {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestBootRecordWithDeadPIDDroppedOnListing(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	droid := &fakeAndroid{} // nothing running
	alive := true
	m, path := newBootManager(t, droid, &fakeSimctl{}, c, func(int) bool { return alive })
	m.RecordEmulatorBoot(EmulatorBoot{AVD: "gone", PID: 777, Owner: "o"})
	if rows := m.Status(ctx).Leases; len(rows) != 1 {
		t.Fatalf("a live launcher keeps its record: %+v", rows)
	}
	alive = false
	if rows := m.Status(ctx).Leases; len(rows) != 0 {
		t.Fatalf("dead pid not dropped: %+v", rows)
	}
	m2, _ := New(&Args{Simctl: f0(), Path: path, Now: c.now})
	if got := m2.Status(ctx).Leases; len(got) != 0 {
		t.Fatalf("drop not persisted: %+v", got)
	}
}

func TestBootRecordWithUnknownPIDDroppedAfterGraceWhenNotRunning(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	m, _ := newBootManager(t, &fakeAndroid{}, &fakeSimctl{}, c, func(int) bool { return false })
	m.RecordEmulatorBoot(EmulatorBoot{AVD: "slow", Owner: "o"})
	if rows := m.Status(ctx).Leases; len(rows) != 1 {
		t.Fatalf("dropped inside grace: %+v", rows)
	}
	c.t = c.t.Add(bootRecordGrace + time.Second)
	if rows := m.Status(ctx).Leases; len(rows) != 0 {
		t.Fatalf("not dropped after grace: %+v", rows)
	}
}

// An expired boot record never triggers a shutdown, a delete, or any
// other simctl or Android action: the reaper and renewals skip it.
func TestExpiredBootRecordNeverStopsAnEmulator(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	f := &fakeSimctl{}
	droid := &fakeAndroid{avds: []AVD{{Name: "spyder_fold", Running: true, PID: 31337}}}
	released := 0
	path := filepath.Join(t.TempDir(), "leases.json")
	m, err := New(&Args{Simctl: f, Path: path, Now: c.now, Android: droid,
		PIDAlive: func(int) bool { return true }, OnRelease: func(Released) { released++ }})
	if err != nil {
		t.Fatal(err)
	}
	l := m.RecordEmulatorBoot(EmulatorBoot{AVD: "spyder_fold", PID: 31337, Owner: "o"})
	if !l.ExpiresAt.IsZero() || l.TTLSeconds != 0 {
		t.Fatalf("boot record has a ttl: %+v", l)
	}

	c.t = c.t.Add(10 * 24 * time.Hour)
	if got := m.Reap(ctx); len(got) != 0 || released != 0 {
		t.Fatalf("reaper released %+v (callbacks %d)", got, released)
	}
	// Also across a restart, where a lapsed lease would be reaped on start.
	m2, err := New(&Args{Simctl: f, Path: path, Now: c.now, Android: droid, PIDAlive: func(int) bool { return true },
		OnRelease: func(Released) { released++ }})
	if err != nil {
		t.Fatal(err)
	}
	if got := m2.Reap(ctx); len(got) != 0 || released != 0 {
		t.Fatalf("restart reaper released %+v", got)
	}
	if rows := m2.Status(ctx).Leases; len(rows) != 1 {
		t.Fatalf("record lost: %+v", rows)
	}
	if calls := f.mutations(); len(calls) != 0 {
		t.Fatalf("simctl was driven: %v", calls)
	}
	if len(droid.calls) != 0 {
		t.Fatalf("android host was driven: %v", droid.calls)
	}
	// Renew and release refuse; they never act on the emulator either.
	if _, err := m2.Renew(l.ID, "o", time.Hour); err == nil {
		t.Fatal("renew of a boot record must fail")
	}
	if _, err := m2.Release(ctx, l.ID, "o"); err == nil {
		t.Fatal("release of a boot record must fail")
	}
	if calls := f.mutations(); len(calls) != 0 || len(droid.calls) != 0 {
		t.Fatalf("release attempt drove a host: %v %v", calls, droid.calls)
	}
}

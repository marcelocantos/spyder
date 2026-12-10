// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package vdevidle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	simUDID  = "0A1B2C3D-0000-1111-2222-333344445555"
	simUDID2 = "9F8E7D6C-0000-1111-2222-333344445555"
)

// fakeHost is a process table the test edits between ticks.
type fakeHost struct {
	ps        map[int]string // pid → "ppid cputime rssKB command"
	front     string
	hidIdle   time.Duration
	pressure  bool
	lab       []LabJob
	peers     map[string][]int // addr → pids
	footprint map[int]int64    // pid → bytes; nil uses RSS
	simNames  map[string]string
	serials   map[string]string
	serialAsk int
}

func (f *fakeHost) host() Host {
	return Host{
		PS: func(context.Context) (string, error) {
			var b strings.Builder
			for pid, row := range f.ps {
				fmt.Fprintf(&b, "%d %s\n", pid, row)
			}
			return b.String(), nil
		},
		SimNames: func(context.Context) (map[string]string, error) { return f.simNames, nil },
		EmulatorSerials: func(context.Context) (map[string]string, error) {
			f.serialAsk++
			return f.serials, nil
		},
		Frontmost: func(context.Context) (string, string) { return f.front, "" },
		HIDIdle:   func(context.Context) (time.Duration, bool) { return f.hidIdle, true },
		Pressure: func(context.Context) (bool, string) {
			if f.pressure {
				return true, "mem=91.0"
			}
			return false, ""
		},
		Lab: func(context.Context) []LabJob { return f.lab },
		PeerPIDs: func(_ context.Context, addr string) []int {
			return f.peers[addr]
		},
		Footprint: func(pid int) (int64, bool) {
			fp, ok := f.footprint[pid]
			return fp, ok
		},
	}
}

func newFake() *fakeHost {
	return &fakeHost{
		ps: map[int]string{
			1:   "0 0:01.00 1000 /sbin/launchd",
			100: "1 0:00.10 20000 /Users/x/Library/Android/sdk/emulator/emulator -avd spyder_fold -no-window -no-audio",
			101: "100 10:00.00 2500000 /Users/x/Library/Android/sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless -avd spyder_fold -no-window -no-audio",
			200: "1 0:02.00 30000 launchd_sim /Users/x/Library/Developer/CoreSimulator/Devices/" + simUDID + "/data/var/run/launchd_bootstrap.plist",
			201: "200 1:00.00 900000 /Library/Developer/CoreSimulator/Volumes/iOS/SpringBoard",
		},
		hidIdle:  time.Hour,
		simNames: map[string]string{simUDID: "iPhone 17"},
		serials:  map[string]string{"spyder_fold": "emulator-5554"},
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time              { return c.t }
func (c *clock) advance(d time.Duration)     { c.t = c.t.Add(d) }
func newClock() *clock                       { return &clock{t: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)} }
func (f *fakeHost) burn(pid int, row string) { f.ps[pid] = row }

type recorder struct {
	halted []Device
	halts  []Halt
	fail   error
	uses   map[string]time.Time
	exempt map[string]string
}

func (r *recorder) hooks() Hooks {
	return Hooks{
		LastUse: func(d Device) (time.Time, string) { return r.uses[d.ID], "verb" },
		Exempt:  func(d Device) string { return r.exempt[d.ID] },
		Halt: func(_ context.Context, d Device) error {
			if r.fail != nil {
				return r.fail
			}
			r.halted = append(r.halted, d)
			return nil
		},
		StartedBy: func(d Device) string { return "claude (thread T1)" },
		OnHalt:    func(h Halt) { r.halts = append(r.halts, h) },
	}
}

func TestDiscoverAndTree(t *testing.T) {
	f := newFake()
	out, _ := f.host().PS(context.Background())
	procs := ParsePS(out)
	devs := discover(procs)
	if len(devs) != 2 {
		t.Fatalf("devices: %+v", devs)
	}
	for _, d := range devs {
		switch d.Kind {
		case KindEmulator:
			if d.PID != 101 || d.Name != "spyder_fold" || !d.Headless {
				t.Errorf("emulator: %+v", d)
			}
		case KindSimulator:
			if d.PID != 200 || d.ID != simUDID {
				t.Errorf("simulator: %+v", d)
			}
			cpu, rss, _ := treeTotals(procs, d.PID)
			if cpu != 62*time.Second || rss != (30000+900000)*1024 {
				t.Errorf("sim tree: %v %d", cpu, rss)
			}
		}
	}
}

func TestParseCPUTime(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"0:01.50":     1500 * time.Millisecond,
		"123:45.00":   123*time.Minute + 45*time.Second,
		"1:02:03":     time.Hour + 2*time.Minute + 3*time.Second,
		"2-01:00:00":  49 * time.Hour,
		"12:00:00.25": 12*time.Hour + 250*time.Millisecond,
	} {
		if got, ok := parseCPUTime(in); !ok || got != want {
			t.Errorf("%s: %v %v", in, got, ok)
		}
	}
}

// The owner's case: a headless emulator running a game nobody drives,
// and a simulator nobody uses, are halted once idle; who started them is
// in the record.
func TestHaltsIdleDevices(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	w := New(Config{AuditPath: filepath.Join(t.TempDir(), "halts.jsonl")}, f.host(), r.hooks(), c.now)
	ctx := context.Background()
	for range 19 {
		w.Tick(ctx)
		// The game keeps rendering: qemu burns half a core.
		c.advance(time.Minute)
		f.burn(101, fmt.Sprintf("100 %s 2500000 qemu-system-aarch64-headless -avd spyder_fold -no-window", cpuAt(c, 30*time.Second)))
	}
	w.Tick(ctx)
	if len(r.halted) != 0 {
		t.Fatalf("halted before the idle limit: %+v", r.halted)
	}
	st := w.Status()
	for _, d := range st.Devices {
		if d.Verdict != "idle" {
			t.Errorf("%s: verdict %s", d.ID, d.Verdict)
		}
		if d.Kind == KindEmulator && (d.CPU < 0.4 || d.CPU > 0.6) {
			t.Errorf("emulator cpu %.2f, want ~0.5", d.CPU)
		}
	}
	c.advance(time.Minute)
	w.Tick(ctx)
	if len(r.halted) != 2 {
		t.Fatalf("halted %+v, want both", r.halted)
	}
	for _, h := range r.halts {
		if h.StartedBy == "" || h.LastUseBy != "first seen" || h.Error != "" {
			t.Errorf("halt record: %+v", h)
		}
		if h.Device.Kind == KindEmulator && h.Device.ID != "emulator-5554" {
			t.Errorf("emulator halted by %q, want its serial", h.Device.ID)
		}
	}
	data, _ := os.ReadFile(w.cfg.AuditPath)
	if strings.Count(string(data), "\n") != 2 {
		t.Errorf("audit: %s", data)
	}
	if f.serialAsk != 1 {
		t.Errorf("asked for serials %d times; a known serial is cached", f.serialAsk)
	}
}

func cpuAt(c *clock, perMinute time.Duration) string {
	mins := c.t.Sub(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)).Minutes()
	total := 10*time.Minute + time.Duration(mins)*perMinute
	return fmt.Sprintf("%d:%05.2f", int(total.Minutes()), total.Seconds()-float64(int(total.Minutes())*60))
}

func TestUseSignalsKeepDevicesUp(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(f *fakeHost, r *recorder, w *Watcher, c *clock){
		"spyder verb": func(f *fakeHost, r *recorder, w *Watcher, c *clock) {
			r.uses = map[string]time.Time{"emulator-5554": c.t, simUDID: c.t}
		},
		"exempt (lease)": func(f *fakeHost, r *recorder, w *Watcher, c *clock) {
			r.exempt = map[string]string{"emulator-5554": "reserved", simUDID: "leased"}
		},
		"lab pool held": func(f *fakeHost, r *recorder, w *Watcher, c *clock) {
			f.lab = []LabJob{{Label: "cv job 7 (ge rotate checks on emulator-5554 and " + simUDID + ")"}}
		},
		"owner watching": func(f *fakeHost, r *recorder, w *Watcher, c *clock) {
			f.hidIdle = time.Minute
			f.front = "com.apple.iphonesimulator"
			// The emulator is watched through Android Studio on alternate
			// ticks in a real session; here only the simulator is.
			r.uses = map[string]time.Time{"emulator-5554": c.t}
		},
		"external driver": func(f *fakeHost, r *recorder, w *Watcher, c *clock) {
			f.ps[300] = "1 0:00.01 4000 /opt/homebrew/bin/adb -s emulator-5554 shell am instrument"
			f.ps[301] = "1 0:00.01 4000 /usr/bin/xcodebuild test -destination id=" + simUDID
		},
		"keep-alive": func(f *fakeHost, r *recorder, w *Watcher, c *clock) {
			_ = w.SetKeep(Keep{Device: "spyder_fold", Reason: "demo"})
			_ = w.SetKeep(Keep{Device: "iPhone 17", Until: c.t.Add(time.Hour)})
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f, c, r := newFake(), newClock(), &recorder{}
			w := New(Config{}, f.host(), r.hooks(), c.now)
			for range 40 {
				setup(f, r, w, c)
				w.Tick(ctx)
				c.advance(time.Minute)
			}
			if len(r.halted) != 0 {
				t.Fatalf("halted %+v; status %+v", r.halted, w.Status().Devices)
			}
		})
	}
}

func TestKeepAliveExpiresAndPersists(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	path := filepath.Join(t.TempDir(), "keep.json")
	w := New(Config{KeepPath: path}, f.host(), r.hooks(), c.now)
	if err := w.SetKeep(Keep{Device: simUDID, Until: c.t.Add(30 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if w2 := New(Config{KeepPath: path}, f.host(), r.hooks(), c.now); len(w2.Status().Keeps) != 1 {
		t.Fatalf("keep-alive not persisted")
	}
	for range 25 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	// The emulator had no keep-alive; the simulator's lasts until 30m.
	if len(r.halted) != 1 || r.halted[0].Kind != KindEmulator {
		t.Fatalf("at 25m: %+v", r.halted)
	}
	for range 10 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halted) != 2 {
		t.Fatalf("simulator not halted after its keep-alive ended: %+v", w.Status())
	}
}

func TestPoolDevicesAndLightDevicesLeftAlone(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	f.simNames[simUDID] = "spyder-pool-abcd1234"
	// A light emulator: little CPU, little memory.
	f.ps[101] = "100 0:00.10 100000 qemu-system-aarch64 -avd spyder_fold -no-window"
	w := New(Config{}, f.host(), r.hooks(), c.now)
	for range 40 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halted) != 0 {
		t.Fatalf("halted %+v", r.halted)
	}
	verdicts := map[string]string{}
	for _, d := range w.Status().Devices {
		verdicts[d.Kind] = d.Verdict
	}
	if !strings.HasPrefix(verdicts[KindSimulator], "exempt: template pool") || verdicts[KindEmulator] != "light" {
		t.Errorf("verdicts: %v", verdicts)
	}
}

// A lab job on a physical device does not keep an emulator up, and the
// test's own ancestors (the cv job naming the AVD) are not drivers.
func TestUnrelatedLabJobAndOwnAncestorsAreNotUse(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	f.lab = []LabJob{{Label: "cv job 9 (make android-install ANDROID_SERIAL=66211FDDJ000ZX)", PID: 400}}
	f.ps[400] = "1 0:00.01 4000 cv -d -- env SPYDER_LIVE_IDLE_AVD=spyder_fold go test"
	f.ps[401] = "400 0:00.01 4000 /tmp/mcp.test -test.run Live"
	hooks := r.hooks()
	hooks.Self = 401
	w := New(Config{}, f.host(), hooks, c.now)
	for range 21 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halted) != 2 {
		t.Fatalf("halted %+v; %+v", r.halted, w.Status().Devices)
	}
}

func TestPressureShortensTheLimit(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	f.pressure = true
	w := New(Config{PressureSettle: -1}, f.host(), r.hooks(), c.now)
	for range 11 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halts) != 2 || r.halts[0].Pressure != "mem=91.0" {
		t.Fatalf("halts under pressure: %+v", r.halts)
	}
}

func TestFailedHaltIsRetriedLater(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{fail: fmt.Errorf("adb gone")}
	w := New(Config{}, f.host(), r.hooks(), c.now)
	for range 21 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halts) != 2 || r.halts[0].Error == "" {
		t.Fatalf("halts: %+v", r.halts)
	}
	for range 5 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halts) != 2 {
		t.Fatalf("retried too soon: %d", len(r.halts))
	}
	r.fail = nil
	for range 20 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halted) != 2 {
		t.Fatalf("not retried: %+v", r.halts)
	}
}

func TestDisabledNeverHalts(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	w := New(Config{Disabled: true}, f.host(), r.hooks(), c.now)
	for range 40 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halted) != 0 {
		t.Fatal("halted while disabled")
	}
}

func TestExternalDriverMatching(t *testing.T) {
	procs := ParsePS(strings.Join([]string{
		"1 0 0:00.01 4000 /bin/zsh -c echo spyder_fold_2",                // another AVD's name
		"2 0 0:00.01 4000 /Users/x/Library/Android/sdk/emulator/netsimd", // the emulator's own helper
		"3 0 0:00.01 4000 /opt/homebrew/bin/adb -s emulator-5554 logcat",
	}, "\n"))
	got := externalDrivers(procs, Device{Kind: KindEmulator, ID: "emulator-5554", Name: "spyder_fold"}, nil, nil)
	if len(got) != 1 || got[0] != "adb" {
		t.Fatalf("drivers: %v", got)
	}
}

func TestHostParsers(t *testing.T) {
	if ok, why := parseLoadmonHealth("ok cpu=35.5 gpu=1.8 disk=99.2 mem=39.6 level=critical"); ok {
		t.Errorf("disk is not CPU or memory pressure: %s", why)
	}
	if ok, why := parseLoadmonHealth("ok cpu=91.0 mem=40"); !ok || why != "cpu=91.0" {
		t.Errorf("cpu pressure: %v %s", ok, why)
	}
	if jobs := labHolders(`[{"name":"default","holders":[{"owner":"x","job_id":"1","pid":5}]},{"name":"lab","holders":[{"owner":"ge rotate","job_id":"12","pid":777}]}]`); len(jobs) != 1 || !strings.Contains(jobs[0].Label, "12") || jobs[0].PID != 777 {
		t.Errorf("lab: %+v", jobs)
	}
	if jobs := labHolders(`[{"name":"lab","holders":[]}]`); len(jobs) != 0 {
		t.Error("idle lab reported busy")
	}
	if got := lsofPIDs("p123\nf7\np456\n"); len(got) != 2 || got[0] != 123 || got[1] != 456 {
		t.Errorf("lsof: %v", got)
	}
	if got := quoted(`ASN (in front)\n    bundleID="com.apple.iphonesimulator"`, "bundleID"); got != "com.apple.iphonesimulator" {
		t.Errorf("quoted: %q", got)
	}
}

// A lab job whose own process tree started the emulator is using it,
// though its label does not name it.
func TestLabJobThatStartedTheDeviceIsUse(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	f.ps[500] = "1 0:00.01 4000 /bin/sh -c ./run-matrix.sh"
	f.ps[100] = "500 0:00.10 20000 /Users/x/Library/Android/sdk/emulator/emulator -avd spyder_fold -no-window"
	f.lab = []LabJob{{Label: "cv job 21 (ge matrix)", PID: 500}}
	w := New(Config{}, f.host(), r.hooks(), c.now)
	for range 25 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halted) != 1 || r.halted[0].Kind != KindSimulator {
		t.Fatalf("halted %+v; want only the simulator", r.halted)
	}
}

// A stream session whose connection comes from inside a device's tree
// (the game on the simulator, the player on it) keeps that device up.
func TestStreamPeerInDeviceTreeIsUse(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	f.peers = map[string][]int{"127.0.0.1:53211": {201}, "10.0.0.5:4000": nil}
	hooks := r.hooks()
	hooks.Peers = func() []Peer {
		return []Peer{{Addr: "127.0.0.1:53211", Why: "stream session s1 (tiltbuggy)"}, {Addr: "10.0.0.5:4000", Why: "stream session s2"}}
	}
	w := New(Config{}, f.host(), hooks, c.now)
	for range 25 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halted) != 1 || r.halted[0].Kind != KindEmulator {
		t.Fatalf("halted %+v; want only the emulator", r.halted)
	}
	for _, d := range w.Status().Devices {
		if d.Kind == KindSimulator && d.LastUseBy != "stream session s1 (tiltbuggy)" {
			t.Errorf("simulator last use %q", d.LastUseBy)
		}
	}
}

// xcodebuild -destination name=… names a simulator by its name. A
// mention of a longer booted name is not a mention of the shorter one.
func TestSimulatorNameDrivers(t *testing.T) {
	f := newFake()
	f.ps[210] = "1 0:02.00 30000 launchd_sim /Users/x/Library/Developer/CoreSimulator/Devices/" + simUDID2 + "/data/var/run/launchd_bootstrap.plist"
	f.ps[211] = "210 1:00.00 900000 /Library/Developer/CoreSimulator/Volumes/iOS/SpringBoard"
	f.simNames[simUDID2] = "iPhone 17 Pro"
	f.ps[300] = "1 0:00.01 4000 /usr/bin/xcodebuild test -scheme Game -destination platform=iOS Simulator,name=iPhone 17 Pro,OS=26.0"
	c, r := newClock(), &recorder{}
	w := New(Config{}, f.host(), r.hooks(), c.now)
	for range 25 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	got := map[string]bool{}
	for _, d := range r.halted {
		got[d.ID] = true
	}
	if !got[simUDID] || got[simUDID2] {
		t.Fatalf("halted %+v; want iPhone 17 halted and iPhone 17 Pro kept", r.halted)
	}

	f.ps[300] = "1 0:00.01 4000 /usr/bin/xcodebuild test -destination 'platform=iOS Simulator,name=iPhone 17'"
	procs := ParsePS(func() string { s, _ := f.host().PS(context.Background()); return s }())
	d := Device{Kind: KindSimulator, ID: simUDID, Name: "iPhone 17"}
	if drivers := externalDrivers(procs, d, nil, nil, "iPhone 17", "iPhone 17 Pro"); len(drivers) != 1 {
		t.Errorf("name=iPhone 17 not seen as a driver: %v", drivers)
	}
}

// Memory is physical footprint where it can be read: a simulator whose
// summed RSS is large but whose footprint is small is light.
func TestFootprintDecidesMemory(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	f.ps[201] = "200 0:00.10 4000000 /Library/Developer/CoreSimulator/Volumes/iOS/SpringBoard"
	f.footprint = map[int]int64{200: 20 << 20, 201: 80 << 20}
	w := New(Config{}, f.host(), r.hooks(), c.now)
	for range 25 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	for _, d := range w.Status().Devices {
		if d.Kind == KindSimulator && (d.Verdict != "light" || d.MemMB != 100 || d.RSSMB < 3000) {
			t.Errorf("simulator: verdict %s mem %d rss %d", d.Verdict, d.MemMB, d.RSSMB)
		}
	}
}

// Under pressure the heaviest idle device goes first, and once pressure
// clears the rest stay up until the ordinary limit.
func TestPressureHaltsHeaviestFirstUntilCleared(t *testing.T) {
	f, c, r := newFake(), newClock(), &recorder{}
	f.pressure = true
	hooks := r.hooks()
	halt := hooks.Halt
	hooks.Halt = func(ctx context.Context, d Device) error {
		f.pressure = false
		return halt(ctx, d)
	}
	w := New(Config{PressureSettle: -1}, f.host(), hooks, c.now)
	for range 11 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halted) != 1 || r.halted[0].Kind != KindEmulator {
		t.Fatalf("halted %+v; want only the heavier emulator", r.halted)
	}
	for _, d := range w.Status().Devices {
		if d.Kind == KindSimulator && d.Verdict != "idle (pressure cleared)" && d.Verdict != "in_use" && d.Verdict != "idle" {
			t.Errorf("simulator verdict %q", d.Verdict)
		}
	}
	for range 10 {
		w.Tick(context.Background())
		c.advance(time.Minute)
	}
	if len(r.halted) != 2 {
		t.Fatalf("simulator not halted at the ordinary limit: %+v", r.halted)
	}
}

func TestContainsWordLonger(t *testing.T) {
	if containsWord("name=iPhone 17 Pro,OS=26", "iPhone 17", "iPhone 17 Pro") {
		t.Error("iPhone 17 matched inside iPhone 17 Pro")
	}
	if !containsWord("name=iPhone 17 Pro and name=iPhone 17", "iPhone 17", "iPhone 17 Pro") {
		t.Error("second, exact mention missed")
	}
	if !containsWord("name=iPhone 17 Pro Max", "iPhone 17 Pro", "iPhone 17") {
		t.Error("shorter others are not longer")
	}
}

func TestDriversOf(t *testing.T) {
	ps := "1 0 0:00.01 4000 /sbin/launchd\n" +
		"50 1 0:00.01 4000 /bin/zsh -c cv -wait 862; grep spyder_fold log\n" +
		"60 1 0:00.01 4000 cv -d -- env SPYDER_LIVE_IDLE_AVD=spyder_fold go test\n" +
		"61 60 0:00.01 4000 /tmp/mcp.test -test.run Live\n" +
		"101 1 10:00.00 2500000 qemu-system-aarch64 -avd spyder_fold -no-window\n"
	got := DriversOf(ps, Device{Kind: KindEmulator, ID: "spyder_fold", Name: "spyder_fold"}, 61)
	if len(got) != 1 || !strings.HasPrefix(got[0], "50 ") {
		t.Fatalf("drivers: %q", got)
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package vdevidle halts Android emulators and iOS simulators that are
// idle and still consuming the host (🎯T308).
//
// Once a minute the watcher finds every running emulator (a qemu-system
// process started with -avd) and simulator (a launchd_sim process),
// measures its process tree's CPU and resident memory, and works out when
// it was last in use. Use is any of: a spyder verb, reservation, lease,
// boot or app-channel call naming it (the caller supplies those), a live
// process that launched an emulator (any ancestor of its qemu process
// that is not the emulator's own launcher, spyder or launchd: a cv
// job's recipe, a test, a terminal), a cv job in the lab pool whose
// label names it or whose process tree started it, a live stream
// session with a connection from inside its process tree, another
// process whose command line names it (xcodebuild, adb -s, flutter
// run), and the owner looking at it (Simulator, Xcode, Android
// Studio or an emulator window frontmost while the keyboard or mouse was
// touched in the last few minutes). An app running on the device is not
// use: a headless emulator running a game nobody drives is idle.
//
// A device idle for Config.IdleAfter that still uses Config.MinCPU or
// Config.MinMem is halted: `adb emu kill` for an emulator, `simctl
// shutdown` for a simulator. While the host is under CPU or memory
// pressure the limit drops to Config.PressureIdleAfter, but only as far
// as the pressure needs: devices idle for less than IdleAfter are halted
// heaviest first, and once pressure clears the rest stay up. Memory is
// the process tree's physical footprint where the host can read it (it
// counts pages shared between a simulator's processes once), else the
// resident set. Template-pool devices (spyder-pool-*), whose
// own linger timer manages them, and devices with a keep-alive are left
// alone. Each halt is logged, handed to Hooks.OnHalt and appended to the
// audit file.
package vdevidle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Defaults for Config.
const (
	DefaultIdleAfter         = 20 * time.Minute
	DefaultPressureIdleAfter = 10 * time.Minute
	DefaultMinCPU            = 0.05 // cores, averaged over cpuWindow
	DefaultMinMem            = 512 << 20
	DefaultWatchedIdle       = 5 * time.Minute
	DefaultInterval          = time.Minute
	// DefaultPressureSettle is how long a pressure halt waits before it
	// asks whether the host is still under pressure.
	DefaultPressureSettle = 10 * time.Second
	cpuWindow             = 5 * time.Minute
	recentHalts           = 20
	// poolPrefix names the template pool's devices (internal/pool).
	poolPrefix = "spyder-pool-"
	// haltTimeout bounds one halt.
	haltTimeout = 60 * time.Second
)

// Config tunes the watcher. Zero fields take the defaults.
type Config struct {
	IdleAfter         time.Duration
	PressureIdleAfter time.Duration
	MinCPU            float64
	// MinMem is in bytes of physical footprint (or resident set).
	MinMem int64
	// WatchedIdle: a frontmost Simulator/emulator/IDE counts as the owner
	// watching only while the keyboard or mouse was used this recently.
	WatchedIdle time.Duration
	Interval    time.Duration
	// PressureSettle: see DefaultPressureSettle. Negative waits not at all.
	PressureSettle time.Duration
	// KeepPath persists keep-alives; AuditPath receives one JSON line per
	// halt. Empty keeps them in memory / skips the audit.
	KeepPath, AuditPath string
	// Disabled reports and records but never halts.
	Disabled bool
}

func (c *Config) fill() {
	if c.IdleAfter <= 0 {
		c.IdleAfter = DefaultIdleAfter
	}
	if c.PressureIdleAfter <= 0 {
		c.PressureIdleAfter = min(DefaultPressureIdleAfter, c.IdleAfter)
	}
	if c.MinCPU <= 0 {
		c.MinCPU = DefaultMinCPU
	}
	if c.MinMem <= 0 {
		c.MinMem = DefaultMinMem
	}
	if c.PressureSettle == 0 {
		c.PressureSettle = DefaultPressureSettle
	}
	if c.WatchedIdle <= 0 {
		c.WatchedIdle = DefaultWatchedIdle
	}
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
}

// Hooks connect the watcher to the rest of spyder.
type Hooks struct {
	// LastUse is the most recent spyder-side use of d (a verb naming it,
	// a reservation, lease, boot or app-channel call) and what it was.
	// Zero when none.
	LastUse func(d Device) (time.Time, string)
	// Exempt returns why d must be left alone now ("" when it need not).
	Exempt func(d Device) string
	// Halt stops d.
	Halt func(ctx context.Context, d Device) error
	// StartedBy says who started d, when known.
	StartedBy func(d Device) string
	// OnHalt is told about every halt, failed ones included.
	OnHalt func(Halt)
	// Only, when set, restricts the watcher to the devices it accepts
	// (live tests).
	Only func(d Device) bool
	// Self is spyder's pid. Its ancestors (launchd, or the shell and cv
	// job running a test) and descendants (its own adb and simctl calls)
	// never count as someone driving a device. Zero skips nothing.
	Self int
	// Peers lists live connections to spyder that mean someone is using
	// whatever device holds their other end: a stream session's player
	// and server. A peer whose process sits in a device's tree marks
	// that device in use.
	Peers func() []Peer
}

// Peer is one live connection to spyder: the remote address spyder
// sees and what it is ("stream session 7 (tiltbuggy)").
type Peer struct {
	Addr string
	Why  string
}

// Halt records one halt.
type Halt struct {
	At        time.Time `json:"at"`
	Device    Device    `json:"device"`
	IdleFor   string    `json:"idle_for"`
	LastUse   time.Time `json:"last_use"`
	LastUseBy string    `json:"last_use_by"`
	CPU       float64   `json:"cpu_cores"`
	RSSMB     int64     `json:"rss_mb"`
	MemMB     int64     `json:"mem_mb"`
	Pressure  string    `json:"pressure,omitempty"`
	StartedBy string    `json:"started_by,omitempty"`
	// Launcher is what the watcher found of the process that started
	// the emulator: spyder, a named live process (which would have
	// kept it up), or nothing (an orphan). Empty for simulators.
	Launcher string `json:"launcher,omitempty"`
	Reason   string `json:"reason"`
	Error    string `json:"error,omitempty"`
}

// Keep is a keep-alive on a device.
type Keep struct {
	Device string    `json:"device"` // serial, UDID, AVD or simulator name
	Until  time.Time `json:"until,omitzero"`
	Reason string    `json:"reason,omitempty"`
	Owner  string    `json:"owner,omitempty"`
	SetAt  time.Time `json:"set_at"`
}

// Forever reports a keep-alive with no end.
func (k Keep) Forever() bool { return k.Until.IsZero() }

// DeviceStatus is one device as the last tick saw it.
type DeviceStatus struct {
	Device
	// CPU is cores averaged over the last 5 minutes (-1 until two
	// samples). RSSMB sums resident memory over the process tree, so
	// pages shared between a simulator's processes count once per
	// process. MemMB sums physical footprint instead (RSS where the
	// footprint cannot be read); it is what MinMem is compared with.
	CPU       float64   `json:"cpu_cores"`
	RSSMB     int64     `json:"rss_mb"`
	MemMB     int64     `json:"mem_mb"`
	FirstSeen time.Time `json:"first_seen"`
	LastUse   time.Time `json:"last_use"`
	LastUseBy string    `json:"last_use_by"`
	IdleFor   string    `json:"idle_for"`
	// Verdict is "in_use", "idle", "exempt: <why>", "light" (idle but
	// under MinCPU and MinRSS), "halting" or "halt_failed".
	Verdict   string `json:"verdict"`
	HaltAfter string `json:"halt_after,omitempty"`
}

// Status is the watcher's picture.
type Status struct {
	Enabled    bool           `json:"enabled"`
	IdleAfter  string         `json:"idle_after"`
	Pressure   string         `json:"pressure,omitempty"`
	CheckedAt  time.Time      `json:"checked_at,omitzero"`
	Devices    []DeviceStatus `json:"devices"`
	Keeps      []Keep         `json:"keep_alive"`
	Halts      []Halt         `json:"recent_halts"`
	ProbeError string         `json:"probe_error,omitempty"`
}

type cpuSample struct {
	at  time.Time
	cpu time.Duration
}

type devState struct {
	firstSeen time.Time
	lastUse   time.Time
	lastUseBy string
	samples   []cpuSample
	status    DeviceStatus
	serial    string
	pid       int
	launcher  string    // Launcher.String of the last tick; "" for simulators
	failed    time.Time // last failed halt; retried after IdleAfter
}

// Watcher is the idle-halt loop.
type Watcher struct {
	cfg   Config
	host  Host
	hooks Hooks
	now   func() time.Time

	mu     sync.Mutex
	devs   map[string]*devState
	keeps  []Keep
	halts  []Halt
	status Status
}

// New returns a watcher. now nil means time.Now.
func New(cfg Config, host Host, hooks Hooks, now func() time.Time) *Watcher {
	cfg.fill()
	if now == nil {
		now = time.Now
	}
	w := &Watcher{cfg: cfg, host: host, hooks: hooks, now: now, devs: map[string]*devState{}}
	w.keeps = loadKeeps(cfg.KeepPath)
	return w
}

// Run ticks every Config.Interval until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	t := time.NewTicker(w.cfg.Interval)
	defer t.Stop()
	for {
		w.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick runs one pass: sample, decide, halt.
func (w *Watcher) Tick(ctx context.Context) {
	now := w.now()
	out, err := w.host.PS(ctx)
	if err != nil {
		w.mu.Lock()
		w.status.ProbeError = "ps: " + err.Error()
		w.mu.Unlock()
		return
	}
	procs := ParsePS(out)
	devices := discover(procs)

	var sims, emus int
	for _, d := range devices {
		if d.Kind == KindSimulator {
			sims++
		} else {
			emus++
		}
	}
	var simNames, serials map[string]string
	if sims > 0 && w.host.SimNames != nil {
		simNames, _ = w.host.SimNames(ctx)
	}
	if emus > 0 && w.host.EmulatorSerials != nil && w.needSerials(devices) {
		serials, _ = w.host.EmulatorSerials(ctx)
	}

	// Host-wide signals.
	watching := map[string]string{}
	if len(devices) > 0 && w.host.Frontmost != nil && w.host.HIDIdle != nil {
		if idle, ok := w.host.HIDIdle(ctx); ok && idle < w.cfg.WatchedIdle {
			bundle, name := w.host.Frontmost(ctx)
			for kind, why := range watchedKinds(bundle, name) {
				watching[kind] = why
			}
		}
	}
	var labJobs []LabJob
	if len(devices) > 0 && w.host.Lab != nil {
		labJobs = w.host.Lab(ctx)
	}
	skip := selfFamily(procs, w.hooks.Self)
	// Live connections whose far end is a local process: a device whose
	// tree holds that process is in use.
	type peerProc struct {
		pid int
		why string
	}
	var peers []peerProc
	if len(devices) > 0 && w.hooks.Peers != nil && w.host.PeerPIDs != nil {
		for _, p := range w.hooks.Peers() {
			for _, pid := range w.host.PeerPIDs(ctx, p.Addr) {
				if !skip[pid] {
					peers = append(peers, peerProc{pid, p.Why})
				}
			}
		}
	}
	pressured, pressureWhy := false, ""
	if len(devices) > 0 && w.host.Pressure != nil {
		pressured, pressureWhy = w.host.Pressure(ctx)
	}
	idleAfter := w.cfg.IdleAfter
	if pressured {
		idleAfter = w.cfg.PressureIdleAfter
	}

	type haltJob struct {
		key string
		d   Device
		h   Halt
		// pressureOnly: idle past PressureIdleAfter but not IdleAfter,
		// so halted only while the host is still under pressure.
		pressureOnly bool
	}
	var jobs []haltJob
	seen := map[string]bool{}

	// Every running device's name, for telling "iPhone 16" from "iPhone
	// 16 Pro" in other processes' command lines.
	var names []string
	for _, d := range devices {
		if d.Kind == KindSimulator {
			names = append(names, simNames[d.ID])
		} else {
			names = append(names, d.Name)
		}
	}

	w.mu.Lock()
	w.pruneKeepsLocked(now)
	for _, d := range devices {
		key := d.Key()
		st := w.devs[key]
		if st == nil || st.pid != d.PID {
			st = &devState{firstSeen: now, lastUse: now, lastUseBy: "first seen", pid: d.PID}
			w.devs[key] = st
		}
		// Names and serials.
		if d.Kind == KindSimulator {
			d.Name = simNames[d.ID]
		} else {
			if s := serials[d.Name]; s != "" {
				st.serial = s
			}
			if st.serial != "" {
				d.ID = st.serial
			}
		}
		if w.hooks.Only != nil && !w.hooks.Only(d) {
			delete(w.devs, key)
			continue
		}
		seen[key] = true

		cpuTotal, rss, tree := treeTotals(procs, d.PID)
		mem := rss
		if w.host.Footprint != nil {
			mem = treeFootprint(procs, tree, w.host.Footprint)
		}
		st.samples = append(st.samples, cpuSample{at: now, cpu: cpuTotal})
		cut := 0
		for cut < len(st.samples)-1 && now.Sub(st.samples[cut].at) > cpuWindow {
			cut++
		}
		st.samples = st.samples[cut:]
		cores := -1.0
		if first := st.samples[0]; now.Sub(first.at) > 0 {
			cores = (cpuTotal - first.cpu).Seconds() / now.Sub(first.at).Seconds()
		}

		use := func(at time.Time, why string) {
			if at.After(st.lastUse) {
				st.lastUse, st.lastUseBy = at, why
			}
		}
		if w.hooks.LastUse != nil {
			if at, why := w.hooks.LastUse(d); !at.IsZero() {
				use(at, why)
			}
		}
		st.launcher = ""
		if d.Kind == KindEmulator {
			l := findLauncher(procs, d.PID, w.hooks.Self)
			st.launcher = l.String()
			if l.Live() {
				use(now, st.launcher)
			}
		}
		if why, ok := watching[d.Kind]; ok {
			use(now, why)
		}
		// A lab job counts when its label names the device or its own
		// process tree started the device; one driving a physical device
		// does not keep an emulator up.
		for _, j := range labJobs {
			named := containsWord(j.Label, d.ID) || (d.Name != "" && containsWord(j.Label, d.Name))
			if named || (j.PID > 0 && descends(procs, d.PID, j.PID)) {
				use(now, "lab pool held by "+j.Label)
			}
		}
		for _, p := range peers {
			if tree[p.pid] {
				use(now, p.why)
			}
		}
		if drivers := externalDrivers(procs, d, tree, func(p Proc) bool { return skip[p.PID] }, names...); len(drivers) > 0 {
			use(now, "driven by "+strings.Join(dedupe(drivers), ", "))
		}

		idle := now.Sub(st.lastUse)
		ds := DeviceStatus{
			Device: d, CPU: round2(cores), RSSMB: rss >> 20, MemMB: mem >> 20, FirstSeen: st.firstSeen,
			LastUse: st.lastUse, LastUseBy: st.lastUseBy, IdleFor: idle.Truncate(time.Second).String(),
		}
		exempt := ""
		switch {
		case strings.HasPrefix(d.Name, poolPrefix):
			exempt = "template pool device (its linger timer manages it)"
		case w.keepLocked(d) != nil:
			k := w.keepLocked(d)
			exempt = "keep-alive"
			if !k.Forever() {
				exempt += " until " + k.Until.Format(time.RFC3339)
			}
			if k.Reason != "" {
				exempt += ": " + k.Reason
			}
		case w.hooks.Exempt != nil:
			exempt = w.hooks.Exempt(d)
		}
		consuming := cores >= w.cfg.MinCPU || mem >= w.cfg.MinMem
		switch {
		case exempt != "":
			ds.Verdict = "exempt: " + exempt
		case idle < idleAfter:
			ds.Verdict = "in_use"
			if idle >= 2*w.cfg.Interval {
				ds.Verdict = "idle"
			}
			ds.HaltAfter = (idleAfter - idle).Truncate(time.Second).String()
		case !consuming:
			ds.Verdict = "light"
		case !st.failed.IsZero() && now.Sub(st.failed) < idleAfter:
			ds.Verdict = "halt_failed"
		case w.cfg.Disabled:
			ds.Verdict = "idle (halting disabled)"
		default:
			ds.Verdict = "halting"
			h := Halt{
				At: now, Device: d, IdleFor: ds.IdleFor, LastUse: st.lastUse, LastUseBy: st.lastUseBy,
				CPU: ds.CPU, RSSMB: ds.RSSMB, MemMB: ds.MemMB,
				Launcher: st.launcher,
				Reason:   fmt.Sprintf("idle %s (limit %s) using %.2f cores and %d MB", ds.IdleFor, idleAfter, max(ds.CPU, 0), ds.MemMB),
			}
			if st.launcher != "" {
				h.Reason += "; " + st.launcher
			}
			if pressured {
				h.Pressure = pressureWhy
			}
			jobs = append(jobs, haltJob{key: key, d: d, h: h, pressureOnly: idle < w.cfg.IdleAfter})
		}
		st.status = ds
	}
	for key := range w.devs {
		if !seen[key] {
			delete(w.devs, key)
		}
	}
	w.status.Pressure = pressureWhy
	w.status.ProbeError = ""
	w.status.CheckedAt = now
	w.mu.Unlock()

	// Heaviest first. Devices past the ordinary limit go regardless;
	// those halted only because of pressure go one at a time while the
	// pressure lasts.
	sort.SliceStable(jobs, func(a, b int) bool {
		ja, jb := jobs[a], jobs[b]
		if ja.pressureOnly != jb.pressureOnly {
			return !ja.pressureOnly
		}
		if ja.h.MemMB != jb.h.MemMB {
			return ja.h.MemMB > jb.h.MemMB
		}
		return ja.h.CPU > jb.h.CPU
	})
	haltedAny := false
	for i, j := range jobs {
		if j.pressureOnly && haltedAny && !w.stillPressured(ctx) {
			w.mu.Lock()
			for _, rest := range jobs[i:] {
				if st := w.devs[rest.key]; st != nil {
					st.status.Verdict = "idle (pressure cleared)"
				}
			}
			w.mu.Unlock()
			slog.Info("idle halt: pressure cleared; leaving the rest up", "left", len(jobs)-i)
			break
		}
		if w.hooks.StartedBy != nil {
			j.h.StartedBy = w.hooks.StartedBy(j.d)
		}
		err := errors.New("no halt hook")
		if w.hooks.Halt != nil {
			hctx, cancel := context.WithTimeout(ctx, haltTimeout)
			err = w.hooks.Halt(context.WithValue(hctx, haltKey{}, haltCheck{w, j.h.LastUse}), j.d)
			cancel()
		}
		w.mu.Lock()
		if err != nil {
			j.h.Error = err.Error()
			if st := w.devs[j.key]; st != nil {
				st.failed = now
				st.status.Verdict = "halt_failed"
			}
		} else {
			delete(w.devs, j.key)
			haltedAny = true
		}
		w.halts = append(w.halts, j.h)
		if len(w.halts) > recentHalts {
			w.halts = w.halts[len(w.halts)-recentHalts:]
		}
		w.mu.Unlock()
		if err != nil {
			slog.Warn("idle halt: failed", "kind", j.d.Kind, "device", j.d.ID, "name", j.d.Name, "reason", j.h.Reason, "error", err)
		} else {
			slog.Info("idle halt: halted", "kind", j.d.Kind, "device", j.d.ID, "name", j.d.Name,
				"reason", j.h.Reason, "last_use", j.h.LastUseBy, "started_by", j.h.StartedBy, "pressure", j.h.Pressure)
		}
		w.audit(j.h)
		if w.hooks.OnHalt != nil {
			w.hooks.OnHalt(j.h)
		}
	}
}

// stillPressured waits PressureSettle for a halt to show in the host's
// figures, then asks again.
func (w *Watcher) stillPressured(ctx context.Context) bool {
	if w.host.Pressure == nil {
		return false
	}
	if w.cfg.PressureSettle > 0 {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(w.cfg.PressureSettle):
		}
	}
	p, _ := w.host.Pressure(ctx)
	return p
}

// needSerials reports whether an emulator's serial is unknown.
func (w *Watcher) needSerials(devices []Device) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, d := range devices {
		if d.Kind != KindEmulator {
			continue
		}
		st := w.devs[d.Key()]
		if st == nil || st.serial == "" || st.pid != d.PID {
			return true
		}
	}
	return false
}

// watchedKinds maps the frontmost app to the kinds of device the owner
// is looking at.
func watchedKinds(bundle, name string) map[string]string {
	b, n := strings.ToLower(bundle), strings.ToLower(name)
	out := map[string]string{}
	switch {
	case strings.Contains(b, "iphonesimulator"):
		out[KindSimulator] = "Simulator frontmost"
	case b == "com.apple.dt.xcode":
		out[KindSimulator] = "Xcode frontmost"
	case strings.Contains(b, "android.studio") || strings.Contains(n, "android studio"):
		out[KindEmulator] = "Android Studio frontmost"
	case strings.HasPrefix(n, "qemu-system") || strings.Contains(n, "emulator") || strings.Contains(b, "android.emulator"):
		out[KindEmulator] = "emulator window frontmost"
	}
	return out
}

// Status returns the last tick's picture.
func (w *Watcher) Status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.status
	st.Enabled = !w.cfg.Disabled
	st.IdleAfter = w.cfg.IdleAfter.String()
	st.Devices = []DeviceStatus{}
	for _, d := range w.devs {
		if !d.status.FirstSeen.IsZero() {
			st.Devices = append(st.Devices, d.status)
		}
	}
	sort.Slice(st.Devices, func(i, j int) bool { return st.Devices[i].Key() < st.Devices[j].Key() })
	st.Keeps = append([]Keep{}, w.keeps...)
	st.Halts = append([]Halt{}, w.halts...)
	return st
}

// SetKeep adds or replaces a keep-alive. until zero means forever.
func (w *Watcher) SetKeep(k Keep) error {
	k.Device = strings.TrimSpace(k.Device)
	if k.Device == "" {
		return errors.New("keep-alive needs a device")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	k.SetAt = w.now()
	out := w.keeps[:0]
	for _, old := range w.keeps {
		if !strings.EqualFold(old.Device, k.Device) {
			out = append(out, old)
		}
	}
	w.keeps = append(out, k)
	return saveKeeps(w.cfg.KeepPath, w.keeps)
}

// DropKeep removes a keep-alive. It reports whether one existed.
func (w *Watcher) DropKeep(device string) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out, found := w.keeps[:0], false
	for _, k := range w.keeps {
		if strings.EqualFold(k.Device, strings.TrimSpace(device)) {
			found = true
			continue
		}
		out = append(out, k)
	}
	w.keeps = out
	if !found {
		return false, nil
	}
	return true, saveKeeps(w.cfg.KeepPath, w.keeps)
}

func (w *Watcher) keepLocked(d Device) *Keep {
	for i := range w.keeps {
		k := &w.keeps[i]
		for _, id := range []string{d.ID, d.Name, d.PIDKey()} {
			if id != "" && strings.EqualFold(k.Device, id) {
				return k
			}
		}
	}
	return nil
}

func (w *Watcher) pruneKeepsLocked(now time.Time) {
	out, changed := w.keeps[:0], false
	for _, k := range w.keeps {
		if !k.Forever() && !now.Before(k.Until) {
			changed = true
			continue
		}
		out = append(out, k)
	}
	w.keeps = out
	if changed {
		if err := saveKeeps(w.cfg.KeepPath, w.keeps); err != nil {
			slog.Warn("idle halt: keep-alive save failed", "error", err)
		}
	}
}

func loadKeeps(path string) []Keep {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("idle halt: keep-alive read failed", "path", path, "error", err)
		}
		return nil
	}
	var keeps []Keep
	if err := json.Unmarshal(data, &keeps); err != nil {
		slog.Warn("idle halt: keep-alive parse failed; starting empty", "path", path, "error", err)
		return nil
	}
	return keeps
}

func saveKeeps(path string, keeps []Keep) error {
	if path == "" {
		return nil
	}
	data, err := json.MarshalIndent(keeps, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (w *Watcher) audit(h Halt) {
	if w.cfg.AuditPath == "" {
		return
	}
	line, err := json.Marshal(h)
	if err != nil {
		return
	}
	f, err := os.OpenFile(w.cfg.AuditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		slog.Warn("idle halt: audit write failed", "path", w.cfg.AuditPath, "error", err)
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func round2(x float64) float64 {
	if x < 0 {
		return -1
	}
	return float64(int64(x*100+0.5)) / 100
}

type haltKey struct{}
type haltCheck struct {
	w    *Watcher
	last time.Time
}

// CheckHalt repeats the volatile eligibility and process-identity checks
// at each submission, including the SIGTERM fallback.
func CheckHalt(ctx context.Context, d Device) error {
	check, ok := ctx.Value(haltKey{}).(haltCheck)
	if !ok {
		return errors.New("no idle halt decision")
	}
	w := check.w
	raw, err := w.host.PS(ctx)
	if err != nil {
		return err
	}
	same := false
	procs := ParsePS(raw)
	for _, live := range discover(procs) {
		if live.Key() == d.Key() && live.PID == d.PID && live.PID > 1 {
			same = true
			break
		}
	}
	if !same {
		return errors.New("virtual device changed before halt")
	}
	if d.Kind == KindEmulator {
		if l := findLauncher(procs, d.PID, w.hooks.Self); l.Live() {
			return errors.New("virtual device " + l.String())
		}
	}
	if len(DriversOf(raw, d, w.hooks.Self)) > 0 {
		return errors.New("virtual device has an active driver")
	}
	if w.hooks.Exempt != nil {
		if why := w.hooks.Exempt(d); why != "" {
			return errors.New(why)
		}
	}
	if w.hooks.LastUse != nil {
		if at, _ := w.hooks.LastUse(d); at.After(check.last) {
			return errors.New("virtual device used since idle decision")
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.keepLocked(d) != nil {
		return errors.New("virtual device now has keep-alive")
	}
	return ctx.Err()
}

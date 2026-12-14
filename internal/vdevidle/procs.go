// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package vdevidle

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Proc is one row of `ps -A -o pid=,ppid=,time=,rss=,command=`.
type Proc struct {
	PID, PPID int
	CPU       time.Duration // cumulative CPU time
	RSS       int64         // bytes
	Command   string
}

// PSArgs are the ps arguments ParsePS reads.
var PSArgs = []string{"-A", "-o", "pid=,ppid=,time=,rss=,command="}

// ParsePS reads ps output produced with PSArgs.
func ParsePS(out string) []Proc {
	var procs []Proc
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		cpu, ok := parseCPUTime(f[2])
		rss, err3 := strconv.ParseInt(f[3], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || !ok {
			continue
		}
		procs = append(procs, Proc{PID: pid, PPID: ppid, CPU: cpu, RSS: rss * 1024, Command: strings.Join(f[4:], " ")})
	}
	return procs
}

// parseCPUTime reads ps's cumulative time: [[dd-]hh:]mm:ss[.cc]; macOS
// prints minutes past 59 ("123:45.67").
func parseCPUTime(s string) (time.Duration, bool) {
	days := 0
	if d, rest, ok := strings.Cut(s, "-"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return 0, false
		}
		days, s = n, rest
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	secs, err := strconv.ParseFloat(parts[len(parts)-1], 64)
	if err != nil {
		return 0, false
	}
	mins, err := strconv.Atoi(parts[len(parts)-2])
	if err != nil {
		return 0, false
	}
	hours := 0
	if len(parts) == 3 {
		if hours, err = strconv.Atoi(parts[0]); err != nil {
			return 0, false
		}
	}
	total := float64(days)*86400 + float64(hours)*3600 + float64(mins)*60 + secs
	return time.Duration(total * float64(time.Second)), true
}

// Kinds of virtual device.
const (
	KindEmulator  = "emulator"
	KindSimulator = "simulator"
)

// Device is a running emulator or simulator.
type Device struct {
	Kind string `json:"kind"`
	// ID is the emulator's adb serial or the simulator's UDID. An
	// emulator whose serial is not known yet has its AVD name here.
	ID string `json:"id"`
	// Name is the AVD name or the simulator's name.
	Name string `json:"name"`
	// PID is the root of the device's process tree: the qemu process or
	// the simulator's launchd_sim.
	PID int `json:"pid"`
	// Headless is true for an emulator started with -no-window.
	Headless bool `json:"headless,omitempty"`
}

// Key identifies the device across ticks.
func (d Device) Key() string { return d.Kind + ":" + strings.ToUpper(d.PIDKey()) }

// PIDKey is the stable part of the key: the AVD name for emulators (the
// serial may be learned later) and the UDID for simulators.
func (d Device) PIDKey() string {
	if d.Kind == KindEmulator {
		return d.Name
	}
	return d.ID
}

var simDeviceRE = regexp.MustCompile(`CoreSimulator/Devices/([0-9A-Fa-f-]{36})/`)

// discover finds the emulators and simulators in the process table. An
// emulator is a qemu-system process started with -avd NAME or @NAME
// (the `emulator` launcher stands in when no qemu process shows); a
// simulator is a launchd_sim process under CoreSimulator/Devices/<UDID>.
func discover(procs []Proc) []Device {
	var out []Device
	emu := map[string]int{} // AVD → index in out
	for _, p := range procs {
		f := strings.Fields(p.Command)
		if len(f) == 0 {
			continue
		}
		exe := filepath.Base(f[0])
		switch {
		case exe == "launchd_sim":
			if m := simDeviceRE.FindStringSubmatch(p.Command); m != nil {
				out = append(out, Device{Kind: KindSimulator, ID: strings.ToUpper(m[1]), PID: p.PID})
			}
		case strings.HasPrefix(exe, "qemu-system"), exe == "emulator":
			name, headless := "", false
			for i, a := range f[1:] {
				switch {
				case a == "-avd" && i+2 < len(f):
					name = f[i+2]
				case strings.HasPrefix(a, "@") && len(a) > 1:
					name = a[1:]
				case a == "-no-window":
					headless = true
				}
			}
			if name == "" {
				continue
			}
			qemu := exe != "emulator"
			if i, ok := emu[name]; ok {
				if qemu && filepath.Base(strings.Fields(commandOf(procs, out[i].PID))[0]) == "emulator" {
					out[i].PID, out[i].Headless = p.PID, out[i].Headless || headless
				}
				continue
			}
			emu[name] = len(out)
			out = append(out, Device{Kind: KindEmulator, ID: name, Name: name, PID: p.PID, Headless: headless})
		}
	}
	return out
}

func commandOf(procs []Proc, pid int) string {
	for _, p := range procs {
		if p.PID == pid {
			return p.Command
		}
	}
	return "?"
}

// treeTotals sums CPU time and resident memory over root and its
// descendants.
func treeTotals(procs []Proc, root int) (time.Duration, int64, map[int]bool) {
	children := map[int][]int{}
	byPID := map[int]Proc{}
	for _, p := range procs {
		children[p.PPID] = append(children[p.PPID], p.PID)
		byPID[p.PID] = p
	}
	var cpu time.Duration
	var rss int64
	seen := map[int]bool{}
	stack := []int{root}
	for len(stack) > 0 {
		pid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		if p, ok := byPID[pid]; ok {
			cpu += p.CPU
			rss += p.RSS
		}
		stack = append(stack, children[pid]...)
	}
	return cpu, rss, seen
}

// treeFootprint sums physical footprint over tree, falling back to a
// process's resident set when its footprint cannot be read.
func treeFootprint(procs []Proc, tree map[int]bool, footprint func(pid int) (int64, bool)) int64 {
	var total int64
	for _, p := range procs {
		if !tree[p.PID] {
			continue
		}
		if fp, ok := footprint(p.PID); ok {
			total += fp
		} else {
			total += p.RSS
		}
	}
	return total
}

// descends reports whether pid is ancestor or one of its descendants.
func descends(procs []Proc, pid, ancestor int) bool {
	parent := map[int]int{}
	for _, p := range procs {
		parent[p.PID] = p.PPID
	}
	seen := map[int]bool{}
	for ; pid > 1 && !seen[pid]; pid = parent[pid] {
		if pid == ancestor {
			return true
		}
		seen[pid] = true
	}
	return false
}

// Launcher says who started an emulator, as far as the process table
// shows. The zero value means nobody is left: the emulator is an orphan
// whose launching process has exited (its parent chain ends at launchd).
type Launcher struct {
	// Spyder: the chain from the emulator reaches spyder itself, which
	// started it and may halt it once it is idle.
	Spyder bool
	// Proc is the nearest live ancestor that is neither part of the
	// emulator, spyder nor launchd: another tool that started it and is
	// still running. Zero PID when there is none.
	Proc Proc
}

// Live reports whether another tool that started the emulator is still
// running. Such an emulator is that tool's, never spyder's to halt.
func (l Launcher) Live() bool { return !l.Spyder && l.Proc.PID > 0 }

// String says how the watcher judged the launcher, for logs and notices.
func (l Launcher) String() string {
	switch {
	case l.Spyder:
		return "started by spyder"
	case l.Proc.PID > 0:
		cmd := l.Proc.Command
		if len(cmd) > 100 {
			cmd = cmd[:100] + "…"
		}
		return fmt.Sprintf("started by %s (pid %d), still running", cmd, l.Proc.PID)
	}
	return "no launching process found (orphaned, parent chain ends at launchd)"
}

// findLauncher walks up from the device's root process. Reaching self
// means spyder started it, whatever shell or wrapper sits between.
// Otherwise the first ancestor that is not part of the emulator itself
// (its launcher, SDK helpers) and not launchd is the launching process:
// a cv job's recipe, a test, a terminal, Android Studio. Only emulators
// are asked: a simulator's ancestor is always CoreSimulator's own
// service, which says nothing about who wants it.
func findLauncher(procs []Proc, root, self int) Launcher {
	byPID := map[int]Proc{}
	for _, p := range procs {
		byPID[p.PID] = p
	}
	var out Launcher
	seen := map[int]bool{root: true}
	for pid := byPID[root].PPID; pid > 1 && !seen[pid]; pid = byPID[pid].PPID {
		seen[pid] = true
		p, ok := byPID[pid]
		if !ok {
			break
		}
		if self > 0 && pid == self {
			return Launcher{Spyder: true}
		}
		if out.Proc.PID == 0 && !deviceInternal(p) {
			out.Proc = p
		}
	}
	return out
}

// selfFamily is self, its ancestors and its descendants.
func selfFamily(procs []Proc, self int) map[int]bool {
	out := map[int]bool{}
	if self <= 0 {
		return out
	}
	parent := map[int]int{}
	for _, p := range procs {
		parent[p.PID] = p.PPID
	}
	for pid := self; pid > 1 && !out[pid]; pid = parent[pid] {
		out[pid] = true
	}
	_, _, below := treeTotals(procs, self)
	for pid := range below {
		out[pid] = true
	}
	return out
}

// externalDrivers lists processes outside every device tree and outside
// skip (spyder itself) whose command line names the device: its UDID,
// serial, AVD name or simulator name. `xcodebuild -destination id=…` or
// `name=iPhone 16`, `adb -s emulator-5554 …` and `flutter run -d …` all
// count as someone using it. others are the other running devices'
// names: a mention of a longer one ("iPhone 16 Pro") is not a mention of
// this one ("iPhone 16").
func externalDrivers(procs []Proc, d Device, inTree map[int]bool, skip func(Proc) bool, others ...string) []string {
	var longer []string
	for _, o := range others {
		if len(o) > len(d.Name) && strings.HasPrefix(o, d.Name) {
			longer = append(longer, o)
		}
	}
	var needles []string
	for _, n := range []string{d.ID, d.Name} {
		if len(n) >= 4 {
			needles = append(needles, n)
		}
	}
	var out []string
	for _, p := range procs {
		if inTree[p.PID] || deviceInternal(p) || (skip != nil && skip(p)) {
			continue
		}
		for _, n := range needles {
			if containsWord(p.Command, n, longer...) {
				out = append(out, filepath.Base(strings.Fields(p.Command)[0]))
				break
			}
		}
	}
	return out
}

// DriversOf lists the processes in ps output (PSArgs) that the watcher
// would take as driving d: outside every device tree and outside self's
// family, naming d on their command line. A live test calls it before
// it starts, since a stray shell naming its device would keep it up.
func DriversOf(psOut string, d Device, self int) []string {
	procs := ParsePS(psOut)
	inTree := map[int]bool{}
	for _, dev := range discover(procs) {
		_, _, tree := treeTotals(procs, dev.PID)
		for pid := range tree {
			inTree[pid] = true
		}
	}
	skip := selfFamily(procs, self)
	var out []string
	for _, p := range procs {
		if inTree[p.PID] || deviceInternal(p) || skip[p.PID] {
			continue
		}
		for _, n := range []string{d.ID, d.Name} {
			if len(n) >= 4 && containsWord(p.Command, n) {
				out = append(out, strconv.Itoa(p.PID)+" "+p.Command)
				break
			}
		}
	}
	return out
}

// deviceInternal reports processes that belong to an emulator or
// simulator although they sit outside its tree: the emulator launcher,
// the SDK's helpers (netsimd, crashpad_handler) and CoreSimulator's own
// services.
func deviceInternal(p Proc) bool {
	f := strings.Fields(p.Command)
	if len(f) == 0 {
		return true
	}
	exe := f[0]
	base := filepath.Base(exe)
	return base == "emulator" || strings.HasPrefix(base, "qemu-system") || base == "launchd_sim" ||
		strings.Contains(exe, "/emulator/") || strings.Contains(exe, "/CoreSimulator/")
}

// containsWord reports whether s contains n bounded by non-identifier
// characters, so "pixel" does not match "pixel_fold". An occurrence that
// is the start of one of longer, itself bounded, does not count.
func containsWord(s, n string, longer ...string) bool {
	bounded := func(start, end int) bool {
		return (start == 0 || !identByte(s[start-1])) && (end == len(s) || !identByte(s[end]))
	}
	for i := 0; ; {
		j := strings.Index(s[i:], n)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(n)
		if bounded(start, end) {
			partOfLonger := false
			for _, l := range longer {
				if len(l) > len(n) && strings.HasPrefix(s[start:], l) && bounded(start, start+len(l)) {
					partOfLonger = true
					break
				}
			}
			if !partOfLonger {
				return true
			}
		}
		i = start + 1
	}
}

func identByte(b byte) bool {
	return b == '_' || b == '-' || b == '.' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

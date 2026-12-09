// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package vdevidle

import (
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
// serial or AVD name. `xcodebuild -destination id=…`, `adb -s
// emulator-5554 …` and `flutter run -d …` all count as someone using it.
func externalDrivers(procs []Proc, d Device, inTree map[int]bool, skip func(Proc) bool) []string {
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
			if containsWord(p.Command, n) {
				out = append(out, filepath.Base(strings.Fields(p.Command)[0]))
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
// characters, so "pixel" does not match "pixel_fold".
func containsWord(s, n string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], n)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(n)
		if (start == 0 || !identByte(s[start-1])) && (end == len(s) || !identByte(s[end])) {
			return true
		}
		i = start + 1
	}
}

func identByte(b byte) bool {
	return b == '_' || b == '-' || b == '.' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

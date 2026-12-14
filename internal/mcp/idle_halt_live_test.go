// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/simlease"
	"github.com/marcelocantos/spyder/internal/vdevidle"
)

// TestIdleHalt_Live is 🎯T308's oracle. It boots an emulator through
// emu_boot and two simulators outside spyder, leaves them idle, and
// checks that the watcher, with the real host probes and a 2-minute
// limit, halts the emulator and one simulator, naming who started the
// emulator, while the simulator with a keep-alive stays booted. The
// watcher is restricted to these three devices, so nothing else on the
// host is touched.
//
// SPYDER_LIVE_IDLE_AVD names an existing AVD that is not running.
// SPYDER_LIVE_IDLE_SIM_TYPE is a simctl device type ("iPhone 16");
// SPYDER_LIVE_IDLE_SIM_RUNTIME optionally picks the runtime. Run it
// outside the lab pool: a held lab pool counts as use.
func TestIdleHalt_Live(t *testing.T) {
	avd, simType := os.Getenv("SPYDER_LIVE_IDLE_AVD"), os.Getenv("SPYDER_LIVE_IDLE_SIM_TYPE")
	if avd == "" || simType == "" {
		t.Skip("set SPYDER_LIVE_IDLE_AVD=<avd> and SPYDER_LIVE_IDLE_SIM_TYPE=<device type> to run")
	}
	runtime := os.Getenv("SPYDER_LIVE_IDLE_SIM_RUNTIME")
	// Any other process naming the AVD (a shell waiting on this test, an
	// adb -s left running) is a driver to the watcher and would keep the
	// emulator up for the whole run. Refuse to start rather than fail
	// after eight minutes.
	if out, err := exec.Command("ps", vdevidle.PSArgs...).Output(); err == nil {
		if drivers := vdevidle.DriversOf(string(out), vdevidle.Device{Kind: vdevidle.KindEmulator, ID: avd, Name: avd}, os.Getpid()); len(drivers) > 0 {
			t.Fatalf("processes outside this test name the AVD %q, so the watcher would count them as using it; "+
				"stop them or run the test from a wrapper that does not name the AVD:\n%s", avd, strings.Join(drivers, "\n"))
		}
	}
	dir := t.TempDir()
	t.Setenv(paths.DataDirEnv, dir)
	ctx := context.Background()

	leases, err := simlease.New(&simlease.Args{Simctl: simlease.XcrunSimctl{}, Path: filepath.Join(dir, "leases.json")})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler()
	h.SetSimLeases(leases)

	simctl := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("xcrun", append([]string{"simctl"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("simctl %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	state := func(udid string) string {
		var raw struct {
			Devices map[string][]struct{ UDID, State string } `json:"devices"`
		}
		_ = json.Unmarshal([]byte(simctl("list", "devices", "--json")), &raw)
		for _, devs := range raw.Devices {
			for _, d := range devs {
				if strings.EqualFold(d.UDID, udid) {
					return d.State
				}
			}
		}
		return "gone"
	}
	mkSim := func(name string) string {
		args := []string{"create", name, simType}
		if runtime != "" {
			args = append(args, runtime)
		}
		udid := strings.ToUpper(simctl(args...))
		t.Cleanup(func() {
			_ = exec.Command("xcrun", "simctl", "shutdown", udid).Run()
			_ = exec.Command("xcrun", "simctl", "delete", udid).Run()
		})
		simctl("boot", udid)
		return udid
	}
	idleSim := mkSim("spyder-idle-live-halt")
	keptSim := mkSim("spyder-idle-live-keep")

	res, err := h.Dispatch(ctx, "emu_boot", map[string]any{"name": avd, "owner": "idle-live-test"})
	if err != nil || res.IsError {
		t.Fatalf("emu_boot: %v %s", err, callText(res))
	}
	t.Cleanup(func() {
		out, _ := exec.Command("ps", "-A", "-o", "pid=,command=").Output()
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "qemu-system") && strings.Contains(line, "-avd "+avd) {
				t.Errorf("emulator %s still running after the test: %s", avd, strings.TrimSpace(line))
				if f := strings.Fields(line); len(f) > 0 {
					_ = exec.Command("kill", f[0]).Run()
				}
			}
		}
	})

	only := func(d vdevidle.Device) bool {
		return (d.Kind == vdevidle.KindEmulator && d.Name == avd) || d.ID == idleSim || d.ID == keptSim
	}
	w := h.NewIdleHaltWatcher(vdevidle.Config{
		IdleAfter: 2 * time.Minute,
		Interval:  10 * time.Second,
		KeepPath:  filepath.Join(dir, "keep.json"),
		AuditPath: filepath.Join(dir, "halts.jsonl"),
	}, vdevidle.SystemHost("http://127.0.0.1:18746"), only, nil)
	if err := w.SetKeep(vdevidle.Keep{Device: keptSim, Reason: "live test: must stay up"}); err != nil {
		t.Fatal(err)
	}

	halted := map[string]vdevidle.Halt{}
	deadline := time.Now().Add(8 * time.Minute)
	for time.Now().Before(deadline) && len(halted) < 2 {
		w.Tick(ctx)
		st := w.Status()
		for _, hl := range st.Halts {
			if hl.Error != "" {
				t.Fatalf("halt failed: %+v", hl)
			}
			halted[hl.Device.Kind+":"+hl.Device.PIDKey()] = hl
		}
		var rows []string
		for _, d := range st.Devices {
			rows = append(rows, d.Kind+" "+d.ID+" "+d.Verdict+" idle "+d.IdleFor+" by "+d.LastUseBy)
		}
		t.Logf("tick: %s", strings.Join(rows, "; "))
		time.Sleep(10 * time.Second)
	}

	emu, ok := halted[vdevidle.KindEmulator+":"+avd]
	if !ok {
		t.Fatalf("emulator not halted: %+v", w.Status())
	}
	if !strings.Contains(emu.StartedBy, "emu_boot by idle-live-test") {
		t.Errorf("halt does not say who started the emulator: %q", emu.StartedBy)
	}
	// The emulator is a child of this process, which is the watcher's
	// spyder: the halt says so instead of treating the test as a live
	// foreign launcher (🎯T332).
	if emu.Launcher != "started by spyder" || !strings.Contains(emu.Reason, emu.Launcher) {
		t.Errorf("halt does not record the launcher it found: launcher %q, reason %q", emu.Launcher, emu.Reason)
	}
	if _, ok := halted[vdevidle.KindSimulator+":"+idleSim]; !ok {
		t.Fatalf("idle simulator not halted: %+v", w.Status())
	}
	if s := state(idleSim); s != "Shutdown" {
		t.Errorf("idle simulator is %s after its halt", s)
	}
	if s := state(keptSim); s != "Booted" {
		t.Errorf("kept simulator is %s; the keep-alive should have kept it up", s)
	}
	for _, d := range w.Status().Devices {
		if d.ID == keptSim && !strings.HasPrefix(d.Verdict, "exempt: keep-alive") {
			t.Errorf("kept simulator verdict %q", d.Verdict)
		}
	}
	if rec, ok := leases.BootRecord(avd); ok {
		t.Errorf("boot record survived the halt: %+v", rec)
	}
	audit, _ := os.ReadFile(filepath.Join(dir, "halts.jsonl"))
	if n := strings.Count(string(audit), "\n"); n != 2 {
		t.Errorf("audit has %d lines, want 2: %s", n, audit)
	}
	for _, hl := range halted {
		t.Logf("halted %s %s (%s): %s; last use %s; started by %s", hl.Device.Kind, hl.Device.ID, hl.Device.Name, hl.Reason, hl.LastUseBy, hl.StartedBy)
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package simemu

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// launchdPATH is the PATH launchd/run-spyder.sh gives the daemon: no
// Android SDK directories.
const launchdPATH = "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

// TestFoldableAVDCreateBoot_Live checks 🎯T282 and 🎯T296's emulator path
// with the daemon's PATH: emu_create makes a foldable AVD from
// pixel_9_pro_fold, emu_boot starts it, and it is shut down and deleted
// afterwards. SPYDER_LIVE_AVD_IMAGE is an installed system image package,
// for example "system-images;android-37.1;google_apis_ps16k;arm64-v8a".
func TestFoldableAVDCreateBoot_Live(t *testing.T) {
	image := os.Getenv("SPYDER_LIVE_AVD_IMAGE")
	if image == "" {
		t.Skip("set SPYDER_LIVE_AVD_IMAGE=<system image package> to run")
	}
	t.Setenv("PATH", launchdPATH)
	name := fmt.Sprintf("spyder_live_fold_%d", os.Getpid())
	if err := AVDCreate(name, image, "pixel_9_pro_fold"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := AVDDelete(name); err != nil {
			t.Errorf("delete: %v", err)
		}
	})
	home, _ := os.UserHomeDir()
	cfg, err := os.ReadFile(filepath.Join(home, ".android", "avd", name+".avd", "config.ini"))
	if err != nil || !strings.Contains(string(cfg), "hw.sensor.posture_list") {
		t.Fatalf("not a foldable AVD: %v", err)
	}
	if _, err := AVDBoot(name); err != nil {
		t.Fatal(err)
	}
	// Find its serial: the emulator whose console names this AVD.
	serial := ""
	deadline := time.Now().Add(3 * time.Minute)
	for serial == "" && time.Now().Before(deadline) {
		out, _ := exec.Command("adb", "devices").Output()
		for line := range strings.SplitSeq(string(out), "\n") {
			s, _, _ := strings.Cut(line, "\t")
			if !strings.HasPrefix(s, "emulator-") {
				continue
			}
			if n, _ := exec.Command("adb", "-s", s, "emu", "avd", "name").Output(); strings.HasPrefix(strings.TrimSpace(string(n)), name) {
				serial = s
			}
		}
		time.Sleep(2 * time.Second)
	}
	if serial == "" {
		t.Fatalf("%s never appeared in adb devices", name)
	}
	t.Logf("%s booted as %s", name, serial)
	if err := AVDShutdown(serial); err != nil {
		t.Fatal(err)
	}
	// Delete only once the emulator has exited.
	for time.Now().Before(deadline) {
		out, _ := exec.Command("adb", "devices").Output()
		if !strings.Contains(string(out), serial) {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("%s did not exit", serial)
}

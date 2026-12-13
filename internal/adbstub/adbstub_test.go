// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbstub

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestLiveRequested(t *testing.T) {
	for _, name := range []string{"SPYDER_LIVE_ANDROID_SERIAL", "SPYDER_NOTIFY_LIVE", "SPYDER_AGENT_RECONNECT_LIVE"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "1")
			if !LiveRequested() {
				t.Errorf("%s set, LiveRequested() = false", name)
			}
		})
	}
}

func TestStubSeesNoDevicesAndRefusesTheRest(t *testing.T) {
	dir, err := Dir()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	path, err := exec.LookPath("adb")
	if err != nil || !strings.HasPrefix(path, dir) {
		t.Fatalf("adb resolves to %q (%v), want the stub in %s", path, err, dir)
	}
	out, err := exec.Command("adb", "devices", "-l").Output()
	if err != nil || strings.TrimSpace(string(out)) != "List of devices attached" {
		t.Errorf("adb devices -l: %q, %v", out, err)
	}
	if err := exec.Command("adb", "-s", "x", "shell", "true").Run(); err == nil {
		t.Error("the stub ran a device command")
	}
}

func TestInheritedWirelessEnvironmentKeepsStubs(t *testing.T) {
	env := []string{"SPYDER_LIVE_WIFI_SERIAL=lab", "SPYDER_LIVE_WIFI_APK=anything", "SPYDER_LIVE_WIFI_RECONNECT=1"}
	if liveRequested(env, nil) || !liveRequested(env, []string{"-spyder-live-wifi"}) {
		t.Fatal("only an explicit Wi-Fi journey may use real adb")
	}
}

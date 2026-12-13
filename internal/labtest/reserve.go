// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package labtest reserves the demo-only physical fixtures used by the
// submission tests. The operator pins the lab inventory id independently.
package labtest

import (
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"testing"
)

// Reserve uses the isolated development daemon only. The caller must
// also hold the lab pool for the duration of the test.
func Reserve(t *testing.T, platform string) string {
	t.Helper()
	alias, key, env := "S21", "android_serial", "SPYDER_LIVE_T315_ANDROID"
	if platform == "ios" {
		alias, key, env = "Minicades Test iPhone", "ios_uuid", "SPYDER_LIVE_T315_IOS"
	}
	if platform == "ios-peer" {
		platform, alias, key, env = "ios", "Jevons", "ios_uuid", "SPYDER_LIVE_T315_IOS_PEER"
	}
	id := os.Getenv(env)
	if id == "" {
		t.Skip("set " + env + " to the lab hardware id")
	}

	check := func() {
		var entry map[string]any
		if err := json.Unmarshal(devCLI(t, "resolve", alias, "--json"), &entry); err != nil {
			t.Fatal(err)
		}
		attrs, _ := entry["attrs"].(map[string]any)
		if entry["alias"] != alias || entry[key] != id || entry["platform"] != platform || attrs["availability"] == "personal-daily" {
			t.Fatalf("refusing unverified lab device %s", alias)
		}
	}
	check()
	ReserveName(t, alias)
	check()

	return id
}

// ReserveName also permits a disposable emulator started by the test.
func ReserveName(t *testing.T, alias string) {
	t.Helper()
	owner := "spyder-t315-" + strconv.Itoa(os.Getpid())
	devCLI(t, "reserve", alias, "--as", owner, "--ttl", "600")
	t.Cleanup(func() { devCLI(t, "release", alias, "--as", owner) })
	t.Logf("reserved %s on :3132 for %s", alias, owner)
}

func devCLI(t *testing.T, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("../../bin/spyder", args...)
	cmd.Env = append(os.Environ(), "SPYDER_DAEMON_URL=http://127.0.0.1:3132")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("spyder %s: %v: %s", args[0], err, out)
	}
	return out
}

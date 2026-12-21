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

	"github.com/marcelocantos/spyder/internal/inventory"
)

// Reserve uses the isolated development daemon only. The caller must
// also hold the lab pool for the duration of the test.
func Reserve(t *testing.T, platform string) string {
	t.Helper()
	alias, env := "S21", "SPYDER_LIVE_T315_ANDROID"
	if platform == "ios" {
		alias, env = "Minicades Test iPhone", "SPYDER_LIVE_T315_IOS"
	}
	if platform == "ios-peer" {
		platform, alias, env = "ios", "Jevons", "SPYDER_LIVE_T315_IOS_PEER"
	}
	id := os.Getenv(env)
	if id == "" {
		t.Skip("set " + env + " to the lab hardware id")
	}

	check := func() {
		var entry inventory.Entry
		if err := json.Unmarshal(devCLI(t, "resolve", alias, "--json"), &entry); err != nil {
			t.Fatal(err)
		}
		hardwareID := entry.AndroidSerial
		if platform == "ios" {
			hardwareID = entry.IOSUUID
		}
		if entry.Alias != alias || hardwareID != id || entry.Platform != platform || entry.Personal() {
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

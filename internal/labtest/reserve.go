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
	id := os.Getenv(env)
	if id == "" {
		t.Skip("set " + env + " to the lab hardware id")
	}
	owner := "spyder-t315-" + strconv.Itoa(os.Getpid())
	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("../../bin/spyder", args...)
		cmd.Env = append(os.Environ(), "SPYDER_DAEMON_URL=http://127.0.0.1:3132")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("spyder %s: %v: %s", args[0], err, out)
		}
		return out
	}
	check := func() {
		var entry map[string]any
		if err := json.Unmarshal(run("resolve", alias, "--json"), &entry); err != nil {
			t.Fatal(err)
		}
		attrs, _ := entry["attrs"].(map[string]any)
		if entry["alias"] != alias || entry[key] != id || entry["platform"] != platform || attrs["availability"] == "personal-daily" {
			t.Fatalf("refusing unverified lab device %s", alias)
		}
	}
	check()
	run("reserve", alias, "--as", owner, "--ttl", "600")
	t.Cleanup(func() { run("release", alias, "--as", owner) })
	check()
	t.Logf("reserved %s on :3132 for %s", alias, owner)
	return id
}

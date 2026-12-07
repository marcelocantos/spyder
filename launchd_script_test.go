// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/listenaddr"
)

// runSpyderAddr runs launchd/run-spyder.sh --print-addr with SPYDER_ADDR
// set to addr, or removed when addr is nil.
func runSpyderAddr(t *testing.T, addr *string) string {
	t.Helper()
	cmd := exec.Command("sh", "launchd/run-spyder.sh", "--print-addr")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "SPYDER_ADDR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if addr != nil {
		cmd.Env = append(cmd.Env, "SPYDER_ADDR="+*addr)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run-spyder.sh --print-addr: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// 🎯T290: when the LaunchAgent plist leaves SPYDER_ADDR unset, the wrapper
// must still bind loopback, not every interface.
func TestRunSpyderScriptDefaultsToLoopback(t *testing.T) {
	got := runSpyderAddr(t, nil)
	if !listenaddr.IsLoopback(got) {
		t.Fatalf("run-spyder.sh defaults SPYDER_ADDR to %q, which is not loopback", got)
	}
	if want := "127.0.0.1:3030"; got != want {
		t.Fatalf("run-spyder.sh default SPYDER_ADDR = %q; want %q", got, want)
	}
}

// An explicit SPYDER_ADDR still wins, so a LAN bind stays possible when asked for.
func TestRunSpyderScriptKeepsExplicitAddr(t *testing.T) {
	lan := ":3030"
	if got := runSpyderAddr(t, &lan); got != lan {
		t.Fatalf("explicit SPYDER_ADDR=%q became %q", lan, got)
	}
}

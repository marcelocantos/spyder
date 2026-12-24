// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/adbserver"
)

// Whatever spyder command first runs adb may be the one that starts its
// server, so the whole program carries the setting (🎯T357), unless the
// caller chose a value.
func TestSpyderChildrenInheritAdbKeepalive(t *testing.T) {
	const child = "SPYDER_KEEPALIVE_CHILD"
	if os.Getenv(child) != "" {
		out, err := exec.Command("sh", "-c", `echo "$`+adbserver.KeepaliveEnv+`"`).Output()
		fmt.Printf("sees [%s] %v\n", strings.TrimSpace(string(out)), err)
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for set, want := range map[string]string{"": "30", "0": "0", "600": "600"} {
		cmd := exec.Command(self, "-test.run=^TestSpyderChildrenInheritAdbKeepalive$")
		cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool {
			return strings.HasPrefix(v, adbserver.KeepaliveEnv+"=")
		}), child+"=1")
		if set != "" {
			cmd.Env = append(cmd.Env, adbserver.KeepaliveEnv+"="+set)
		}
		out, err := cmd.Output()
		if err != nil || !strings.Contains(string(out), "sees ["+want+"] <nil>") {
			t.Errorf("caller set %q: a child %q (%v), want %s", set, out, err, want)
		}
	}
}

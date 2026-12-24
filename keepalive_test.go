// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/adbserver"
)

// Whatever spyder command first runs adb may be the one that starts its
// server, so the whole program carries the setting (🎯T357).
func TestSpyderChildrenTurnAdbKeepaliveOff(t *testing.T) {
	out, err := exec.Command("sh", "-c", `echo "$`+adbserver.KeepaliveEnv+`"`).Output()
	if err != nil || strings.TrimSpace(string(out)) != "0" {
		t.Fatalf("a child sees %s=%q (%v), want 0", adbserver.KeepaliveEnv, out, err)
	}
}

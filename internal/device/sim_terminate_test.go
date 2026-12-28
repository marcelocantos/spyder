// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// stubXcrun puts a script in xcrun's place. It answers `simctl spawn …
// launchctl list` and `simctl launch`, and signals nothing.
func stubXcrun(t *testing.T, list string) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "list")
	if err := os.WriteFile(out, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\ncase \"$2\" in\nspawn) /bin/cat '%s' ;;\nlaunch) echo 'com.example.app: 4321' ;;\nesac\n", out)
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestSimulatorTerminate_VerifiesExit(t *testing.T) {
	const header = "PID\tStatus\tLabel\n"
	for _, c := range []struct {
		name, list string
		wantErr    bool
	}{
		{"gone", header, false},
		{"survives", header + "4321\t0\tUIKitApplication:com.example.app[1][rb-legacy]\n", true},
		{"cannot tell", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			stubXcrun(t, c.list)
			err := NewSimulatorAdapter().TerminateApp("SIM-TEST", "com.example.app")
			if (err != nil) != c.wantErr || errors.Is(err, ErrStillRunning) != c.wantErr {
				t.Fatalf("err = %v, want still running: %v", err, c.wantErr)
			}
		})
	}
}

func TestSimulatorLaunch_ReportsItsPID(t *testing.T) {
	stubXcrun(t, "")
	ctx, pid := WithLaunchedPID(manualRequest())
	if err := LaunchAppContext(ctx, NewSimulatorAdapter(), "SIM-TEST", "com.example.app", nil); err != nil {
		t.Fatal(err)
	}
	if got := pid.Load(); got != 4321 {
		t.Fatalf("launched pid = %d, want 4321", got)
	}
}

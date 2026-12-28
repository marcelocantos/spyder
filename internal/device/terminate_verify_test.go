// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// isExitProbe recognises the question Android's terminate asks after a
// force-stop.
func isExitProbe(args []string) bool {
	return strings.HasSuffix(args[len(args)-1], "echo RUNNING || echo NOT_RUNNING")
}

// An app that ignores SIGTERM keeps its pid (SDL only loses its
// window), so a terminate succeeds only once the process is gone. The
// fake records signals and never sends one.
func TestIOSTerminate_VerifiesExit(t *testing.T) {
	for _, c := range []struct {
		name string
		// diesOn is the signal that ends the fake process.
		diesOn      string
		canForce    bool
		wantSignals []string
		wantErr     bool
	}{
		{"exits on the first signal", "term", true, []string{"term"}, false},
		{"ignores it and is killed", "kill", true, []string{"term", "kill"}, false},
		{"survives both", "", true, []string{"term", "kill"}, true},
		{"cannot be killed", "", false, []string{"term"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var signals []string
			alive := true
			signal := func(name string) func(string, string, int) error {
				return func(string, string, int) error {
					signals = append(signals, name)
					alive = alive && c.diesOn != name
					return nil
				}
			}
			probe := IOSProcessProbe{
				InstalledExecutable: func(string, string) (string, error) { return runnerProbeExe, nil },
				MajorVersion:        func(string) (int, error) { return 27, nil },
				Acquire: func(string) (IOSProcessListConn, func(), error) {
					running := identityProcesses{}
					if alive {
						running = append(running, identityProcesses{{Pid: 42, Path: runnerProbeExe}}...)
					}
					return running, func() {}, nil
				},
				Kill:       signal("term"),
				Invalidate: func(string) {},
				ExitWait:   time.Millisecond,
			}
			if c.canForce {
				probe.ForceKill = signal("kill")
			}
			err := NewIOSProcessProbeAdapter(probe).TerminateAppContext(manualRequest(), "dut", TestBouncingBallBundleID)
			if errors.Is(err, ErrStillRunning) != c.wantErr || (err != nil) != c.wantErr {
				t.Errorf("err = %v, want a failure: %v", err, c.wantErr)
			}
			if !slices.Equal(signals, c.wantSignals) {
				t.Errorf("signals = %v, want %v", signals, c.wantSignals)
			}
		})
	}
}

// force-stop exits 0 either way, so the answer comes from asking. The
// unattended policy must allow that question.
func TestAndroidTerminate_VerifiesExit(t *testing.T) {
	for _, c := range []struct {
		answer  string
		wantErr bool
	}{{"NOT_RUNNING", false}, {"RUNNING", true}, {"", true}} {
		t.Run(c.answer, func(t *testing.T) {
			stops := 0
			restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
				if isExitProbe(args) {
					return []byte(c.answer + "\n"), nil, nil
				}
				stops++
				return nil, nil, nil
			})
			defer restore()
			ctx := WithUnattended(t.Context())
			err := Mutate(ctx, "S", "terminate", func(context.Context) error { return nil }, func(ctx context.Context) (Staged, error) {
				return Staged{}, NewAndroidAdapter().TerminateAppContext(ctx, "S", "com.example.app")
			})
			if errors.Is(err, ErrStillRunning) != c.wantErr || (err != nil) != c.wantErr {
				t.Errorf("err = %v, want a failure: %v", err, c.wantErr)
			}
			if stops != 1 {
				t.Errorf("force-stop sent %d times", stops)
			}
		})
	}
}

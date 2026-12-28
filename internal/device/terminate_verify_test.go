// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/appservice"

	"github.com/marcelocantos/spyder/internal/goios"
)

// isExitProbe recognises the question Android's terminate asks after a
// force-stop.
func isExitProbe(args []string) bool {
	return strings.HasSuffix(args[len(args)-1], runningProbeAnswer)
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
		// A list that reads as empty says nothing about the app.
		{"process list goes empty", "blank", false, []string{"term"}, true},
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
					// Never empty: a running device always has other processes.
					running := identityProcesses{{Pid: 1, Path: "/sbin/launchd"}}
					if alive {
						running = append(running, identityProcesses{{Pid: 42, Path: runnerProbeExe}}...)
					}
					if c.diesOn == "blank" && len(signals) > 0 {
						running = identityProcesses{}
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
			if c.diesOn != "blank" && errors.Is(err, ErrStillRunning) != c.wantErr || (err != nil) != c.wantErr {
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
	}{{"NOT_RUNNING", false}, {"RUNNING", true}, {"UNKNOWN", true}, {"", true}} {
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

// An adb that failed says nothing about the app, even when its own words
// are "not running".
func TestAndroidAppPID_FailedProbeIsNotAbsence(t *testing.T) {
	bin := t.TempDir()
	// Only there to be found on PATH; the hook answers every call.
	if err := os.WriteFile(filepath.Join(bin, "adb"), []byte("#!/bin/sh\nexit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for _, c := range []struct {
		name    string
		stderr  string
		unknown bool
	}{
		{"pidof found nothing", "", false},
		{"adb could not reach its server", "* daemon not running; starting now", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			restore := SetAndroidAdbForTest(func(context.Context, ...string) ([]byte, []byte, error) {
				// sh stands in for adb's exit status; it touches nothing.
				return nil, []byte(c.stderr), exec.Command("/bin/sh", "-c", "exit 1").Run()
			})
			defer restore()
			_, err := NewAndroidAdapter().AppPIDContext(t.Context(), "S", "com.example.app")
			if err == nil || PIDUnknown(err, 0) != c.unknown {
				t.Errorf("err = %v, unknown = %v, want %v", err, PIDUnknown(err, 0), c.unknown)
			}
		})
	}
}

// The lookup before a terminate that reads an empty list has found
// nothing out, and must not report the app stopped.
func TestIOSTerminate_EmptyListIsNotAlreadyStopped(t *testing.T) {
	err := identityProbe(nil).TerminateAppContext(manualRequest(), "dut", TestBouncingBallBundleID)
	if err == nil {
		t.Fatal("an empty process list was reported as a stopped app")
	}
}

// coreDeviceFallback is an adapter whose devicectl fails, leaving the
// app running, so terminate goes on to the appservice kill. The fake
// xcrun only exits; nothing is signalled.
func coreDeviceFallback(t *testing.T) *IOSAdapter {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "xcrun"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	a := identityProbe([]appservice.Process{{Pid: 42, Path: "/var/containers/Bundle/Application/EXPECTED/StockCars.app/StockCars"}})
	a.asPool = goios.NewServicePool(socketResolver{}, func(ios.DeviceEntry) (*appservice.Connection, error) {
		return &appservice.Connection{}, nil
	}, func(*appservice.Connection) error { return nil }, time.Minute)
	return a
}

// devicectl may have delivered its signal although it failed, so a
// refusal of the fallback does not leave the stop to be tried again.
func TestIOSTerminate_UnattendedStopIsFinalOnceDevicectlWasAsked(t *testing.T) {
	a := coreDeviceFallback(t)
	refused := errors.New("the app is in use now")
	asked := 0
	ctx := WithUnattended(t.Context())
	err := Mutate(ctx, "dut", "terminate", func(context.Context) error {
		if asked++; asked > 1 { // the entry permit is devicectl's
			return refused
		}
		return nil
	}, func(ctx context.Context) (Staged, error) {
		return Staged{}, a.TerminateAppContext(ctx, "dut", "com.example.app")
	})
	if !errors.Is(err, ErrStillRunning) {
		t.Fatalf("err = %v, want one that ends the stop", err)
	}
}

// A kill that has to queue for the connection would be sent on an answer
// about the device that is no longer fresh.
func TestIOSTerminate_UnattendedKillDoesNotWaitOutItsPermit(t *testing.T) {
	a := coreDeviceFallback(t)
	release := make(chan struct{})
	defer close(release)
	a.asPool = goios.NewServicePool(socketResolver{}, func(ios.DeviceEntry) (*appservice.Connection, error) {
		<-release
		return nil, errors.New("fake: no connection")
	}, func(*appservice.Connection) error { return nil }, time.Minute)
	ctx, cancel := context.WithTimeout(WithUnattended(t.Context()), 4*unattendedKillWait)
	defer cancel()
	start := time.Now()
	err := Mutate(ctx, "dut", "terminate", func(context.Context) error { return nil }, func(ctx context.Context) (Staged, error) {
		return Staged{}, a.TerminateAppContext(ctx, "dut", "com.example.app")
	})
	if took := time.Since(start); err == nil || took > 2*unattendedKillWait {
		t.Fatalf("err = %v after %v, want the kill abandoned", err, took)
	}
}

// An entry with no path might be the app, so finding the app by name in
// such a list has found nothing out.
func TestIOSTerminate_UnreadableProcessIsNotAlreadyStopped(t *testing.T) {
	a := identityProbe([]appservice.Process{{Pid: 1, Path: "/sbin/launchd"}, {Pid: 42}})
	if err := a.TerminateAppContext(manualRequest(), "dut", TestBouncingBallBundleID); err == nil {
		t.Fatal("a list with an unreadable process was reported as a stopped app")
	}
}

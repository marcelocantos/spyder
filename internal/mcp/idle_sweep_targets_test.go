// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/marcelocantos/spyder/internal/battery"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/simlease"
)

const (
	deletedSim  = "0169291B-C33A-47FD-93E3-4F3BCAA52C0E"
	existingSim = "7E3E4648-F5B0-4B45-8737-5DDDE5615436"
	coreDevID   = "53F85BAC-9B4A-5392-886A-DE30C2F764E3" // version-5 CoreDevice identifier
	desktopExe  = "/Users/marcelo/work/github.com/squz/multimaze2/bin/multimaze"
	desktopApp  = "/Users/marcelo/work/github.com/squz/esfera2/bin/esfera2"
)

func stubKnownSims(t *testing.T, ids []string, err error) {
	t.Helper()
	orig := listKnownSimulators
	t.Cleanup(func() { listKnownSimulators = orig })
	listKnownSimulators = func(context.Context) ([]simlease.Sim, error) {
		if err != nil {
			return nil, err
		}
		var out []simlease.Sim
		for _, id := range ids {
			out = append(out, simlease.Sim{UDID: id, State: "Shutdown"})
		}
		return out, nil
	}
}

// A simulator that simctl no longer lists is forgotten, so the sweep
// stops retrying it every minute.
func TestSweepIdle_DeletedSimulatorForgotten(t *testing.T) {
	h, ad := newInUseHandler(t)
	stubKnownSims(t, []string{existingSim}, nil)
	now := time.Now()
	h.launched.Note(deletedSim, appName, ran(now.Add(-time.Hour)))
	synctest.Test(t, func(t *testing.T) {
		h.sweepIdle(now, nil)
		synctest.Wait()
	})
	if got := h.launched.OnDevice(deletedSim); len(got) != 0 {
		t.Fatalf("deleted simulator still recorded: %v", got)
	}
	if got := ad.stoppedApps(); len(got) != 0 {
		t.Fatalf("tried to stop apps on a deleted simulator: %v", got)
	}
}

// When simctl cannot be asked, nothing is treated as deleted.
func TestSweepIdle_SimulatorListFailureForgetsNothing(t *testing.T) {
	h, _ := newInUseHandler(t)
	stubKnownSims(t, nil, errors.New("simctl: boom"))
	now := time.Now()
	h.launched.Note(deletedSim, appName, ran(now.Add(-time.Hour)))
	synctest.Test(t, func(t *testing.T) {
		h.sweepIdle(now, nil)
		synctest.Wait()
	})
	if got := h.launched.OnDevice(deletedSim); len(got) != 1 {
		t.Fatalf("forgot a simulator while simctl failed: %v", got)
	}
}

// A simulator that still exists but is shut down is kept.
func TestSweepIdle_ShutdownSimulatorKept(t *testing.T) {
	h, _ := newInUseHandler(t)
	stubKnownSims(t, []string{existingSim}, nil)
	now := time.Now()
	h.launched.Note(existingSim, appName, ran(now.Add(-time.Hour)))
	synctest.Test(t, func(t *testing.T) {
		h.sweepIdle(now, nil)
		synctest.Wait()
	})
	if got := h.launched.OnDevice(existingSim); len(got) != 1 {
		t.Fatalf("shutdown simulator forgotten: %v", got)
	}
}

// An absent physical device or emulator is skipped without being
// forgotten, and its app is stopped once the device is back.
func TestSweepIdle_AbsentPhysicalDeviceSkippedNotForgotten(t *testing.T) {
	for _, id := range []string{"LABSERIAL", "emulator-5556", "00008103-001122334455667A", coreDevID} {
		t.Run(id, func(t *testing.T) {
			h, ad := newInUseHandler(t)
			ad.set(asleep, nil)
			stubKnownSims(t, nil, nil)
			connected := false
			list := func() ([]device.Info, error) {
				if connected {
					return []device.Info{{UUID: id}}, nil
				}
				return nil, nil
			}
			h.ios = &activityAdapter{stubAdapter: &stubAdapter{list: list, terminateApp: ad.stubAdapter.terminateApp}}
			now := time.Now()
			h.launched.Note(id, appName, ran(now.Add(-time.Hour)))
			synctest.Test(t, func(t *testing.T) {
				h.sweepIdle(now, nil)
				synctest.Wait()
				if got := h.launched.OnDevice(id); len(got) != 1 {
					t.Fatalf("absent device forgotten: %v", got)
				}
				if got := ad.stoppedApps(); len(got) != 0 {
					t.Fatalf("contacted absent device: %v", got)
				}
				connected = true
				h.sweepIdle(now, []battery.Sample{{DeviceID: id}})
				synctest.Wait()
				if got := ad.stoppedApps(); len(got) != 1 || got[0] != appName {
					t.Fatalf("returned device not cleaned up: %v", got)
				}
			})
		})
	}
}

// Desktop executables never enter the launch registry, and a desktop
// entry saved by an older daemon is dropped on load and rewritten.
func TestLaunchRegistry_DesktopEntriesExcludedAndDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "launched.json")
	old := `{` +
		`"` + desktopExe + `": {"` + desktopApp + `": {"launched_at": "2026-12-08T16:27:43+11:00", "last_active": "2026-12-13T16:35:16+11:00"}},` +
		`"LABSERIAL": {"com.game": {"launched_at": "2026-12-21T20:54:49+11:00", "last_active": "2026-12-23T01:12:15+11:00"}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newLaunchRegistry(path)
	if got := r.Devices(); len(got) != 1 || got[0] != "LABSERIAL" {
		t.Fatalf("after load: %v", got)
	}
	if got := newLaunchRegistry(path).Devices(); len(got) != 1 || got[0] != "LABSERIAL" {
		t.Fatalf("drop not saved: %v", got)
	}
	r.Note(desktopExe, desktopApp, ran(time.Now()))
	if got := r.OnDevice(desktopExe); len(got) != 0 {
		t.Fatalf("desktop launch recorded: %v", got)
	}

	// A desktop id that reached the registry some other way is dropped
	// by the next sweep.
	r.mu.Lock()
	r.apps[desktopExe] = map[string]launchEntry{desktopApp: {LaunchedAt: time.Now(), LastActive: time.Now()}}
	r.mu.Unlock()
	h, _ := newInUseHandler(t)
	h.launched = r
	stubKnownSims(t, nil, nil)
	h.sweepIdle(time.Now(), nil)
	if got := newLaunchRegistry(path).Devices(); len(got) != 1 || got[0] != "LABSERIAL" {
		t.Fatalf("sweep left desktop entry: %v", got)
	}
}

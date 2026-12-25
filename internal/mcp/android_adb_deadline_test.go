// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/testhome"
)

// 🎯T171: a hung adb screencap must return at the dispatch deadline and must
// not trip daemon-wide self-restart while other devices keep working.
func TestDispatch_AndroidHungScreencap_NoSelfRestart(t *testing.T) {
	saveD := DeadlineDeviceOp
	// Long enough for a loaded machine to have started adb: one that never
	// started cannot be seen to return.
	DeadlineDeviceOp = time.Second
	t.Cleanup(func() { DeadlineDeviceOp = saveD })

	testhome.Data(t, t.TempDir())
	if err := os.WriteFile(paths.InventoryPath(), []byte(testInventory), 0o600); err != nil {
		t.Fatal(err)
	}

	// adbReturned closes when the cancellable adb stub has returned, i.e.
	// the handler goroutine is about to finish. The test waits on this
	// event instead of a wall-clock window, so a loaded machine that is
	// slow to kill and reap the child cannot read as "no restart fired".
	adbReturned := make(chan struct{})
	var adbReturnedOnce sync.Once
	restore := device.SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if len(args) >= 5 && args[2] == "shell" && args[3] == "screencap" {
			defer adbReturnedOnce.Do(func() { close(adbReturned) })
			cmd := exec.CommandContext(ctx, "sleep", "99999")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			err := cmd.Run()
			return nil, nil, err
		}
		return nil, nil, exec.ErrNotFound
	})
	t.Cleanup(restore)

	ios := &stubAdapter{state: func(string) (device.State, error) {
		return device.State{ForegroundApp: "com.example.healthy"}, nil
	}}
	h := NewHandlerWithAdapters(ios, device.NewAndroidAdapter())
	// The grace is how long a cancelled handler gets to return before the
	// daemon restarts itself. It is generous so that killing and reaping
	// the hung child under heavy load still counts as returning in time;
	// a handler that ignores cancellation never returns and trips it.
	const restartGrace = 5 * time.Second
	h.EnableSelfHeal(time.Hour, restartGrace)
	var exits atomic.Int32
	restarted := make(chan struct{})
	var restartedOnce sync.Once
	h.selfRestart = health.NewSelfRestartLimiterForTest(3, time.Hour, func(int) {
		exits.Add(1)
		restartedOnce.Do(func() { close(restarted) })
	})

	started := time.Now()
	res, err := h.Dispatch(context.Background(), "screenshot", map[string]any{"device": "Raspberry"})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("Dispatch transport err: %v", err)
	}
	if res == nil || !res.IsError {
		t.Fatalf("want timeout error result, got %+v", res)
	}
	text := resultErrorText(t, res)
	if !strings.Contains(text, "tool timeout") || !strings.Contains(text, "screenshot") {
		t.Fatalf("unexpected body: %s", text)
	}
	// The dispatch must come back at its deadline rather than ride the
	// hung adb for 99999 s; the bound only has to tell those apart.
	if elapsed > restartGrace {
		t.Fatalf("screenshot hung too long: %v", elapsed)
	}

	healthy, err := h.Dispatch(context.Background(), "device_state", map[string]any{"device": "iPad"})
	if err != nil || healthy == nil || healthy.IsError {
		t.Fatalf("other device blocked: %v %+v", err, healthy)
	}

	select {
	case <-adbReturned:
		// The hung adb was cancelled and reaped; the handler finishes
		// right after, well inside restartGrace.
	case <-restarted:
		t.Fatal("self-restart fired for cancellable adb screencap hang")
	case <-time.After(4 * restartGrace):
		t.Fatal("cancelled adb screencap never returned")
	}
	if exits.Load() > 0 {
		t.Fatal("self-restart fired for cancellable adb screencap hang")
	}
}

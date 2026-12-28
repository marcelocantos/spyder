// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/labtest"
	"github.com/marcelocantos/spyder/internal/pending"
)

// Exercise the real activity probe and real adb. Count the commands at
// the transport, since a second launch can reuse the first PID.
func TestIdleSubmissions_Live(t *testing.T) {
	const bundle = "com.marcelocantos.spyder.bouncingball"
	id := labtest.Reserve(t, "android")
	h, _ := newInUseHandler(t)
	a := device.NewAndroidAdapter()
	h.android = a
	writeInventory(t, strings.ReplaceAll(inUseInventory, "LABSERIAL", id))
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	var launches, stops atomic.Int32
	restore := device.SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		var stdout, stderr bytes.Buffer
		if len(args) < 3 || args[0] != "-s" || args[1] != id {
			t.Errorf("unexpected adb target")
			return nil, nil, device.ErrOutsideStage
		}
		line := strings.Join(args[2:], " ")
		if strings.HasPrefix(line, "shell am start ") || strings.HasPrefix(line, "shell monkey ") {
			launches.Add(1)
		}
		if strings.HasPrefix(line, "shell am force-stop ") {
			stops.Add(1)
		}
		cmd := exec.CommandContext(ctx, "adb", args...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout.Bytes(), stderr.Bytes(), err
	})
	defer restore()
	observe := func() device.Activity {
		act, err := a.Activity(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return act
	}
	await := func(test func(device.Activity) bool) device.Activity {
		end := time.Now().Add(10 * time.Second)
		for {
			act := observe()
			if test(act) {
				return act
			}
			if time.Now().After(end) || !pauseCtx(ctx, 250*time.Millisecond) {
				t.Fatalf("unexpected screen state: %+v", act)
			}
		}
	}
	launch := func() {
		if err := a.LaunchAppContext(ctx, id, bundle, map[string]string{"TEST": "T315"}); err != nil {
			t.Fatal(err)
		}
		await(func(act device.Activity) bool { return act.InUse() && act.InFront(bundle) })
	}
	if _, ok, err := a.ResolveExecutable(id, bundle); err != nil || !ok {
		t.Fatalf("install the BouncingBall fixture on the lab phone first: %v", err)
	}
	if !observe().ScreenOn {
		const keyWakeup = 224
		if err := a.InjectKeyEventContext(ctx, id, keyWakeup); err != nil {
			t.Fatal(err)
		}
	}
	launch()
	const keyHome = 3
	if err := a.InjectKeyEventContext(ctx, id, keyHome); err != nil {
		t.Fatal(err)
	}
	await(func(act device.Activity) bool { return act.AtHome() })
	h.launched.Note(id, bundle, ran(time.Now().Add(-time.Hour)))
	release := sync.OnceFunc(holdGate(t, h, "Lab"))
	defer release()
	done := make(chan struct{})
	go func() { defer close(done); h.stopApps(id, []string{bundle}, "idle", false) }()
	waitQueued(t, h, "android", id, 2)
	launch()
	before, err := a.AppPIDContext(ctx, id, bundle)
	if err != nil {
		t.Fatal(err)
	}
	release()
	<-done
	after, err := a.AppPIDContext(ctx, id, bundle)
	if err != nil || before != after || stops.Load() != 0 || !observe().InFront(bundle) || h.launched.tracked(id, bundle).LaunchedAt.IsZero() {
		t.Fatalf("resume: pid %d -> %d, stops %d: %v", before, after, stops.Load(), err)
	}
	t.Logf("resumed BouncingBall while idle stop queued; pid=%d, stop commands=%d", after, stops.Load())

	// BouncingBall keeps the screen on. Wait out the production interval.
	first := observe()
	if !first.InputIdleKnown {
		t.Fatalf("no input time: %+v", first)
	}
	if first.InputIdle < idleInstallAfter && !pauseCtx(ctx, idleInstallAfter-first.InputIdle+time.Second) {
		t.Fatal(ctx.Err())
	}
	first = observe()
	if !first.InFront(bundle) || !first.InUse() || !first.InputIdleKnown || first.InputIdle < idleInstallAfter {
		t.Fatalf("no initial idle evidence: %+v", first)
	}
	count := launches.Load()
	action := pending.Action{ID: "lab", Device: "Lab", Platform: "android", DeviceID: id, When: pending.WhenIdle, Script: pendingShorthand, Params: map[string]string{"launch": bundle}}
	var marks []string
	out, err := h.runAction(ctx, action, &actionRunArgs{Mark: func(step string) error {
		marks = append(marks, step)
		if step == stepLaunchPrepared {
			if !observe().InFront(bundle) {
				return device.ErrOutsideStage
			}
			return a.InjectTapContext(ctx, id, 200, 300)
		}
		return nil
	}})
	last := observe()
	t.Logf("idle %s before touch, %s after, launch commands=%d, marks=%v, result=%s", first.InputIdle, last.InputIdle, launches.Load()-count, marks, out)
	if err != nil || count != launches.Load() || !last.InputIdleKnown || last.InputIdle >= idleInstallAfter || !strings.Contains(out, "never submitted") || strings.Join(marks, ",") != "launch-prepared,launch-never-submitted" {
		t.Fatalf("idle launch after touch: %v", err)
	}
}

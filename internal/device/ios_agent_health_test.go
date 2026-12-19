// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/agent"
)

func TestDeviceKit_RestoredConsentDoesNotLaunch(t *testing.T) {
	var pid atomic.Int64
	var started atomic.Int32
	host := dkHost(t, &pid)
	host.holdRun = func(ctx context.Context, _ string, _ io.Writer) error {
		started.Add(1)
		<-ctx.Done()
		return nil
	}
	host.RestoreConsent("dut", "Timed out while enabling automation mode")
	snap, err := dkSupervisor(host).Tick("dut")
	if err != nil || snap.Condition != agent.CondConsentRequired || snap.Relaunched || snap.Ready || started.Load() != 0 {
		t.Fatalf("tick %+v started=%d err=%v", snap, started.Load(), err)
	}
	if host.ConsentMessage("dut") == "" {
		t.Fatal("consent was cleared without a verified reply")
	}
	pid.Store(42)
	host.readyProbe = func(string, int) bool { return true }
	host.hostScan = func(string) []runwdaProc {
		return []runwdaProc{{PID: 9, PPID: 1, Binary: host.DeviceKit.CLI, Bundle: DeviceKitRunnerBundle}}
	}
	host.hostAlive = func(int) bool { return true }
	snap, err = dkSupervisor(host).Tick("dut")
	if err != nil || !snap.Ready || snap.Relaunched || started.Load() != 0 || host.ConsentMessage("dut") != "" {
		t.Fatalf("verified %+v consent=%q started=%d err=%v", snap, host.ConsentMessage("dut"), started.Load(), err)
	}
}

func TestDeviceKit_UnreadableProbeDoesNotKill(t *testing.T) {
	var pid atomic.Int64
	pid.Store(42)
	host := dkHost(t, &pid)
	save := readyRetryGap
	readyRetryGap = time.Millisecond
	t.Cleanup(func() { readyRetryGap = save })
	_, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	host.holds["dut"] = &runnerHold{
		cancel: cancel, done: make(chan struct{}), pid: 42, hostPID: 7, since: time.Now(),
	}
	host.readyFault = func(string, int) error { return errors.New("dial tunnel: connection reset") }
	st, err := host.probeDeviceKit("dut", 42, true)
	if err != nil || !st.probeFailed || st.authorized || pid.Load() != 42 {
		t.Fatalf("fault %+v pid=%d err=%v", st, pid.Load(), err)
	}
	host.readyFault = nil
	host.readyProbe = func(string, int) bool { return false }
	st, err = host.probeDeviceKit("dut", 42, true)
	if err != nil || st.probeFailed || st.authorized {
		t.Fatalf("not-ready was treated as a failed probe: %+v err=%v", st, err)
	}

	var signals atomic.Int32
	pid.Store(3740)
	host = dkHost(t, &pid)
	host.readyFault = func(string, int) error { return errors.New("read: timeout") }
	host.hostScan = func(string) []runwdaProc {
		return []runwdaProc{{PID: 9, PPID: 1, Binary: host.DeviceKit.CLI, Bundle: DeviceKitRunnerBundle}}
	}
	host.hostAlive = func(int) bool { return true }
	host.hostSignal = func(int, syscall.Signal) error {
		signals.Add(1)
		return nil
	}
	snap, err := dkSupervisor(host).Tick("dut")
	if err != nil || snap.Ready || snap.Relaunched || snap.Health.Blocker != agent.BlockerProbeFailed || signals.Load() != 0 || pid.Load() != 3740 {
		t.Fatalf("orphan %+v signals=%d pid=%d err=%v", snap, signals.Load(), pid.Load(), err)
	}
}

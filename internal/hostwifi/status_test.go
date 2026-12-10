// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package hostwifi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// hangBound is how long a missing start or a child that ignores the
// deadline gets before the test reports it. It is not a window around
// the deadline: the deadline is injected and fired by the test.
const hangBound = time.Minute

func TestReadStatus_WedgedNetworksetupReturnsByDeadline(t *testing.T) {
	ports := []byte("Hardware Port: Wi-Fi\nDevice: en0\n\n")
	power := []byte("Wi-Fi Power (en0): On\n")
	network := []byte("Current Wi-Fi Network: LabNet\n")
	cases := []struct {
		name  string
		block int
		want  string
	}{
		{"list ports", 0, "networksetup -listallhardwareports:"},
		{"airport power", 1, "networksetup -getairportpower en0:"},
		{"airport network", 2, "networksetup -getairportnetwork en0:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prevCmd := networksetupCmd
			prevCtx := networksetupContext
			var mu sync.Mutex
			var live *os.Process
			t.Cleanup(func() {
				networksetupCmd = prevCmd
				networksetupContext = prevCtx
				mu.Lock()
				p := live
				mu.Unlock()
				if p != nil {
					_ = p.Kill()
				}
			})
			networksetupContext = func() (context.Context, context.CancelFunc) {
				return newDeadlineCtx()
			}

			type startedChild struct {
				dl  *deadlineCtx
				cmd *exec.Cmd
				err error
			}
			started := make(chan startedChild, 1)
			reaped := make(chan error, 1)
			var calls int
			networksetupCmd = func(ctx context.Context, args ...string) ([]byte, error) {
				n := calls
				calls++
				if n != tc.block {
					switch args[0] {
					case "-listallhardwareports":
						return ports, nil
					case "-getairportpower":
						return power, nil
					case "-getairportnetwork":
						return network, nil
					default:
						return nil, fmt.Errorf("unexpected args %q", args)
					}
				}
				dl, ok := ctx.(*deadlineCtx)
				if !ok {
					err := fmt.Errorf("deadline context did not reach the child: %T", ctx)
					started <- startedChild{err: err}
					return nil, err
				}
				// Production starter. sleep ignores its own exit; only
				// the deadline context can kill it.
				cmd := commandContext(ctx, "sleep", "99999")
				if err := cmd.Start(); err != nil {
					err = fmt.Errorf("start sleep: %w", err)
					started <- startedChild{err: err}
					return nil, err
				}
				mu.Lock()
				live = cmd.Process
				mu.Unlock()
				started <- startedChild{dl: dl, cmd: cmd}
				err := cmd.Wait()
				reaped <- err
				return nil, err
			}

			readErr := make(chan error, 1)
			go func() {
				_, err := ReadStatus()
				readErr <- err
			}()

			var child startedChild
			select {
			case child = <-started:
			case err := <-readErr:
				t.Fatalf("ReadStatus returned before the wedged child started: %v", err)
			case <-time.After(hangBound):
				t.Fatal("wedged child never started")
			}
			if child.err != nil {
				t.Fatal(child.err)
			}
			pid := child.cmd.Process.Pid
			select {
			case err := <-reaped:
				t.Fatalf("child reaped before the deadline: %v", err)
			default:
			}
			if err := syscall.Kill(pid, 0); err != nil {
				t.Fatalf("child not alive before the deadline: %v", err)
			}

			child.dl.fire()

			var waitErr error
			select {
			case waitErr = <-reaped:
			case <-time.After(hangBound):
				t.Fatal("child was not killed and reaped when the deadline fired")
			}
			state := child.cmd.ProcessState
			ws, ok := waitStatus(state)
			if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
				t.Fatalf("child exit = %v state=%v, want SIGKILL", waitErr, state)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("child pid %d still present after Wait: %v", pid, err)
			}

			var err error
			select {
			case err = <-readErr:
			case <-time.After(hangBound):
				t.Fatal("ReadStatus did not return after the child was reaped")
			}
			if err == nil || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ReadStatus err = %v, want deadline exceeded", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ReadStatus err = %q, want it to name %s", err, tc.want)
			}
		})
	}
}

// deadlineCtx is a context whose deadline the test fires. Err reports
// context.DeadlineExceeded once fired, which is what a timeout context
// reports, without waiting on the wall clock.
type deadlineCtx struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newDeadlineCtx() (*deadlineCtx, context.CancelFunc) {
	d := &deadlineCtx{Context: context.Background(), done: make(chan struct{})}
	return d, d.fire
}

func (d *deadlineCtx) fire() {
	d.once.Do(func() { close(d.done) })
}

func (d *deadlineCtx) Done() <-chan struct{} { return d.done }

func (d *deadlineCtx) Err() error {
	select {
	case <-d.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (d *deadlineCtx) Deadline() (time.Time, bool) {
	select {
	case <-d.done:
		return time.Unix(0, 1), true
	default:
		return time.Time{}, false
	}
}

func waitStatus(state *os.ProcessState) (syscall.WaitStatus, bool) {
	if state == nil {
		return 0, false
	}
	ws, ok := state.Sys().(syscall.WaitStatus)
	return ws, ok
}

func TestReadStatus_PromptNetworksetupUnchanged(t *testing.T) {
	prev := networksetupCmd
	t.Cleanup(func() { networksetupCmd = prev })

	cases := []struct {
		name    string
		power   string
		network string
		want    Status
	}{
		{
			name:    "on and associated",
			power:   "Wi-Fi Power (en0): On\n",
			network: "Current Wi-Fi Network: LabNet\n",
			want:    Status{Device: "en0", PowerOn: true, SSID: "LabNet", Connected: true},
		},
		{
			name:    "power off keeps association from counting",
			power:   "Wi-Fi Power (en0): Off\n",
			network: "Current Wi-Fi Network: LabNet\n",
			want:    Status{Device: "en0", PowerOn: false, SSID: "LabNet", Connected: false},
		},
		{
			name:    "on but not associated",
			power:   "Wi-Fi Power (en0): On\n",
			network: "You are not associated with an AirPort network.\n",
			want:    Status{Device: "en0", PowerOn: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			networksetupCmd = func(ctx context.Context, args ...string) ([]byte, error) {
				switch args[0] {
				case "-listallhardwareports":
					return []byte("Hardware Port: Ethernet\nDevice: en5\n\nHardware Port: Wi-Fi\nDevice: en0\n\n"), nil
				case "-getairportpower":
					if len(args) != 2 || args[1] != "en0" {
						return nil, fmt.Errorf("power args %q", args)
					}
					return []byte(tc.power), nil
				case "-getairportnetwork":
					if len(args) != 2 || args[1] != "en0" {
						return nil, fmt.Errorf("network args %q", args)
					}
					return []byte(tc.network), nil
				default:
					return nil, fmt.Errorf("unexpected args %q", args)
				}
			}
			st, err := ReadStatus()
			if err != nil {
				t.Fatal(err)
			}
			if st != tc.want {
				t.Fatalf("ReadStatus = %+v, want %+v", st, tc.want)
			}
		})
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package hostwifi

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// networksetupDeadline bounds one networksetup exec on the host Wi-Fi
// status path. The monitor ticks every 30s; a wedged networksetup must
// return inside that tick.
const networksetupDeadline = 5 * time.Second

// networksetupContext bounds one networksetup exec. Tests replace it
// and fire the deadline themselves, so the bound does not depend on
// the wall clock.
var networksetupContext = func() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), networksetupDeadline)
}

// commandContext starts a child under ctx. The production networksetup
// runner uses it; when ctx ends, the child is killed.
func commandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

// networksetupCmd runs one networksetup invocation. Tests replace it.
var networksetupCmd = func(ctx context.Context, args ...string) ([]byte, error) {
	return commandContext(ctx, "networksetup", args...).CombinedOutput()
}

// Status is a point-in-time read of the macOS Wi-Fi hardware port.
type Status struct {
	Device    string // e.g. en0
	PowerOn   bool
	SSID      string // empty when not associated
	Connected bool   // power on and associated with an SSID
}

// ReadStatus discovers the Wi-Fi hardware port via networksetup and reads
// its power + association state. Returns an error when no Wi-Fi port
// exists (desktop Mac without Wi-Fi, Linux CI, …).
func ReadStatus() (Status, error) {
	device, err := wifiDevice()
	if err != nil {
		return Status{}, err
	}
	st := Status{Device: device}

	out, err := runNetworksetup("-getairportpower", device)
	if err != nil {
		return st, err
	}
	st.PowerOn = strings.Contains(strings.ToLower(string(out)), "on")

	out, err = runNetworksetup("-getairportnetwork", device)
	if err != nil {
		return st, err
	}
	text := strings.TrimSpace(string(out))
	const prefix = "Current Wi-Fi Network:"
	if strings.HasPrefix(text, prefix) {
		st.SSID = strings.TrimSpace(strings.TrimPrefix(text, prefix))
		st.Connected = st.PowerOn && st.SSID != ""
	}
	return st, nil
}

// wifiDevice returns the BSD device name for the Wi-Fi hardware port.
func wifiDevice() (string, error) {
	out, err := runNetworksetup("-listallhardwareports")
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(out), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "Hardware Port:") {
			continue
		}
		name := strings.TrimSpace(strings.TrimPrefix(line, "Hardware Port:"))
		if name != "Wi-Fi" && name != "AirPort" {
			continue
		}
		for j := i + 1; j < len(lines) && j <= i+3; j++ {
			devLine := strings.TrimSpace(lines[j])
			if strings.HasPrefix(devLine, "Device:") {
				dev := strings.TrimSpace(strings.TrimPrefix(devLine, "Device:"))
				if dev != "" {
					return dev, nil
				}
			}
		}
	}
	return "", fmt.Errorf("no Wi-Fi hardware port found")
}

// runNetworksetup runs one networksetup under networksetupContext.
// The caller returns when that deadline expires even if the command
// has not exited, so a wedge cannot hold the status path. The same
// context is passed to the child, which is killed when it fires.
func runNetworksetup(args ...string) ([]byte, error) {
	ctx, cancel := networksetupContext()
	defer cancel()
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := networksetupCmd(ctx, args...)
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			if ctx.Err() != nil {
				r.err = ctx.Err()
			}
			return r.out, fmt.Errorf("networksetup %s: %w", strings.Join(args, " "), r.err)
		}
		return r.out, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("networksetup %s: %w", strings.Join(args, " "), ctx.Err())
	}
}

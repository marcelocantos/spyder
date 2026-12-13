// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
package device

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// ReverseTCP maps device localhost:port to host localhost:port over USB.
// adb reverse is idempotent for the same device/port pair.
func (a *AndroidAdapter) ReverseTCP(id string, port int) error {
	return a.ReverseTCPContext(manualRequest(), id, port)
}

// ReverseTCPContext is ReverseTCP under ctx (a launch's preparation).
func (a *AndroidAdapter) ReverseTCPContext(ctx context.Context, id string, port int) error {
	if id == "" || port <= 0 || port > 65535 {
		return fmt.Errorf("adb reverse: invalid device or port")
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return fmt.Errorf("adb not found: %w", err)
	}
	spec := fmt.Sprintf("tcp:%d", port)
	args := []string{"-s", id, "reverse"}
	if Unattended(ctx) {
		args = append(args, "--no-rebind")
	}
	out, stderr, err := mutatingAdb(ctx, "port reverse", append(args, spec, spec)...)
	if err != nil {
		return fmt.Errorf("adb reverse for %s: %w: %s", id, err, truncate(string(stderr)+string(out), 200))
	}
	return nil
}

// UnreverseTCP removes the device-side mapping when its listener stops.
func (a *AndroidAdapter) UnreverseTCP(id string, port int) error {
	if id == "" || port <= 0 || port > 65535 {
		return fmt.Errorf("adb reverse: invalid device or port")
	}
	spec := fmt.Sprintf("tcp:%d", port)
	_, stderr, err := mutatingAdb(manualRequest(), "port reverse removal", "-s", id, "reverse", "--remove", spec)
	if err != nil {
		return fmt.Errorf("adb reverse --remove for %s: %w: %s", id, err, truncate(string(stderr), 200))
	}
	return nil
}

// HasReverseTCP checks a single mapping without attempting a rebind.
// adb prefixes each pair with the transport name (often UsbFfs).
func HasReverseTCP(ctx context.Context, id string, port int) (bool, error) {
	out, stderr, err := adbProbe(ctx, "-s", id, "reverse", "--list")
	if err != nil {
		return false, fmt.Errorf("list USB reverses: %w: %s", err, truncate(string(stderr), 200))
	}
	spec := fmt.Sprintf("tcp:%d", port)
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 3 {
			return false, fmt.Errorf("invalid adb reverse list for %s", id)
		}
		if fields[1] != spec {
			continue
		}
		if fields[2] != spec {
			return false, fmt.Errorf("device port %d already mapped to another endpoint", port)
		}
		return true, nil
	}
	return false, nil
}

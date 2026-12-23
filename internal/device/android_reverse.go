// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
package device

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/marcelocantos/spyder/internal/adbserver"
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

// AcquireReverseTCP returns the teardown for this acquisition alone.
// An unsuccessful --no-rebind never grants ownership. Once the server
// or transport changes, even an identical mapping belongs to someone else.
func AcquireReverseTCP(ctx context.Context, id string, port int) (func() error, error) {
	a := NewAndroidAdapter()
	if !Unattended(ctx) {
		if err := a.ReverseTCPContext(ctx, id, port); err != nil {
			return nil, err
		}
		return func() error { return a.UnreverseTCP(id, port) }, nil
	}
	generation := ConnectionID(ctx, "android", id)
	if generation == "" {
		return nil, fmt.Errorf("cannot identify adb attachment for %s", id)
	}
	if err := a.ReverseTCPContext(ctx, id, port); err != nil {
		return nil, err
	}
	base := WithUnattended(context.Background())
	if WirelessAllowed(ctx) {
		base = AllowWireless(base)
	}
	return sync.OnceValue(func() error {
		cleanup, cancel := cleanupContext(base)
		defer cancel()
		return Mutate(cleanup, id, "reverse cleanup", func(ctx context.Context) error {
			if Operation(ctx) != "port reverse removal" {
				return ErrOutsideStage
			}
			if ConnectionID(ctx, "android", id) != generation {
				return fmt.Errorf("adb attachment changed, refusing reverse cleanup on %s", id)
			}
			return ctx.Err()
		}, func(ctx context.Context) (Staged, error) {
			if ConnectionID(ctx, "android", id) != generation {
				return Staged{}, fmt.Errorf("adb attachment changed, refusing reverse cleanup on %s", id)
			}
			mapped, err := HasReverseTCP(ctx, id, port)
			if err != nil || !mapped {
				return Staged{}, err
			}
			spec := fmt.Sprintf("tcp:%d", port)
			_, stderr, err := mutatingAdb(ctx, "port reverse removal", "-s", id, "reverse", "--remove", spec)
			if err != nil {
				return Staged{}, fmt.Errorf("remove %s: %w: %s", spec, err, truncate(string(stderr), 160))
			}
			return Staged{}, nil
		})
	}), nil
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

// reversesToHostPort parses `adb reverse --list` and returns the device
// ends (tcp:N) of the mappings whose host end is tcp:hostPort.
func reversesToHostPort(list string, hostPort int) []string {
	host := fmt.Sprintf("tcp:%d", hostPort)
	var device []string
	for line := range strings.SplitSeq(list, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[2] == host && strings.HasPrefix(fields[1], "tcp:") {
			device = append(device, fields[1])
		}
	}
	return device
}

// SweepReversesToHostPort removes, on every online Android device, each
// `adb reverse` whose host end is hostPort, and returns the removed
// device ends by serial. The daemon passes its control port: a mapping of
// it, left by an older daemon's launch_player, would let every app on
// the device reach the daemon's verbs.
func SweepReversesToHostPort(ctx context.Context, hostPort int) (map[string][]string, error) {
	if hostPort <= 0 || hostPort > 65535 {
		return nil, fmt.Errorf("adb reverse sweep: invalid port %d", hostPort)
	}
	if _, err := exec.LookPath("adb"); err != nil {
		return nil, nil
	}
	rows, err := adbserver.Census(ctx, "adb")
	if err != nil {
		return nil, err
	}
	removed := map[string][]string{}
	var errs []error
	for _, row := range rows {
		if !row.Online || ctx.Err() != nil {
			continue
		}
		out, stderr, err := adbProbe(ctx, "-s", row.Name, "reverse", "--list")
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: list reverses: %w: %s", row.Name, err, truncate(string(stderr), 160)))
			continue
		}
		for _, spec := range reversesToHostPort(string(out), hostPort) {
			if _, stderr, err := mutatingAdb(manualRequest(), "port reverse removal", "-s", row.Name, "reverse", "--remove", spec); err != nil {
				errs = append(errs, fmt.Errorf("%s: remove %s: %w: %s", row.Name, spec, err, truncate(string(stderr), 160)))
				continue
			}
			removed[row.Name] = append(removed[row.Name], spec)
		}
	}
	return removed, errors.Join(errs...)
}

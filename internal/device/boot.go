// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// BootIdentifier is an adapter that can say which boot a device is on. A
// PID names one process only within one boot: after a reboot the same
// number may belong to anything.
type BootIdentifier interface {
	BootID(ctx context.Context, id string) (string, error)
}

// ErrNoBootID says the platform has no boot id to read, as against one
// that has it and did not answer.
var ErrNoBootID = errors.New("this platform has no boot id")

// androidBootIDScript prints an id that changes on every boot.
const androidBootIDScript = "cat /proc/sys/kernel/random/boot_id"

// BootID is the kernel's boot id.
func (a *AndroidAdapter) BootID(ctx context.Context, id string) (string, error) {
	out, stderr, err := adbProbe(ctx, "-s", id, "shell", androidBootIDScript)
	if err != nil {
		return "", fmt.Errorf("boot id of %s: %w: %s", id, err, truncate(strings.TrimSpace(string(stderr)), 160))
	}
	boot := strings.TrimSpace(string(out))
	if boot == "" {
		return "", fmt.Errorf("boot id of %s: empty", id)
	}
	return boot, nil
}

// BootID is the RSD BootSessionUUID. Simulators and devices older than
// iOS 17 have none.
func (a *IOSAdapter) BootID(ctx context.Context, id string) (string, error) {
	if isSimulatorID(id) {
		return "", ErrNoBootID
	}
	if a == nil || a.goios == nil {
		return "", errors.New("boot id: no iOS connection")
	}
	boot, err := a.goios.BootSessionUUID(ctx, id)
	if err != nil {
		if _, major, verr := a.goios.SessionWithVersionContext(ctx, id); verr == nil && major > 0 && major < 17 {
			return "", ErrNoBootID
		}
		return "", err
	}
	return boot, nil
}

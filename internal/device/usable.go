// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Usable reports whether a connected device can be driven now: booted
// and not locked behind a PIN, pattern, password or passcode (🎯T314).
// The reason says what stands in the way when it is not. An error means
// the device could not be asked (gone, unauthorised, devicectl failing);
// the caller waits for it to connect again.
func Usable(ctx context.Context, platform, id string) (ok bool, reason string, err error) {
	switch platform {
	case "android":
		return androidUsable(ctx, id)
	case "ios":
		return iosUsable(ctx, id)
	default:
		return false, "", errors.New("unsupported device platform")
	}
}

// Reachable reports whether spyder may install on the device. It is
// Usable without the unlock requirement on Android: adb installs behind
// the lock screen, and a locked or sleeping phone is exactly when its
// owner is away, so a standing order must not wait for the unlock that
// would put the owner back in front of it. iOS is unchanged: devicectl
// answers for an unlocked device only.
func Reachable(ctx context.Context, platform, id string) (ok bool, reason string, err error) {
	if platform != "android" {
		return Usable(ctx, platform, id)
	}
	out, stderr, err := androidAdb(ctx, "-s", id, "shell", `echo "boot_completed=$(getprop sys.boot_completed)"`)
	if err != nil {
		return false, "", fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	return interpretAndroidReachable(string(out)), "still booting", nil
}

func interpretAndroidReachable(out string) bool {
	return strings.Contains(out, "boot_completed=1")
}

// androidUsableScript reads boot completion and the lock fields
// parseAndroidPowerLock understands, in one round trip.
const androidUsableScript = `echo "boot_completed=$(getprop sys.boot_completed)"; ` +
	`dumpsys window | grep -E "isKeyguardShowing="; ` +
	`dumpsys trust | grep "(current)"; ` +
	`dumpsys lock_settings | grep "CredentialType:"`

func androidUsable(ctx context.Context, id string) (bool, string, error) {
	out, stderr, err := androidAdb(ctx, "-s", id, "shell", androidUsableScript)
	if err != nil {
		return false, "", fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	return interpretAndroidUsable(string(out))
}

func interpretAndroidUsable(out string) (bool, string, error) {
	if !strings.Contains(out, "boot_completed=1") {
		return false, "still booting", nil
	}
	var p Power
	parseAndroidPowerLock(out, &p)
	if p.lockedSecure() {
		return false, "locked behind a PIN, pattern or password", nil
	}
	return true, "", nil
}

// iosUsable asks devicectl for the lock state. devicectl answers only
// for a paired, trusted device, so an untrusted one is not usable.
func iosUsable(ctx context.Context, id string) (bool, string, error) {
	raw, err := devicectlLockState(ctx, id)
	if err != nil {
		return false, "", err
	}
	locked, known, detail := interpretDevicectlLock(raw)
	switch {
	case !known:
		return false, "lock state unknown (" + detail + "); is the device trusted?", nil
	case locked:
		return false, "locked behind a passcode", nil
	}
	return true, "", nil
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"log/slog"

	"github.com/marcelocantos/spyder/internal/device"
)

// grantPlayerPermissions grants the Android stream player the runtime
// permissions it needs before spyder launches it, so lab runs never stop at
// a system prompt. Today that is ACCESS_LOCAL_NETWORK: on Android 17 (API
// 37) the player's pigeon LAN dial and a LAN stream relay are blocked
// without it. The player itself still asks a real user at launch
// (player/android/.../LocalNetworkAccess.java); this only pre-answers that
// prompt for devices spyder drives.
//
// Only adapters that implement device.PermissionGranter (Android) take part,
// so iOS and every test stub adapter are untouched. Best effort: a failed
// grant leaves the player on the relay path, so it is logged, never fatal.
func grantPlayerPermissions(ctx context.Context, adapter device.Adapter, id, bundleID string) {
	g, ok := adapter.(device.PermissionGranter)
	if !ok || !isSpyderPlayerTarget(bundleID, "") {
		return
	}
	perm := device.AndroidLocalNetworkPermission
	err := g.GrantPermission(ctx, id, bundleID, perm)
	switch {
	case err == nil:
		slog.Info("player: granted permission", "device", id, "bundle_id", bundleID, "permission", perm)
	case errors.Is(err, device.ErrAndroidPermissionUnknown):
		// Before Android 17 the LAN is open to any app with INTERNET.
		slog.Debug("player: permission not defined on this Android release", "device", id, "permission", perm)
	default:
		slog.Warn("player: could not grant permission; the LAN path may be blocked",
			"device", id, "bundle_id", bundleID, "permission", perm, "err", err)
	}
}

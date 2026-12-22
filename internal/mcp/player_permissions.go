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
// A debug build of any app also gets POST_NOTIFICATIONS (Android 13+), so a
// GE dev build's self-update notice never meets the system dialog in a lab
// run (ge 🎯T254).
//
// Only adapters that implement device.PermissionGranter (Android) take part,
// so iOS and every test stub adapter are untouched. Best effort: a failed
// grant leaves the player on the relay path, so it is logged, never fatal.
func grantPlayerPermissions(ctx context.Context, adapter device.Adapter, id, bundleID string) {
	g, ok := adapter.(device.PermissionGranter)
	if !ok {
		return
	}
	grantDebugBuildNotifications(ctx, adapter, g, id, bundleID)
	if !isSpyderPlayerTarget(bundleID, "") {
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

// grantDebugBuildNotifications grants POST_NOTIFICATIONS to an installed
// debug build, so its first start never stops at the Android 13+ dialog.
// Release builds are never touched: only an app the device reports as
// debuggable. Best effort, like the player's grant: a build that does not
// declare the permission, or a device older than Android 13, has nothing to
// grant and is only noted at debug level.
func grantDebugBuildNotifications(ctx context.Context, adapter device.Adapter, g device.PermissionGranter, id, bundleID string) {
	c, ok := adapter.(device.DebuggableAppChecker)
	if !ok {
		return
	}
	debuggable, err := c.IsDebuggableApp(ctx, id, bundleID)
	if err != nil {
		slog.Debug("debug build: could not tell whether the app is debuggable", "device", id, "bundle_id", bundleID, "err", err)
		return
	}
	if !debuggable {
		return
	}
	perm := device.AndroidNotificationsPermission
	err = g.GrantPermission(ctx, id, bundleID, perm)
	switch {
	case err == nil:
		slog.Info("debug build: granted permission", "device", id, "bundle_id", bundleID, "permission", perm)
	case errors.Is(err, device.ErrAndroidPermissionUnknown), errors.Is(err, device.ErrAndroidPermissionNotRequested):
		slog.Debug("debug build: nothing to grant", "device", id, "bundle_id", bundleID, "permission", perm, "err", err)
	default:
		slog.Warn("debug build: could not grant permission; its first start may stop at a dialog",
			"device", id, "bundle_id", bundleID, "permission", perm, "err", err)
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
//
// Runtime-permission grants over adb (`pm grant`), for apps spyder installs
// and launches in the lab, where no one is there to answer a system prompt.

package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// AndroidLocalNetworkPermission gates traffic to the local network from
// Android 17 (API 37): a UDP send without it fails with EPERM. It sits in the
// NEARBY_DEVICES group. Earlier releases do not define it.
const AndroidLocalNetworkPermission = "android.permission.ACCESS_LOCAL_NETWORK"

// ErrAndroidPermissionUnknown: the device's Android release does not define
// the permission, so there is nothing to grant.
var ErrAndroidPermissionUnknown = errors.New("permission not defined on this Android release")

// PermissionGranter is implemented by adapters that can grant an installed
// app a runtime permission without a prompt. Only AndroidAdapter does; an
// adapter without it (iOS, simulators, test stubs) leaves prompts to the user.
type PermissionGranter interface {
	GrantPermission(ctx context.Context, id, pkg, perm string) error
}

// GrantPermission implements PermissionGranter with `pm grant`.
func (a *AndroidAdapter) GrantPermission(ctx context.Context, id, pkg, perm string) error {
	return GrantAndroidPermission(ctx, id, pkg, perm)
}

// GrantAndroidPermission grants a runtime permission the package declares,
// as `adb shell pm grant <pkg> <perm>`. It returns ErrAndroidPermissionUnknown
// (wrapped) when the OS does not define the permission.
func GrantAndroidPermission(ctx context.Context, id, pkg, perm string) error {
	if id == "" || pkg == "" || perm == "" {
		return errors.New("device id, package and permission are required")
	}
	out, stderr, err := mutatingAdb(ctx, "permission grant", "-s", id, "shell", "pm", "grant", pkg, perm)
	combined := string(stderr) + " " + string(out)
	if isAndroidDeviceNotConnected(combined) {
		return fmt.Errorf("device not connected: %s", id)
	}
	// pm prints "Unknown permission: <perm>" (Android 14) or "Unknown
	// permission <perm>" (Android 16) and exits 255.
	if strings.Contains(combined, "Unknown permission") {
		return fmt.Errorf("pm grant %s %s: %w", pkg, perm, ErrAndroidPermissionUnknown)
	}
	// pm can exit 0 and still print an exception.
	if err != nil || strings.Contains(combined, "Exception occurred") {
		return fmt.Errorf("pm grant %s %s: %v: %s", pkg, perm, err, truncate(strings.TrimSpace(combined), 300))
	}
	return nil
}

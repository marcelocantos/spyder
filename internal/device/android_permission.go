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

// AndroidNotificationsPermission is the Android 13+ (API 33) runtime
// permission to post notifications. A debug build of the GE engine asks for it
// at its first start (to show "Updated — tap to reopen" after a self-update);
// in the lab nobody is there to answer.
const AndroidNotificationsPermission = "android.permission.POST_NOTIFICATIONS"

// ErrAndroidPermissionUnknown: the device's Android release does not define
// the permission, so there is nothing to grant.
var ErrAndroidPermissionUnknown = errors.New("permission not defined on this Android release")

// ErrAndroidPermissionNotRequested: the package does not declare the
// permission in its manifest, so it cannot be granted.
var ErrAndroidPermissionNotRequested = errors.New("package does not declare the permission")

// PermissionGranter is implemented by adapters that can grant an installed
// app a runtime permission without a prompt. Only AndroidAdapter does; an
// adapter without it (iOS, simulators, test stubs) leaves prompts to the user.
type PermissionGranter interface {
	GrantPermission(ctx context.Context, id, pkg, perm string) error
}

// DebuggableAppChecker is implemented by adapters that can tell whether an
// installed app is a debug build (FLAG_DEBUGGABLE). Only AndroidAdapter does.
type DebuggableAppChecker interface {
	IsDebuggableApp(ctx context.Context, id, pkg string) (bool, error)
}

// IsDebuggableApp implements DebuggableAppChecker.
func (a *AndroidAdapter) IsDebuggableApp(ctx context.Context, id, pkg string) (bool, error) {
	return IsAndroidAppDebuggable(ctx, id, pkg)
}

// IsAndroidAppDebuggable reports whether the installed package carries
// FLAG_DEBUGGABLE, from the flags line of `dumpsys package <pkg>`. A package
// that is not installed is not debuggable.
func IsAndroidAppDebuggable(ctx context.Context, id, pkg string) (bool, error) {
	if id == "" || !validPackageName(pkg) {
		return false, errors.New("device id and a valid package name are required")
	}
	out, stderr, err := adbProbe(ctx, "-s", id, "shell", "dumpsys", "package", pkg)
	if combined := string(stderr) + " " + string(out); isAndroidDeviceNotConnected(combined) {
		return false, fmt.Errorf("device not connected: %s", id)
	}
	if err != nil {
		return false, fmt.Errorf("dumpsys package %s: %w", pkg, err)
	}
	return androidFlagsDebuggable(string(out)), nil
}

// androidFlagsDebuggable finds DEBUGGABLE in a `flags=[ ... ]` or
// `pkgFlags=[ ... ]` line of dumpsys package output.
func androidFlagsDebuggable(dump string) bool {
	for _, line := range strings.Split(dump, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "flags=[") && !strings.HasPrefix(line, "pkgFlags=[") {
			continue
		}
		for _, f := range strings.Fields(line) {
			if f == "DEBUGGABLE" {
				return true
			}
		}
	}
	return false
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
	if err := checkPackage(pkg); err != nil {
		return err
	}
	// A permission name has a package name's shape (android.permission.CAMERA).
	if !validPackageName(perm) {
		return fmt.Errorf("invalid Android permission %q", truncate(perm, 80))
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
	if strings.Contains(combined, "has not requested permission") {
		return fmt.Errorf("pm grant %s %s: %w", pkg, perm, ErrAndroidPermissionNotRequested)
	}
	// pm can exit 0 and still print an exception.
	if err != nil || strings.Contains(combined, "Exception occurred") {
		return fmt.Errorf("pm grant %s %s: %v: %s", pkg, perm, err, truncate(strings.TrimSpace(combined), 300))
	}
	return nil
}

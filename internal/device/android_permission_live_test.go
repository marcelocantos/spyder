// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

// TestGrantAndroidPermission_Live revokes the stream player's local-network
// permission and grants it back through GrantAndroidPermission, the call
// spyder makes before it launches the player. Needs the player installed on
// SPYDER_LIVE_ANDROID_SERIAL. On Android 16 and earlier it checks the
// "not defined" result instead.
func TestGrantAndroidPermission_Live(t *testing.T) {
	serial := androidSerial(t)
	const pkg = "com.spyder.player"
	granted := func() bool {
		out, err := exec.Command("adb", "-s", serial, "shell", "dumpsys", "package", pkg).Output()
		if err != nil {
			t.Fatalf("dumpsys package: %v", err)
		}
		return strings.Contains(string(out), AndroidLocalNetworkPermission+": granted=true")
	}
	_ = exec.Command("adb", "-s", serial, "shell", "pm", "revoke", pkg, AndroidLocalNetworkPermission).Run()
	err := GrantAndroidPermission(context.Background(), serial, pkg, AndroidLocalNetworkPermission)
	if errors.Is(err, ErrAndroidPermissionUnknown) {
		t.Logf("%s does not define %s: %v", serial, AndroidLocalNetworkPermission, err)
		return
	}
	if err != nil {
		t.Fatalf("GrantAndroidPermission: %v", err)
	}
	if !granted() {
		t.Fatalf("%s not granted after GrantAndroidPermission", AndroidLocalNetworkPermission)
	}
}

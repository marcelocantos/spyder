// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// a9Unlocked is androidUsableScript's output from the lab's Galaxy Tab
// A9 (SM-X110) just after the owner entered its PIN.
const a9Unlocked = `boot_completed=1
    isKeyguardShowing=false
 User "Owner" (id=0, flags=0x4c13) (current): trustState=UNTRUSTED, trustManaged=0, deviceLocked=0, isActiveUnlockRunning=0, strongAuthRequired=0x0
    CredentialType: PIN
`

func TestAndroidUsable_Transitions(t *testing.T) {
	locked := strings.NewReplacer("isKeyguardShowing=false", "isKeyguardShowing=true", "deviceLocked=0", "deviceLocked=1").Replace(a9Unlocked)
	swipeOnly := strings.NewReplacer("isKeyguardShowing=false", "isKeyguardShowing=true", "CredentialType: PIN", "CredentialType: NONE").Replace(a9Unlocked)
	booting := strings.Replace(a9Unlocked, "boot_completed=1", "boot_completed=", 1)
	for _, tc := range []struct {
		name, out, reason string
		ok                bool
	}{
		{"unlocked", a9Unlocked, "", true},
		{"locked behind PIN", locked, "locked behind a PIN, pattern or password", false},
		{"swipe keyguard only", swipeOnly, "", true},
		{"booting", booting, "still booting", false},
	} {
		ok, reason, err := interpretAndroidUsable(tc.out)
		if err != nil || ok != tc.ok || reason != tc.reason {
			t.Errorf("%s: got (%v, %q, %v), want (%v, %q)", tc.name, ok, reason, err, tc.ok, tc.reason)
		}
	}
}

func TestAndroidUsable_AdbFailureIsAnError(t *testing.T) {
	defer SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		return nil, []byte("error: device unauthorized."), errors.New("exit status 1")
	})()
	if _, _, err := Usable(t.Context(), "android", "X"); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("err = %v, want the adb failure", err)
	}
}

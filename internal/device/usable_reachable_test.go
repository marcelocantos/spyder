// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"strings"
	"testing"
)

// A phone locked behind a PIN is an owner who is away: a standing order
// must still be able to install on it.
func TestReachableIgnoresTheLockScreenOnAndroid(t *testing.T) {
	var script string
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		script = args[len(args)-1]
		return []byte("boot_completed=1\n"), nil, nil
	})
	defer restore()
	ok, _, err := Reachable(context.Background(), "android", "SERIAL")
	if err != nil || !ok {
		t.Fatalf("Reachable = %v, %v", ok, err)
	}
	if strings.Contains(script, "keyguard") || strings.Contains(script, "lock_settings") {
		t.Fatalf("Reachable asked about the lock: %s", script)
	}
	// Usable, by contrast, says a PIN-locked phone is not usable.
	if !interpretAndroidReachable("boot_completed=1\nisKeyguardShowing=true\n") {
		t.Fatal("a locked, booted phone is not reachable")
	}
	if interpretAndroidReachable("boot_completed=\n") {
		t.Fatal("a phone that has not booted is reachable")
	}
	if usable, _, _ := interpretAndroidUsable("boot_completed=1\nisKeyguardShowing=true\nCredentialType: PIN\n"); usable {
		t.Fatal("test premise: a PIN-locked phone is not usable")
	}
}

func TestAndroidWarnApp(t *testing.T) {
	var script string
	reply := "Broadcasting: Intent { act=com.example.app.ACTION_UPDATE_IMMINENT pkg=com.example.app }\nBroadcast completed: result=0\n"
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		script = args[len(args)-1]
		return []byte(reply), nil, nil
	})
	defer restore()
	sent, out, err := AndroidWarnApp(context.Background(), "SERIAL", "com.example.app", "com.example.app.ACTION_UPDATE_IMMINENT")
	if err != nil || !sent || !strings.Contains(out, "Broadcast completed") {
		t.Fatalf("sent=%v out=%q err=%v", sent, out, err)
	}
	if !strings.Contains(script, "am broadcast -a com.example.app.ACTION_UPDATE_IMMINENT -p com.example.app") {
		t.Fatalf("script = %s", script)
	}
	reply = "NOT_RUNNING\n"
	if sent, out, _ := AndroidWarnApp(context.Background(), "SERIAL", "com.example.app", "com.example.app.X"); sent || out != "not running" {
		t.Fatalf("a stopped app was warned: sent=%v out=%q", sent, out)
	}
	if _, _, err := AndroidWarnApp(context.Background(), "SERIAL", "com.example.app", "x; reboot"); err == nil {
		t.Fatal("accepted a shell-injecting action")
	}
}

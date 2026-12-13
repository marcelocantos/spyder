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

func TestAndroidWarnIsStaged(t *testing.T) {
	var calls []string
	running := "RUNNING\n"
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if strings.Contains(strings.Join(args, " "), "pidof") {
			return []byte(running), nil, nil
		}
		return []byte("Broadcast completed: result=0\n"), nil, nil
	})
	defer restore()
	warn := func(action string) (bool, string, error) {
		var sent bool
		var out string
		err := Mutate(context.Background(), "SERIAL", "warn", nil, func(ctx context.Context) (Staged, error) {
			return StageAndroidWarn(ctx, "SERIAL", "com.example.app", action, &sent, &out)
		})
		return sent, out, err
	}
	sent, out, err := warn("com.example.app.ACTION_UPDATE_IMMINENT")
	if err != nil || !sent || !strings.Contains(out, "Broadcast completed") {
		t.Fatalf("sent=%v out=%q err=%v", sent, out, err)
	}
	if last := calls[len(calls)-1]; last != "-s SERIAL shell am broadcast -a com.example.app.ACTION_UPDATE_IMMINENT -p com.example.app" {
		t.Fatalf("the commit issued %q", last)
	}
	running, calls = "NOT_RUNNING\n", nil
	if sent, out, _ := warn("com.example.app.X"); sent || out != "not running" || len(calls) != 1 {
		t.Fatalf("a stopped app was warned: sent=%v out=%q calls=%v", sent, out, calls)
	}
	if _, _, err := warn("x; reboot"); err == nil {
		t.Fatal("accepted a shell-injecting action")
	}
}

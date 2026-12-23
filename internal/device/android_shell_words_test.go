// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// adb shell joins its arguments into one command line for the device's
// shell. A "package" such as `com.x; reboot` would run reboot. Every path
// that puts a caller's package there refuses it before adb is run, for an
// interactive caller as well as an unattended one.
func TestHostilePackageNeverReachesTheDeviceShell(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		mu.Lock()
		calls = append(calls, args)
		mu.Unlock()
		return nil, nil, nil
	})
	defer restore()

	a := NewAndroidAdapter()
	ctx := WithInteractive(context.Background())
	const id = "SERIAL1"
	for _, pkg := range []string{"com.x; reboot", "com.x && id", "$(id)", "com.x`id`", "com.x|sh", "com.x\nreboot", "-p", "com x"} {
		checks := map[string]func() error{
			"launch": func() error { return a.LaunchAppContext(ctx, id, pkg, nil) },
			"launch with env": func() error {
				return a.LaunchAppContext(ctx, id, pkg, map[string]string{"K": "v"})
			},
			"terminate": func() error { return a.TerminateAppContext(ctx, id, pkg) },
			"uninstall": func() error { return a.UninstallApp(id, pkg) },
			"pid":       func() error { _, err := a.AppPIDContext(ctx, id, pkg); return err },
			"fps":       func() error { _, err := a.MeasureFrameStats(ctx, id, pkg, time.Second); return err },
			"grant":     func() error { return GrantAndroidPermission(ctx, id, pkg, "android.permission.CAMERA") },
			"grant perm": func() error {
				return GrantAndroidPermission(ctx, id, "com.example.app", pkg)
			},
			"version":   func() error { _, err := a.AppVersion(ctx, id, pkg); return err },
			"pull file": func() error { return a.PullAppFile(id, pkg, "files/x.png", t.TempDir()+"/x.png") },
			"uid":       func() error { _, err := androidAppUID(ctx, id, pkg); return err },
			"state":     func() error { _, err := AndroidPackageState(ctx, id, pkg); return err },
			"debuggable": func() error {
				_, err := IsAndroidAppDebuggable(ctx, id, pkg)
				return err
			},
			"warn": func() error {
				var sent bool
				var out string
				_, err := StageAndroidWarn(ctx, id, pkg, "com.example.SAVE", &sent, &out)
				return err
			},
		}
		for name, call := range checks {
			if err := call(); err == nil {
				t.Errorf("%s accepted package %q", name, pkg)
			}
		}
	}
	// An env name that is not an identifier is refused the same way.
	if err := a.LaunchAppContext(ctx, id, "com.example.app", map[string]string{"K; reboot": "v"}); err == nil {
		t.Error("launch accepted an env name with a shell command in it")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, c := range calls {
		t.Errorf("adb was run: %s", strings.Join(c, " "))
	}
}

// Free text on the device's command line stays one word: a value with a
// space, a quote or a `;` is quoted, and a plain value is left alone.
func TestShellWord(t *testing.T) {
	for in, want := range map[string]string{
		"127.0.0.1:3030":   "127.0.0.1:3030",
		"60":               "60",
		"a_b-c.d/e+f=g,h@": "a_b-c.d/e+f=g,h@",
		"":                 "''",
		"two words":        "'two words'",
		"x; reboot":        "'x; reboot'",
		"$(id)":            "'$(id)'",
		"it's":             `'it'\''s'`,
		"a\nb":             "'a\nb'",
	} {
		if got := shellWord(in); got != want {
			t.Errorf("shellWord(%q) = %s, want %s", in, got, want)
		}
	}
	extras := launchExtras(map[string]string{"SPYDER_APP_CHANNEL": "10.0.0.2:4000", "NOTE": "a b; reboot"})
	joined := strings.Join(extras, " ")
	if !strings.Contains(joined, "--es NOTE 'a b; reboot'") || !strings.Contains(joined, "--es SPYDER_APP_CHANNEL 10.0.0.2:4000") {
		t.Errorf("launch extras not one word each: %s", joined)
	}
}

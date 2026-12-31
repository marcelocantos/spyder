// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanContainerRel(t *testing.T) {
	for _, bad := range []string{"", "/etc/passwd", "..", "../x", "files/../../x"} {
		if _, err := cleanContainerRel(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if got, err := cleanContainerRel("files/parity/./player_1.png"); err != nil || got != "files/parity/player_1.png" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestSpyderEnvFile(t *testing.T) {
	got := spyderEnvFile(map[string]string{
		"STREAM_ADDR":              "1.2.3.4:3030",
		"SPYDER_TOUCH_PROBE":       "1",
		"SPYDER_PARITY_SEQ":        "120",
		"SPYDER_BAD":               "a\nb",
		"SPYDER_APP_CHANNEL_TOKEN": "fake-secret",
	})
	want := "SPYDER_PARITY_SEQ=120\nSPYDER_TOUCH_PROBE=1\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if spyderEnvFile(map[string]string{"STREAM_ADDR": "x"}) != "" {
		t.Fatal("no SPYDER_ keys should give no file")
	}
}

func TestLaunchDiagnostics(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	env := map[string]string{"SPYDER_APP_CHANNEL_TOKEN": key, "OTHER": "keep"}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte(`#!/bin/sh
echo "denied $* $SIMCTL_CHILD_SPYDER_APP_CHANNEL_TOKEN" >&2
exit 1
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	defer SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		if strings.Contains(strings.Join(args, " "), "resolve-activity") {
			return []byte("com.example.app/.MainActivity"), nil, nil
		}
		return nil, []byte("denied " + strings.Join(args, " ")), errors.New("failed")
	})()
	for name, launch := range map[string]func() error{
		"core": func() error { return coreChange("S", "launch", "com.example.app", env).commit(manualRequest()) },
		"sim":  func() error { return new(SimulatorAdapter).LaunchApp("S", "com.example.app", env) },
		"adb":  func() error { return NewAndroidAdapter().LaunchApp("S", "com.example.app", env) },
	} {
		t.Run(name, func(t *testing.T) {
			err := launch()
			if err == nil || !strings.Contains(err.Error(), "denied") || !strings.Contains(err.Error(), "[redacted]") || strings.Contains(err.Error(), key) {
				t.Fatalf("launch error: %v", err)
			}
		})
	}
	for _, args := range [][]string{launchExtras(env), {"--environment-variables", `{"OTHER":"keep","SPYDER_APP_CHANNEL_TOKEN":"` + key + `"}`}, {"SIMCTL_CHILD_SPYDER_APP_CHANNEL_TOKEN=" + key, "OTHER=keep"}} {
		safe, detail := launchDiagnostics(args, "denied "+key)
		if strings.Contains(strings.Join(safe, " "), key) || !strings.Contains(strings.Join(safe, " "), "keep") || detail != "denied [redacted]" {
			t.Errorf("%v %s", safe, detail)
		}
	}
}

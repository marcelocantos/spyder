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

func TestConnectionGenerationSpansCensus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("ADB_SERVER_SOCKET", "tcp:127.0.0.1:5055")
	for _, name := range []string{"lsof", "pgrep"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho \"$TEST_SERVER\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	changed := false
	restore := SetAndroidAdbForTest(func(context.Context, ...string) ([]byte, []byte, error) {
		if changed {
			t.Setenv("TEST_SERVER", "44")
		}
		return []byte("SERIAL device transport_id:3\n"), nil, nil
	})
	defer restore()
	for _, pid := range []string{"41", "42"} {
		t.Setenv("TEST_SERVER", pid)
		if got := ConnectionID(t.Context(), "android", "SERIAL"); got != "android:"+pid+":transport_id:3" {
			t.Fatalf("attachment %q", got)
		}
		if got := transportServer(t.Context(), "ios"); got != pid {
			t.Fatalf("usbmux generation %q", got)
		}
	}
	t.Setenv("ADB_SERVER_SOCKET", "tcp:5055")
	if got := ConnectionID(t.Context(), "android", "SERIAL"); got != "android:42:transport_id:3" {
		t.Fatalf("local server socket: %q", got)
	}
	changed = true
	if got := ConnectionID(t.Context(), "android", "SERIAL"); got != "" {
		t.Fatalf("mixed generations: %q", got)
	}
}

func TestSimulatorPullUsesOnlyDataContainer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CONTAINER", dir)
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte("#!/bin/sh\n[ \"$*\" = 'simctl get_app_container sim com.example.app data' ] || exit 2\necho \"$CONTAINER\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("proof"), 0600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "out")
	if err := NewSimulatorAdapter().PullAppFile("sim", "com.example.app", "file", dest); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "proof" {
		t.Fatalf("pull %q %v", data, err)
	}
	for _, a := range [][]string{{"sim", "com.example.app"}, {"sim", "com.example.app", "app"}, {"sim", "com.example.app", "data", "extra"}, {"", "com.example.app", "data"}, {"sim", "", "data"}} {
		if _, err := runSimctl(t.Context(), append([]string{"get_app_container"}, a...)...); !errors.Is(err, ErrOutsideStage) {
			t.Fatalf("%q accepted: %v", a, err)
		}
	}
}

func TestUnmarkedCommandCannotAuthorizeItself(t *testing.T) {
	sent := 0
	restore := SetAndroidAdbForTest(func(context.Context, ...string) ([]byte, []byte, error) { sent++; return nil, nil, nil })
	defer restore()
	a := NewAndroidAdapter()
	for _, ctx := range []context.Context{t.Context(), WithInteractive(WithUnattended(t.Context())), WithUnattended(WithInteractive(t.Context()))} {
		if err := a.TerminateAppContext(ctx, "SERIAL", "com.example.app"); !errors.Is(err, ErrOutsideStage) {
			t.Fatalf("unguarded stop: %v", err)
		}
		if err := Mutate(ctx, "SERIAL", "launch", nil, func(context.Context) (Staged, error) { t.Fatal("prepared without authority"); return Staged{}, nil }); !errors.Is(err, ErrOutsideStage) {
			t.Fatalf("unguarded mutation: %v", err)
		}
	}
	if sent != 0 {
		t.Fatalf("sent %d commands", sent)
	}
	if err := a.TerminateAppContext(WithInteractive(t.Context()), "SERIAL", "com.example.app"); err != nil || sent != 1 {
		t.Fatalf("manual stop: %v, sends=%d", err, sent)
	}
}

func TestUnattendedInstallChecksPrerequisitesWithoutWriting(t *testing.T) {
	for _, missing := range []string{"verifier_verify_adb_installs", "package_verifier_user_consent", "upload_apk_enable", ""} {
		t.Run("missing-"+missing, func(t *testing.T) {
			reads, writes, guards := 0, 0, 0
			restore := SetAndroidAdbForTest(func(_ context.Context, a ...string) ([]byte, []byte, error) {
				if len(a) == 7 && strings.Join(a[2:6], " ") == "shell settings get global" {
					reads++
					if a[6] == missing {
						return []byte("null"), nil, nil
					}
					if a[6] == "package_verifier_user_consent" {
						return []byte("-1\n"), nil, nil
					}
					return []byte("0\n"), nil, nil
				}
				// The build is staged, installed from the staging file, and
				// the staging file removed again.
				switch {
				case len(a) == 5 && a[2] == "push" && a[3] == "demo.apk" && stagingAPKRE.MatchString(a[4]):
				case len(a) == 4 && a[2] == "shell" && strings.HasPrefix(a[3], "pm install -r /data/local/tmp/spyder-"):
				case len(a) == 6 && strings.Join(a[2:5], " ") == "shell rm -f" && stagingAPKRE.MatchString(a[5]):
				default:
					t.Fatalf("unexpected write %v", a)
				}
				writes++
				return []byte("Success"), nil, nil
			})
			defer restore()
			err := Mutate(WithUnattended(t.Context()), "SERIAL", "install", func(context.Context) error { guards++; return nil }, func(ctx context.Context) (Staged, error) {
				return NewAndroidAdapter().StageInstall(ctx, "SERIAL", "demo.apk")
			})
			if missing != "" {
				if err == nil || !strings.Contains(err.Error(), "do one interactive install first") || writes != 0 || guards != 0 {
					t.Fatalf("missing %q: %v writes=%d guards=%d", missing, err, writes, guards)
				}
			} else if err != nil || reads != 3 || writes != 2 || guards != 2 {
				t.Fatalf("prepared device: %v reads=%d writes=%d guards=%d", err, reads, writes, guards)
			}
		})
	}
}

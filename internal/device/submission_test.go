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
	"time"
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

// A read the unattended install needs, answered by a dying link (🎯T348):
// the refusal is typed, names what adb said, and nothing is written.
func TestUnattendedInstallUnreadableDeviceIsRetryableNotARefusal(t *testing.T) {
	for _, tc := range []struct {
		name, failing string
	}{
		{"setting-read", "shell settings get global"},
		{"restrictions-read", "shell dumpsys user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			restore := SetAndroidAdbForTest(func(_ context.Context, a ...string) ([]byte, []byte, error) {
				switch cmd := strings.Join(a[2:], " "); {
				case strings.HasPrefix(cmd, tc.failing):
					return nil, []byte("adb: device offline\n"), errors.New("exit status 1")
				case strings.HasPrefix(cmd, "shell settings get global"):
					return []byte("0\n"), nil, nil
				}
				writes++
				return []byte("Success"), nil, nil
			})
			defer restore()
			err := Mutate(WithUnattended(t.Context()), "SERIAL", "install", func(context.Context) error { return nil }, func(ctx context.Context) (Staged, error) {
				return NewAndroidAdapter().StageInstall(ctx, "SERIAL", "demo.apk")
			})
			if !errors.Is(err, ErrDeviceUnreadable) || !strings.Contains(err.Error(), "device offline") || writes != 0 {
				t.Fatalf("want ErrDeviceUnreadable naming adb's words, no writes: %v writes=%d", err, writes)
			}
		})
	}
}

// A probe that hangs is ended: the bound never extends an earlier
// deadline and never leaves a probe unbounded.
func TestBoundedProbe(t *testing.T) {
	ctx, cancel := boundedProbe(context.Background(), time.Minute)
	defer cancel()
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > time.Minute {
		t.Fatalf("no bound applied: %v %v", dl, ok)
	}
	short, cancelShort := context.WithTimeout(context.Background(), time.Second)
	defer cancelShort()
	kept, cancelKept := boundedProbe(short, time.Minute)
	defer cancelKept()
	if kept != short {
		t.Fatal("a shorter caller deadline was replaced")
	}
}

func TestUnattendedInstallChecksPrerequisitesWithoutWriting(t *testing.T) {
	// The device's ADB verification setting alone decides (🎯T333): the
	// Fold's real values on 2026-12-14 were verify=0, consent=-1,
	// upload=1, and its adb installs were silent.
	for _, tc := range []struct {
		name                    string
		verify, consent, upload string
		restrictions            string // the current user's effective list
		current                 string // "Current user:" (default 0)
		work, global            string // user 10's effective list; the device-level policy list
		wantRefusal             string
	}{
		{name: "spyder-prepared", verify: "0", consent: "-1", upload: "0"},
		{name: "fold-2026-12-14", verify: "0", consent: "-1", upload: "1"},
		{name: "verify-off-others-unset", verify: "0", consent: "null", upload: "null"},
		{name: "verify-on", verify: "1", consent: "-1", upload: "0", wantRefusal: "verifier_verify_adb_installs=1"},
		{name: "verify-unset", verify: "null", consent: "-1", upload: "0", wantRefusal: "verifier_verify_adb_installs=null"},
		{name: "verify-off-policy-forces", verify: "0", consent: "-1", upload: "0", restrictions: "ensure_verify_apps", wantRefusal: "ensure_verify_apps restriction"},
		{name: "verify-off-other-restriction", verify: "0", consent: "-1", upload: "0", restrictions: "no_sms"},
		{name: "work-profile-forces-only-itself", verify: "0", consent: "-1", upload: "0", work: "ensure_verify_apps"},
		{name: "current-user-is-forced", verify: "0", consent: "-1", upload: "0", current: "10", work: "ensure_verify_apps", wantRefusal: "ensure_verify_apps restriction"},
		{name: "device-global-policy-forces", verify: "0", consent: "-1", upload: "0", global: "ensure_verify_apps", wantRefusal: "ensure_verify_apps restriction"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, writes, guards := 0, 0, 0
			restore := SetAndroidAdbForTest(func(_ context.Context, a ...string) ([]byte, []byte, error) {
				if len(a) == 7 && strings.Join(a[2:6], " ") == "shell settings get global" {
					reads++
					switch a[6] {
					case "verifier_verify_adb_installs":
						return []byte(tc.verify + "\n"), nil, nil
					case "package_verifier_user_consent":
						return []byte(tc.consent + "\n"), nil, nil
					case "upload_apk_enable":
						return []byte(tc.upload + "\n"), nil, nil
					}
					t.Fatalf("unexpected setting read %v", a)
				}
				if strings.Join(a[2:], " ") == "shell dumpsys user" {
					reads++
					or := func(v, empty string) string {
						if v == "" {
							return empty
						}
						return v
					}
					// The shape of a Pixel Tablet's and a Galaxy S21's
					// dump on 2026-12-14, with a work profile added.
					return []byte("Current user: " + or(tc.current, "0") + "\n\nUsers:\n" +
						"  UserInfo{0:Owner:4c13} serialNo=0 isPrimary=true\n    Restrictions:\n      none\n    Device policy restrictions:\n      null\n    Effective restrictions:\n      " + or(tc.restrictions, "none") + "\n    UserProperties:\n        x=0\n" +
						"  UserInfo{10:Work profile:1030} serialNo=10\n    Device policy global restrictions:\n      ensure_verify_apps\n    Effective restrictions:\n      " + or(tc.work, "none") + "\n" +
						"Device properties:\n  Device policy global restrictions:\n    " + or(tc.global, "null") + "\n  Guest restrictions:\n    ensure_verify_apps\n"), nil, nil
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
			if tc.wantRefusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantRefusal) || writes != 0 || guards != 0 {
					t.Fatalf("want refusal naming %q: %v writes=%d guards=%d", tc.wantRefusal, err, writes, guards)
				}
			} else if err != nil || reads != 2 || writes != 2 || guards != 2 {
				t.Fatalf("silent-install device: %v reads=%d writes=%d guards=%d", err, reads, writes, guards)
			}
		})
	}
}

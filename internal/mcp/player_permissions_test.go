// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/marcelocantos/spyder/internal/device"
)

type grantCall struct{ id, pkg, perm string }

// grantingAdapter is a stub Android adapter that also implements
// device.PermissionGranter, recording each grant instead of running adb.
type grantingAdapter struct {
	*stubAdapter
	calls  []grantCall
	result error
}

func (g *grantingAdapter) GrantPermission(ctx context.Context, id, pkg, perm string) error {
	g.calls = append(g.calls, grantCall{id, pkg, perm})
	return g.result
}

// launch_app of the Android player grants ACCESS_LOCAL_NETWORK before the
// launch, so a lab run never waits on the Android 17 prompt.
func TestLaunchApp_AndroidPlayerGrantsLocalNetwork(t *testing.T) {
	var order []string
	android := &grantingAdapter{}
	android.stubAdapter = &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		order = append(order, fmt.Sprintf("launch after %d grant(s)", len(android.calls)))
		return nil
	}}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "launch_app", map[string]any{"device": "Raspberry", "bundle_id": "com.spyder.player"})
	if r.IsError {
		t.Fatalf("launch_app: %s", resultText(t, &r))
	}
	if len(android.calls) != 1 {
		t.Fatalf("grants = %v, want one", android.calls)
	}
	got := android.calls[0]
	if got.pkg != "com.spyder.player" || got.perm != device.AndroidLocalNetworkPermission {
		t.Fatalf("grant = %+v", got)
	}
	if len(order) != 1 || order[0] != "launch after 1 grant(s)" {
		t.Fatalf("launch order = %v, want the grant first", order)
	}
}

// Other apps are untouched: the grant is the player's, not every app's.
func TestLaunchApp_AndroidOtherAppNoGrant(t *testing.T) {
	android := &grantingAdapter{stubAdapter: &stubAdapter{
		launchApp: func(id, bundle string, env map[string]string) error { return nil },
	}}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "launch_app", map[string]any{"device": "Raspberry", "bundle_id": "com.squz.tiltbuggy"})
	if r.IsError {
		t.Fatalf("launch_app: %s", resultText(t, &r))
	}
	if len(android.calls) != 0 {
		t.Fatalf("grants = %v, want none", android.calls)
	}
}

// An adapter that cannot grant (iOS, where the Local Network prompt is the
// user's) launches the player without any grant attempt.
func TestLaunchApp_NonGranterAdapterLaunches(t *testing.T) {
	launched := 0
	ios := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error { launched++; return nil }}
	if _, ok := any(ios).(device.PermissionGranter); ok {
		t.Fatal("stubAdapter must not implement PermissionGranter")
	}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "launch_app", map[string]any{"device": "iPad", "bundle_id": "com.spyder.player"})
	if r.IsError || launched != 1 {
		t.Fatalf("launch_app: IsError=%v launched=%d", r.IsError, launched)
	}
}

// The real Android adapter is a PermissionGranter; the iOS one is not.
func TestPermissionGranterImplementations(t *testing.T) {
	if _, ok := any(&device.AndroidAdapter{}).(device.PermissionGranter); !ok {
		t.Fatal("AndroidAdapter must implement PermissionGranter")
	}
	if _, ok := any(&device.IOSAdapter{}).(device.PermissionGranter); ok {
		t.Fatal("IOSAdapter must not implement PermissionGranter")
	}
}

// A failed grant (or an Android release without the permission) never
// fails the launch.
func TestLaunchApp_AndroidPlayerGrantFailureNotFatal(t *testing.T) {
	for _, res := range []error{
		fmt.Errorf("pm grant: %w", device.ErrAndroidPermissionUnknown),
		fmt.Errorf("pm grant: exit status 255"),
	} {
		launched := 0
		android := &grantingAdapter{result: res, stubAdapter: &stubAdapter{
			launchApp: func(id, bundle string, env map[string]string) error { launched++; return nil },
		}}
		h := newHandlerWithStubs(t, nil, android)
		r := dispatchJSON(t, h, "launch_app", map[string]any{"device": "Raspberry", "bundle_id": "com.spyder.player"})
		if r.IsError || launched != 1 || len(android.calls) != 1 {
			t.Fatalf("grant err %v: IsError=%v launched=%d grants=%d", res, r.IsError, launched, len(android.calls))
		}
	}
}

// launch_player installs the APK, grants, then launches: the grant needs the
// package installed and must land before the player's first connect.
func TestLaunchPlayer_AndroidDeployGrantsBetweenInstallAndLaunch(t *testing.T) {
	origRev, origUnrev := reverseStreamRelay, unreverseStreamRelay
	t.Cleanup(func() { reverseStreamRelay, unreverseStreamRelay = origRev, origUnrev })
	reverseStreamRelay = func(id string, port int) error { return nil }
	unreverseStreamRelay = func(id string, port int) error { return nil }

	apk := filepath.Join(t.TempDir(), "app-debug.apk")
	if err := os.WriteFile(apk, []byte("apk"), 0o644); err != nil {
		t.Fatal(err)
	}
	var steps []string
	android := &grantingAdapter{}
	android.stubAdapter = &stubAdapter{
		installApp: func(id, path string) error { steps = append(steps, "install"); return nil },
		launchApp: func(id, bundle string, env map[string]string) error {
			steps = append(steps, fmt.Sprintf("launch(grants=%d)", len(android.calls)))
			return nil
		},
		appPID: func(id, bundle string) (int, error) { return 4242, nil },
	}
	h := newHandlerWithStubs(t, nil, android)
	h.SetDeviceRelayPort(3034, nil)
	r := dispatchJSON(t, h, "launch_player", map[string]any{
		"device": "Raspberry", "server": "tiltbuggy", "path": apk,
	})
	if r.IsError {
		t.Fatalf("launch_player: %s", resultText(t, &r))
	}
	if len(android.calls) != 1 || android.calls[0].pkg != "com.spyder.player" {
		t.Fatalf("grants = %v", android.calls)
	}
	want := []string{"install", "launch(grants=1)"}
	if fmt.Sprint(steps) != fmt.Sprint(want) {
		t.Fatalf("steps = %v, want %v", steps, want)
	}
}

// debuggableAdapter is a granting adapter that also knows which apps are
// debug builds.
type debuggableAdapter struct {
	*grantingAdapter
	debuggable map[string]bool
	err        error
}

func (d *debuggableAdapter) IsDebuggableApp(ctx context.Context, id, pkg string) (bool, error) {
	return d.debuggable[pkg], d.err
}

// A debug build gets POST_NOTIFICATIONS before it launches, so a lab run
// never meets the Android 13+ dialog; a release build is left alone.
func TestLaunchApp_AndroidDebugBuildGrantsNotifications(t *testing.T) {
	for _, c := range []struct {
		name       string
		debuggable bool
		want       int
	}{{"debug build", true, 1}, {"release build", false, 0}} {
		t.Run(c.name, func(t *testing.T) {
			var order []string
			g := &grantingAdapter{}
			android := &debuggableAdapter{grantingAdapter: g, debuggable: map[string]bool{"com.squz.tiltbuggy": c.debuggable}}
			g.stubAdapter = &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
				order = append(order, fmt.Sprintf("launch after %d grant(s)", len(g.calls)))
				return nil
			}}
			h := newHandlerWithStubs(t, nil, android)
			r := dispatchJSON(t, h, "launch_app", map[string]any{"device": "Raspberry", "bundle_id": "com.squz.tiltbuggy"})
			if r.IsError {
				t.Fatalf("launch_app: %s", resultText(t, &r))
			}
			if len(g.calls) != c.want {
				t.Fatalf("grants = %v, want %d", g.calls, c.want)
			}
			if c.want == 1 {
				if got := g.calls[0]; got.pkg != "com.squz.tiltbuggy" || got.perm != device.AndroidNotificationsPermission {
					t.Fatalf("grant = %+v", got)
				}
				if len(order) != 1 || order[0] != "launch after 1 grant(s)" {
					t.Fatalf("launch order = %v, want the grant first", order)
				}
			}
		})
	}
}

// Failures to probe or to grant never fail the launch.
func TestLaunchApp_AndroidDebugBuildNotificationGrantNotFatal(t *testing.T) {
	for _, c := range []struct {
		name   string
		probe  error
		result error
	}{
		{"probe fails", fmt.Errorf("adb: offline"), nil},
		{"pre-Android 13", nil, fmt.Errorf("pm grant: %w", device.ErrAndroidPermissionUnknown)},
		{"undeclared", nil, fmt.Errorf("pm grant: %w", device.ErrAndroidPermissionNotRequested)},
		{"pm fails", nil, fmt.Errorf("pm grant: exit status 255")},
	} {
		t.Run(c.name, func(t *testing.T) {
			launched := 0
			g := &grantingAdapter{result: c.result, stubAdapter: &stubAdapter{
				launchApp: func(id, bundle string, env map[string]string) error { launched++; return nil },
			}}
			android := &debuggableAdapter{grantingAdapter: g, debuggable: map[string]bool{"com.squz.tiltbuggy": true}, err: c.probe}
			h := newHandlerWithStubs(t, nil, android)
			r := dispatchJSON(t, h, "launch_app", map[string]any{"device": "Raspberry", "bundle_id": "com.squz.tiltbuggy"})
			if r.IsError || launched != 1 {
				t.Fatalf("IsError=%v launched=%d", r.IsError, launched)
			}
		})
	}
}

// The real Android adapter can tell debug builds; the iOS one cannot.
func TestDebuggableAppCheckerImplementations(t *testing.T) {
	if _, ok := any(&device.AndroidAdapter{}).(device.DebuggableAppChecker); !ok {
		t.Fatal("AndroidAdapter must implement DebuggableAppChecker")
	}
	if _, ok := any(&device.IOSAdapter{}).(device.DebuggableAppChecker); ok {
		t.Fatal("IOSAdapter must not implement DebuggableAppChecker")
	}
}

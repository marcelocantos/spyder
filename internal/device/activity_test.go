// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestParseAndroidActivity(t *testing.T) {
	for _, c := range []struct {
		name, out string
		inUse     bool
		idle      time.Duration
	}{
		{"awake and unlocked", "  mWakefulness=Awake\n  lastUserActivityTime=1 (90000 ms ago)\n    isKeyguardShowing=false\n", true, 90 * time.Second},
		{"screen off", "  mWakefulness=Asleep\n    isKeyguardShowing=true\n", false, 0},
		{"awake behind the lock screen", "  mWakefulness=Awake\n    isKeyguardShowing=true\n", false, 0},
		{"dozing", "  mWakefulness=Dozing\n    isKeyguardShowing=false\n", false, 0},
		{"nothing readable counts as in use", "", true, 0},
	} {
		got := parseAndroidActivity(c.out)
		if got.InUse() != c.inUse || got.InputIdle != c.idle || got.InputIdleKnown != (c.idle > 0) {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
}

// Finding 8 of the review of 3dfa55f0..71315d9e: the launcher, a named
// app (a system app such as Settings included) and "the device did not
// say" are three different answers.
func TestParseAndroidForeground(t *testing.T) {
	const launcher = "home=com.google.android.apps.nexuslauncher/.NexusLauncherActivity\n"
	for _, c := range []struct {
		name, out string
		pkg       string
		home      bool
		known     bool
	}{
		{"launcher", "  mFocusedApp=ActivityRecord{1a2b u0 com.google.android.apps.nexuslauncher/.NexusLauncherActivity t5}\n" + launcher, "", true, true},
		{"third-party app", "    mResumedActivity: ActivityRecord{9f u0 com.example.app/.MainActivity t42}\n" + launcher, "com.example.app", false, true},
		{"Settings is an app, not the home screen", "  mFocusedApp=ActivityRecord{77 u0 com.android.settings/.Settings t9}\n" + launcher, "com.android.settings", false, true},
		{"no activity line", launcher, "", false, false},
		{"empty output", "", "", false, false},
		{"launcher unresolved: its package is named, not taken for home", "  mFocusedApp=ActivityRecord{1a2b u0 com.sec.android.app.launcher/.Launcher t5}\nhome=\n", "com.sec.android.app.launcher", false, true},
	} {
		pkg, home, known := parseAndroidForeground(c.out)
		if pkg != c.pkg || home != c.home || known != c.known {
			t.Errorf("%s: pkg=%q home=%v known=%v", c.name, pkg, home, known)
		}
	}
	// What the predicates make of them.
	settings := Activity{ScreenOn: true, Unlocked: true, Foreground: "com.android.settings", ForegroundKnown: true}
	if settings.AtHome() || settings.InFront("com.example.app") || !settings.InFront("com.android.settings") {
		t.Errorf("Settings in front: %+v", settings)
	}
	unknown := Activity{ScreenOn: true, Unlocked: true}
	if unknown.AtHome() || unknown.InFront("") {
		t.Error("an unknown foreground counted as evidence")
	}
}

// Finding 12: every adb call Activity makes runs under the caller's
// context, so a hung probe ends with the poll or the daemon's shutdown.
func TestAndroidActivityProbesUnderTheCallersContext(t *testing.T) {
	type marker struct{}
	var seen []bool
	restore := SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		seen = append(seen, ctx.Value(marker{}) != nil)
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		return []byte("mWakefulness=Awake\nisKeyguardShowing=false\n"), nil, nil
	})
	defer restore()
	a := NewAndroidAdapter()
	ctx := context.WithValue(context.Background(), marker{}, true)
	if _, err := a.Activity(ctx, "SERIAL"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 {
		t.Fatalf("%d adb calls, want one combined screen, foreground and touch probe", len(seen))
	}
	for i, ok := range seen {
		if !ok {
			t.Errorf("adb call %d ran outside the caller's context", i)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.Activity(cancelled, "SERIAL"); err == nil {
		t.Error("a cancelled probe reported an activity")
	}
}

// The Fold, 2026-12-13: an install's notice put com.android.systemui in
// focus over Orthograph, and a relaunch read that as the owner being in
// another app. System UI is a transient surface, not an app.
func TestSystemUIIsATransientSurfaceNotAnApp(t *testing.T) {
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		if strings.Contains(strings.Join(args, " "), "dumpsys activity") {
			return []byte("  mFocusedApp=ActivityRecord{1 u0 com.android.systemui/.ImageWallpaper t1}\nhome=com.google.android.apps.nexuslauncher/.NexusLauncherActivity\n"), nil, nil
		}
		return []byte("mWakefulness=Awake\nisKeyguardShowing=false\n"), nil, nil
	})
	defer restore()
	act, err := NewAndroidAdapter().Activity(context.Background(), "SERIAL")
	if err != nil {
		t.Fatal(err)
	}
	if act.ForegroundKnown || !act.Transient || act.Foreground != "" || act.InFront("com.android.systemui") {
		t.Fatalf("system UI read as an app: %+v", act)
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Activity is whether a person is using a device right now (🎯T315): the
// screen state, what is in front, and how long since the last touch. It
// decides when spyder may stop an app or replace one.
type Activity struct {
	// ScreenOn is false when the screen is off or dozing.
	ScreenOn bool
	// Unlocked is false while the lock screen is up.
	Unlocked bool
	// Foreground is the package in front, system apps (Settings) included.
	// It is "" when the launcher is in front (Home) or when the device did
	// not say. Meaningful only when ForegroundKnown.
	Foreground string
	// Home is true when the launcher is in front.
	Home bool
	// ForegroundKnown is true when the device said what is in front: Home
	// or a named package. False is "unknown", never "nothing".
	ForegroundKnown bool
	// ForegroundSupported is false on a platform that can never say what
	// is in front (iOS), as opposed to one whose probe failed this time.
	ForegroundSupported bool
	// Transient is true when a system surface that sits over apps has the
	// focus (the status bar, the notification shade, an install notice:
	// com.android.systemui). It is not an app the owner went to; what is
	// beneath it is not said, so ForegroundKnown is false.
	Transient bool
	// InputIdle is the time since the last user input, when the device
	// says (InputIdleKnown).
	InputIdle      time.Duration
	InputIdleKnown bool
}

// InUse reports whether someone is at the device: screen on and unlocked.
func (a Activity) InUse() bool { return a.ScreenOn && a.Unlocked }

// AtHome reports positive evidence that the launcher is in front.
func (a Activity) AtHome() bool { return a.ForegroundKnown && a.Home }

// InFront reports positive evidence that pkg is the app in front.
func (a Activity) InFront(pkg string) bool {
	return a.ForegroundKnown && !a.Home && pkg != "" && a.Foreground == pkg
}

// ActivityProber is implemented by adapters that can say whether a
// person is using the device.
type ActivityProber interface {
	Activity(ctx context.Context, id string) (Activity, error)
}

const androidActivityScript = `dumpsys power | grep -E "mWakefulness=|lastUserActivityTime="; ` +
	`dumpsys window | grep -E "isKeyguardShowing="; true`

var userActivityAgo = regexp.MustCompile(`lastUserActivityTime=\d+ \((\d+) ms ago\)`)

// androidForegroundScript prints the focused or resumed activity and the
// launcher the device resolves the HOME intent to, in one round trip.
const androidForegroundScript = `dumpsys activity activities | grep -E "mFocusedApp=|mResumedActivity|ResumedActivity:"; ` +
	`echo "home=$(cmd package resolve-activity --brief -a android.intent.action.MAIN -c android.intent.category.HOME 2>/dev/null | tail -n 1)"; true`

// Activity reads the screen, the keyguard and the last user input in one
// round trip, then what is in front in a second. Both end with ctx. An
// unreadable foreground leaves ForegroundKnown false; the rest still
// answers, and callers treat unknown as "someone may be there".
func (a *AndroidAdapter) Activity(ctx context.Context, id string) (Activity, error) {
	out, stderr, err := androidAdb(ctx, "-s", id, "shell", androidActivityScript)
	if err != nil {
		return Activity{}, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	act := parseAndroidActivity(string(out))
	act.ForegroundSupported = true
	if fg, _, err := androidAdb(ctx, "-s", id, "shell", androidForegroundScript); err == nil {
		act.Foreground, act.Home, act.ForegroundKnown = parseAndroidForeground(string(fg))
		if act.ForegroundKnown && transientSurface[act.Foreground] {
			act.Foreground, act.ForegroundKnown, act.Transient = "", false, true
		}
	}
	return act, nil
}

// parseAndroidForeground reads androidForegroundScript's output. It says
// "home" only when the package in front is the one the HOME intent
// resolves to, names any other package (a system app such as Settings is
// an app someone is in), and is unknown when either half is missing.
func parseAndroidForeground(out string) (pkg string, home, known bool) {
	var launcher string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "home="); ok {
			launcher, _, _ = strings.Cut(rest, "/")
			continue
		}
		if pkg != "" {
			continue
		}
		if m := fgActivityRE.FindStringSubmatch(line); len(m) >= 2 {
			pkg = m[1]
		}
	}
	switch {
	case pkg == "":
		return "", false, false
	case launcher != "" && pkg == launcher:
		return "", true, true
	}
	return pkg, false, true
}

// transientSurface lists packages that take the focus over the app a
// person is in without being an app they went to: the system UI draws
// the status bar, the notification shade and the notices an install
// shows. Seen with an app beneath, the owner is still in that app.
var transientSurface = map[string]bool{
	"com.android.systemui": true,
}

// parseAndroidActivity reads androidActivityScript's output. What the
// device does not say counts as in use, so an unreadable lock state never
// frees an app to be stopped or replaced.
func parseAndroidActivity(out string) Activity {
	act := Activity{ScreenOn: true, Unlocked: true}
	sawWake := false
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "mWakefulness=") && !sawWake:
			sawWake = true
			act.ScreenOn = strings.TrimPrefix(line, "mWakefulness=") == "Awake"
		case strings.HasPrefix(line, "isKeyguardShowing="):
			act.Unlocked = strings.TrimPrefix(line, "isKeyguardShowing=") != "true"
		}
	}
	if m := userActivityAgo.FindStringSubmatch(out); m != nil {
		if ms, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			act.InputIdle, act.InputIdleKnown = time.Duration(ms)*time.Millisecond, true
		}
	}
	return act
}

// Activity reads the lock state. iOS does not say what is in front or
// when the screen was last touched, so an unlocked device counts as in use.
func (a *IOSAdapter) Activity(ctx context.Context, id string) (Activity, error) {
	raw, err := devicectlLockState(ctx, id)
	if err != nil {
		return Activity{}, err
	}
	locked, known, detail := interpretDevicectlLock(raw)
	if !known {
		return Activity{}, fmt.Errorf("lock state unknown (%s)", detail)
	}
	return Activity{ScreenOn: !locked, Unlocked: !locked}, nil
}

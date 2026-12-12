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
	// Foreground is the third-party app in front, "" for the launcher, a
	// system app or nothing. Meaningful only when ForegroundKnown.
	Foreground      string
	ForegroundKnown bool
	// InputIdle is the time since the last user input, when the device
	// says (InputIdleKnown).
	InputIdle      time.Duration
	InputIdleKnown bool
}

// InUse reports whether someone is at the device: screen on and unlocked.
func (a Activity) InUse() bool { return a.ScreenOn && a.Unlocked }

// ActivityProber is implemented by adapters that can say whether a
// person is using the device.
type ActivityProber interface {
	Activity(ctx context.Context, id string) (Activity, error)
}

const androidActivityScript = `dumpsys power | grep -E "mWakefulness=|lastUserActivityTime="; ` +
	`dumpsys window | grep -E "isKeyguardShowing="; true`

var userActivityAgo = regexp.MustCompile(`lastUserActivityTime=\d+ \((\d+) ms ago\)`)

// Activity reads the screen, the keyguard and the last user input in one
// round trip, then the foreground app. An unreadable foreground leaves
// ForegroundKnown false; the rest still answers.
func (a *AndroidAdapter) Activity(ctx context.Context, id string) (Activity, error) {
	out, stderr, err := androidAdb(ctx, "-s", id, "shell", androidActivityScript)
	if err != nil {
		return Activity{}, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	act := parseAndroidActivity(string(out))
	if pkg, err := a.ThirdPartyForeground(id); err == nil {
		act.Foreground, act.ForegroundKnown = pkg, true
	}
	return act, nil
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

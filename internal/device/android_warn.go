// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

var broadcastAction = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z0-9_]+)+$`)

// ValidBroadcastAction reports whether s is a dotted Android action name
// that is safe to pass to `am broadcast -a`.
func ValidBroadcastAction(s string) bool { return len(s) <= 200 && broadcastAction.MatchString(s) }

// StageAndroidWarn is the warning an install sends a running app before
// it replaces it (🎯T315), for Mutate: an explicit broadcast of action to
// the app's own package, so it can save its state or play a sound. The
// preparation only asks whether the app is running; an app that is not
// has nothing to warn, and the commit then sends nothing. sent and out
// say what happened once Mutate returns.
func StageAndroidWarn(ctx context.Context, id, bundleID, action string, sent *bool, out *string) (Staged, error) {
	if !validPackageName(bundleID) || !ValidBroadcastAction(action) {
		return Staged{}, fmt.Errorf("invalid bundle id %q or action %q", bundleID, action)
	}
	if err := CheckStage(ctx, "warning preparation"); err != nil {
		return Staged{}, err
	}
	raw, stderr, err := androidAdb(ctx, "-s", id, "shell", `pidof `+bundleID+` >/dev/null && echo RUNNING || echo NOT_RUNNING`)
	if err != nil {
		return Staged{}, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	if !strings.Contains(string(raw), "RUNNING") || strings.Contains(string(raw), "NOT_RUNNING") {
		*sent, *out = false, "not running"
		return Staged{}, nil
	}
	return Staged{Commit: func(ctx context.Context) error {
		raw, stderr, err := mutatingAdb(ctx, "warning broadcast", "-s", id, "shell", "am", "broadcast", "-a", action, "-p", bundleID)
		if err != nil {
			return fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
		}
		*sent, *out = true, strings.TrimSpace(string(raw))
		return nil
	}}, nil
}

func validPackageName(s string) bool {
	if s == "" || len(s) > 255 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_':
		default:
			return false
		}
	}
	return true
}

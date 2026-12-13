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

// AndroidWarnApp tells a running app that it is about to be replaced
// (🎯T315): an explicit broadcast of action to the app's own package, so
// it can save its state or play a sound before the install kills it. An
// app that is not running has nothing to warn: sent is false and nothing
// is broadcast.
func AndroidWarnApp(ctx context.Context, id, bundleID, action string) (sent bool, out string, err error) {
	if !validPackageName(bundleID) || !ValidBroadcastAction(action) {
		return false, "", fmt.Errorf("invalid bundle id %q or action %q", bundleID, action)
	}
	raw, stderr, err := androidAdb(ctx, "-s", id, "shell",
		`if pidof `+bundleID+` >/dev/null; then am broadcast -a `+action+` -p `+bundleID+`; else echo NOT_RUNNING; fi`)
	if err != nil {
		return false, "", fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	out = strings.TrimSpace(string(raw))
	if strings.Contains(out, "NOT_RUNNING") {
		return false, "not running", nil
	}
	return true, out, nil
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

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
	raw, stderr, err := adbProbe(ctx, "-s", id, "shell", androidRunningProbe(bundleID))
	if err != nil {
		return Staged{}, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	switch strings.TrimSpace(string(raw)) {
	case "RUNNING":
	case "NOT_RUNNING":
		*sent, *out = false, "not running"
		return Staged{}, nil
	default:
		return Staged{}, fmt.Errorf("cannot tell whether %s is running: %q", bundleID, truncate(string(raw), 80))
	}
	return Staged{commit: func(ctx context.Context) error {
		raw, stderr, err := mutatingAdb(ctx, "warning broadcast", "-s", id, "shell", "am", "broadcast", "-a", action, "-p", bundleID)
		if err != nil {
			return fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
		}
		*sent, *out = true, strings.TrimSpace(string(raw))
		return nil
	}}, nil
}

// checkPackage refuses a package name that is not one. adb shell joins its
// arguments into one command line for the device's shell, so a "package"
// holding a space or `;` would run as extra commands there. Every path
// that puts a package on that command line checks it first, whoever is
// calling.
func checkPackage(pkg string) error {
	if !validPackageName(pkg) {
		return fmt.Errorf("invalid Android package %q: a package is letters, digits, dots and underscores", truncate(pkg, 80))
	}
	return nil
}

// shellWord makes s one word for the device's shell: unchanged when it
// has nothing a shell acts on, single-quoted otherwise. For free text
// placed on an `adb shell` command line (an extra's value, a setting's
// value).
func shellWord(s string) string {
	if s != "" && !strings.ContainsFunc(s, func(c rune) bool {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			return false
		}
		return !strings.ContainsRune("_@%+=:,./-", c)
	}) {
		return s
	}
	return shellQuote(s)
}

// validExtraKey reports whether k can name an intent extra on a command
// line: an identifier, as environment variable names are.
func validExtraKey(k string) bool {
	if k == "" || len(k) > 128 {
		return false
	}
	for i, c := range k {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c == '.':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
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

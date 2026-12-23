// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package secretenv holds the one rule for a secret that arrives in the
// process environment: it is unset at the moment it is read.
//
// A launcher can only hand a secret to the daemon through its
// environment, and every child process the daemon starts (adb, xcrun,
// fastlane, a player, a user's `spyder run` command) inherits that
// environment unless something removes the secret first. Unsetting at
// read means no later `exec.Command` has to remember to filter it.
//
// This stops inheritance by children. It does not hide the value from a
// same-user process that reads this process's original environment block
// (on macOS, `ps eww`), which Unsetenv cannot rewrite.
package secretenv

import "os"

// Take returns the value of the environment variable key and removes it
// from the process environment, so no child process inherits it. The
// boolean reports whether the variable was set (a set-but-empty variable
// is removed too).
func Take(key string) (string, bool) {
	v, ok := os.LookupEnv(key)
	if ok {
		_ = os.Unsetenv(key)
	}
	return v, ok
}

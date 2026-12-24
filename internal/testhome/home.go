// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package testhome isolates both roots used by Spyder tests.
package testhome

import (
	"os"
	"testing"

	"github.com/marcelocantos/spyder/internal/paths"
)

// Set uses the fixture home's default .spyder directory even when the
// caller exports a data directory.
func Set(t testing.TB, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv(paths.DataDirEnv, "")
}

// Data uses an explicit fixture directory and a separate temporary home.
func Data(t testing.TB, dir string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(paths.DataDirEnv, dir)
}

// Run catches indirect writes (for example, devices records USB speeds)
// even when a test does not explicitly construct a state path.
func Run(run func() int) int {
	home, err := os.MkdirTemp("", "spyder-test-home-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(home)
	if err := os.Setenv("HOME", home); err != nil {
		panic(err)
	}
	if err := os.Unsetenv(paths.DataDirEnv); err != nil {
		panic(err)
	}
	return run()
}

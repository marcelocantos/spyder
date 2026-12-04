// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package adbstub keeps hermetic tests away from the real adb.
//
// Handlers and daemons under test list Android devices on their own:
// the battery sampler, the LAN probe and `devices` all run `adb devices
// -l`. Against the real adb that reaches the lab's phones, and with HOME
// pointed at a test's temporary directory adb aborts when it cannot use
// $HOME/.android, and macOS shows the owner an "adb quit unexpectedly"
// dialog for each abort.
package adbstub

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Script is an adb that sees no devices and fails every other command.
const Script = `#!/bin/sh
case "$1" in
  devices) echo "List of devices attached"; echo ;;
  start-server|kill-server|reconnect) ;;
  *) exit 1 ;;
esac
`

// LiveRequested reports whether a live test tier is enabled: any
// SPYDER_LIVE_* variable, or a SPYDER_*_LIVE* switch. Live tiers need
// the real adb.
func LiveRequested() bool {
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "SPYDER_LIVE_") ||
			(strings.HasPrefix(name, "SPYDER_") && strings.Contains(name, "_LIVE")) {
			return true
		}
	}
	return false
}

// Install writes the stub to a new directory and puts it first on PATH
// for the rest of the process. It returns a function that removes the
// directory. Call it from TestMain; a test needing it alone can use
// t.Setenv with Dir instead.
func Install() (cleanup func(), err error) {
	dir, err := Dir()
	if err != nil {
		return nil, err
	}
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return func() { _ = os.RemoveAll(dir) }, nil
}

// Dir writes the stub adb into a new temporary directory and returns it.
func Dir() (string, error) {
	dir, err := os.MkdirTemp("", "spyder-adbstub-")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(Script), 0o755); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("write stub adb: %w", err)
	}
	return dir, nil
}

// RunTests is a TestMain body: it installs the stub unless a live tier
// is enabled, runs the tests and returns their exit code.
func RunTests(run func() int) int {
	if LiveRequested() {
		return run()
	}
	cleanup, err := Install()
	if err != nil {
		fmt.Fprintln(os.Stderr, "adbstub:", err)
		return 1
	}
	defer cleanup()
	return run()
}

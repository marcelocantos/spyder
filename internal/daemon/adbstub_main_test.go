// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"os"
	"testing"

	"github.com/marcelocantos/spyder/internal/adbstub"
	"github.com/marcelocantos/spyder/internal/testhome"
	"github.com/marcelocantos/spyder/internal/usbmuxstub"
)

// TestMain keeps this package's tests off the real adb and the real
// usbmuxd unless a live tier is enabled (see packages adbstub and
// usbmuxstub).
func TestMain(m *testing.M) {
	run := m.Run
	// The memguard child writes evidence into its parent test’s temp directory.
	if !adbstub.LiveRequested() && os.Getenv(memguardChildEnv) != "1" {
		run = func() int { return testhome.Run(m.Run) }
	}
	os.Exit(adbstub.RunTests(func() int { return usbmuxstub.RunTests(run) }))
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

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
	// The verb tests in this package are about what verbs do, not who may
	// call them, and they call Dispatch with no credential. The owner-gate
	// tests turn the gate back on (gateOn).
	os.Setenv(OwnerGateEnv, "off")
	run := m.Run
	if !adbstub.LiveRequested() {
		run = func() int { return testhome.Run(m.Run) }
	}
	os.Exit(adbstub.RunTests(func() int { return usbmuxstub.RunTests(run) }))
}

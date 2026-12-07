// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"testing"

	"github.com/marcelocantos/spyder/internal/adbstub"
	"github.com/marcelocantos/spyder/internal/usbmuxstub"
)

// TestMain keeps this package's tests off the real adb and the real
// usbmuxd unless a live tier is enabled (see packages adbstub and
// usbmuxstub), and removes the spyder binary the CLI tests share.
func TestMain(m *testing.M) {
	code := adbstub.RunTests(func() int { return usbmuxstub.RunTests(m.Run) })
	removeSharedSpyder()
	os.Exit(code)
}

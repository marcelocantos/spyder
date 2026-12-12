// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package simemu

import (
	"os"
	"testing"

	"github.com/marcelocantos/spyder/internal/adbstub"
	"github.com/marcelocantos/spyder/internal/usbmuxstub"
)

// TestMain keeps this package's tests off the real adb and the real
// usbmuxd unless a live tier is enabled (see packages adbstub and
// usbmuxstub). Its tests point HOME at temporary directories, and the
// real adb aborts when HOME has no usable .android directory.
func TestMain(m *testing.M) {
	os.Exit(adbstub.RunTests(func() int { return usbmuxstub.RunTests(m.Run) }))
}

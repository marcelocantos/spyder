// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"testing"

	"github.com/marcelocantos/spyder/internal/usbmuxstub"
)

// TestHermeticRunNeverReachesRealUsbmuxd fails when this package's tests
// could dial the real usbmuxd (🎯T288): go-ios must resolve its socket to
// the stub and a device listing must land there and find nothing. Live
// tiers skip the check.
func TestHermeticRunNeverReachesRealUsbmuxd(t *testing.T) {
	if err := usbmuxstub.Verify(); err != nil {
		t.Fatal(err)
	}
}

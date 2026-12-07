// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"testing"

	"github.com/marcelocantos/spyder/internal/adbstub"
)

// TestMain keeps this package's tests off the real adb unless a live
// tier is enabled (see package adbstub).
func TestMain(m *testing.M) {
	code := adbstub.RunTests(m.Run)
	removeSharedSpyder()
	os.Exit(code)
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"os"
	"testing"

	"github.com/marcelocantos/spyder/internal/adbstub"
)

// TestMain keeps this package's tests off the real adb unless a live
// tier is enabled (see package adbstub).
func TestMain(m *testing.M) { os.Exit(adbstub.RunTests(m.Run)) }

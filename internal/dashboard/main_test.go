// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"os"
	"testing"

	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
)

// These tests mount the REST handler with no credential middleware and
// start verify runs to give the dashboard something to show. The owner
// gate is proven through the daemon's real handler in internal/daemon.
func TestMain(m *testing.M) {
	os.Setenv(spydermcp.OwnerGateEnv, "off")
	os.Exit(m.Run())
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package rest_test

import (
	"os"
	"testing"

	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/testhome"
)

// TestMain turns the owner gate off: the tests in this package are about
// what the REST routes do, not who may call them, and they send no
// credential. TestOwnerGate_RESTRoutes turns it back on.
func TestMain(m *testing.M) {
	os.Setenv(spydermcp.OwnerGateEnv, "off")
	os.Exit(testhome.Run(m.Run))
}

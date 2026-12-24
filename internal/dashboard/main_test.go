// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package dashboard_test

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"

	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/testhome"
)

// These tests mount the REST handler with no credential middleware and
// start verify runs to give the dashboard something to show. The owner
// gate is proven through the daemon's real handler in internal/daemon.
// redeemAs answers the page's one-time code with a session, as the daemon
// does. Here the code is the session, so a test names both at once.
func redeemAs(mux *http.ServeMux) {
	mux.HandleFunc("/auth/redeem", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Ticket string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		_ = json.NewEncoder(w).Encode(map[string]string{"session": in.Ticket})
	})
}

func TestMain(m *testing.M) {
	os.Setenv(spydermcp.OwnerGateEnv, "off")
	os.Exit(testhome.Run(m.Run))
}

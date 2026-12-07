// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package hostguard

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGuard(t *testing.T) {
	g := New(Config{BindAddr: "lab-mac.example:3030", Hostname: "Marcelos-MBP", Extra: []string{"mac.tail1234.ts.net"}})
	served := false
	h := g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served = true }))

	cases := []struct {
		name, host, origin string
		want               int
	}{
		// Names of this machine, as devices, the CLI and the dashboard use them.
		{"loopback IP", "127.0.0.1:3030", "", http.StatusOK},
		{"IPv6 loopback", "[::1]:3030", "", http.StatusOK},
		{"localhost", "localhost:3030", "", http.StatusOK},
		{"localhost no port", "localhost", "", http.StatusOK},
		{"sub.localhost", "spyder.localhost:3030", "", http.StatusOK},
		{"LAN IP (device over Wi-Fi)", "192.168.1.20:3030", "", http.StatusOK},
		{"usbmux forward", "127.0.0.1:3039", "", http.StatusOK},
		{"hostname", "marcelos-mbp:3030", "", http.StatusOK},
		{"hostname.local", "Marcelos-MBP.local:3030", "", http.StatusOK},
		{"bind host", "lab-mac.example:3030", "", http.StatusOK},
		{"extra", "mac.tail1234.ts.net:3030", "", http.StatusOK},
		{"dashboard same origin", "localhost:3030", "http://localhost:3030", http.StatusOK},
		{"browser player on LAN", "192.168.1.20:3030", "http://192.168.1.20:3030", http.StatusOK},

		// DNS rebinding: the attacker's name in Host.
		{"rebinding", "attacker.example:3030", "", http.StatusForbidden},
		{"rebinding same-origin", "attacker.example:3030", "http://attacker.example:3030", http.StatusForbidden},
		{"lookalike localhost", "localhost.attacker.example:3030", "", http.StatusForbidden},
		// A page elsewhere posting to the loopback address.
		{"foreign origin", "127.0.0.1:3030", "https://attacker.example", http.StatusForbidden},
		{"other local port", "127.0.0.1:3030", "http://127.0.0.1:8080", http.StatusForbidden},
		{"null origin", "127.0.0.1:3030", "null", http.StatusForbidden},
		{"file origin", "localhost:3030", "file://", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			served = false
			req := httptest.NewRequest(http.MethodPost, "/api/v1/pair_player", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want || served != (tc.want == http.StatusOK) {
				t.Fatalf("Host %q Origin %q: status %d served %v, want %d", tc.host, tc.origin, rec.Code, served, tc.want)
			}
		})
	}
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv(AllowedHostsEnv, " a.example , ,b.example")
	cfg := ConfigFromEnv(":3030")
	if len(cfg.Extra) != 2 || cfg.Extra[0] != "a.example" || cfg.Extra[1] != "b.example" {
		t.Fatalf("Extra = %q", cfg.Extra)
	}
	g := New(cfg)
	if !g.HostAllowed("B.example:3030") || g.HostAllowed("c.example:3030") {
		t.Fatal("extra hosts not honoured")
	}
}

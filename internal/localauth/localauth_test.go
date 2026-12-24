// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package localauth

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureCreatesAndKeepsAPrivateCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "local-auth")
	cred, err := Ensure(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
	if len(cred) != 2*credentialBytes {
		t.Fatalf("credential %q", cred)
	}
	again, err := Ensure(path)
	if err != nil || again != cred {
		t.Fatalf("second Ensure gave %q, %v; want the same credential", again, err)
	}
	if got, err := Read(path); err != nil || got != cred {
		t.Fatalf("Read = %q, %v", got, err)
	}

	// A credential others could read is replaced, and Read refuses it.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(path); err == nil {
		t.Fatal("Read accepted a world-readable credential")
	}
	fresh, err := Ensure(path)
	if err != nil || fresh == cred {
		t.Fatalf("Ensure over a world-readable file gave %q, %v; want a new credential", fresh, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode after replace %v", fi.Mode().Perm())
	}
}

func TestMiddlewareTrustsOnlyTheCredential(t *testing.T) {
	const cred = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name, daemonCred, header string
		want                     bool
	}{
		{"right credential", cred, cred, true},
		{"no header", cred, "", false},
		{"wrong credential", cred, cred[:len(cred)-1] + "0", false},
		{"daemon has none", "", "", false},
		{"daemon has none, header sent", "", "anything", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var trusted bool
			var leaked string
			h := Middleware(tc.daemonCred, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				trusted = Trusted(r.Context())
				leaked = r.Header.Get(Header)
			}))
			req := httptest.NewRequest(http.MethodPost, "/api/v1/pair_player", nil)
			if tc.header != "" {
				req.Header.Set(Header, tc.header)
			}
			h.ServeHTTP(httptest.NewRecorder(), req)
			if trusted != tc.want {
				t.Fatalf("trusted = %v, want %v", trusted, tc.want)
			}
			if leaked != "" {
				t.Fatal("the credential header reached the handler")
			}
		})
	}
}

func TestMiddlewareTrustsTheCredentialInAWebSocketSubprotocol(t *testing.T) {
	const cred = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name, header string
		want         bool
		wantProto    string
	}{
		{"right credential", "spyder.v1, " + SubprotocolPrefix + cred, true, "spyder.v1"},
		{"credential alone", SubprotocolPrefix + cred, true, ""},
		{"wrong credential", "spyder.v1, " + SubprotocolPrefix + "nope", false, "spyder.v1"},
		{"no credential", "spyder.v1", false, "spyder.v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var trusted bool
			var proto string
			h := Middleware(cred, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				trusted = Trusted(r.Context())
				proto = r.Header.Get("Sec-WebSocket-Protocol")
			}))
			req := httptest.NewRequest(http.MethodGet, "/ws/verify", nil)
			req.Header.Set("Sec-WebSocket-Protocol", tc.header)
			h.ServeHTTP(httptest.NewRecorder(), req)
			if trusted != tc.want {
				t.Fatalf("trusted = %v, want %v", trusted, tc.want)
			}
			if proto != tc.wantProto {
				t.Fatalf("handler saw subprotocols %q, want %q (the credential must not reach it)", proto, tc.wantProto)
			}
		})
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/pigeon"
	"github.com/marcelocantos/spyder/internal/pigeonback/pigeontest"
)

// relayRefusal is what a token-gated relay's refusal looks like in
// Status.LastError and in a pairing error: pigeon's register error ends in
// the relay's "unauthorized" close reason. The tests assert it, so a
// refusal is told apart from a dial failure or a timeout.
const relayRefusal = "unauthorized"

// A relay that restricts registration (the public relay once it has a
// token) refuses a backend that sends none or the wrong one, and admits one
// that sends the token. The token here is a throwaway for a loopback relay.
func TestBackendRegistersWithRelayToken(t *testing.T) {
	const relayToken = "loopback-test-token-not-a-secret"
	relayURL, clientTLS := pigeontest.StartRelayAuth(t, pigeon.BearerTokenAuth(relayToken))

	run := func(t *testing.T, token string) *Backend {
		t.Helper()
		sr, _ := startStreamRelay(t)
		b, err := New(Config{StreamRelay: sr, StateDir: t.TempDir(), RelayURL: relayURL, TLS: clientTLS, Token: token})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { b.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
		return b
	}

	t.Run("with the token", func(t *testing.T) {
		b := run(t, relayToken)
		waitFor(t, 10*time.Second, "backend registered", func() bool { return b.Status().Registered })
		if !b.Status().TokenConfigured {
			t.Error("Status does not say a token is configured")
		}
	})

	for name, token := range map[string]string{
		"without the token":  "",
		"with a wrong token": relayToken + "-wrong",
	} {
		t.Run(name, func(t *testing.T) {
			b := run(t, token)
			// Refused: it stays unregistered, says the relay refused it, and
			// keeps retrying.
			waitFor(t, 10*time.Second, "refusal reported", func() bool {
				s := b.Status()
				return !s.Registered && strings.Contains(s.LastError, relayRefusal)
			})
			time.Sleep(time.Second)
			s := b.Status()
			if s.Registered {
				t.Fatal("registered with a relay that requires a different token")
			}
			if s.TokenConfigured != (token != "") {
				t.Errorf("Status.TokenConfigured = %v with token %q", s.TokenConfigured, token)
			}
		})
	}
}

// Pairing registers with the relay too, and a relay that requires a token
// refuses a pairing that does not send it. Only the backend's first
// registration was covered before; a pairing is a second, separate
// registration (🎯T93.2).
func TestPairingThroughATokenGatedRelay(t *testing.T) {
	const relayToken = "loopback-test-token-not-a-secret"
	relayURL, clientTLS := pigeontest.StartRelayAuth(t, pigeon.BearerTokenAuth(relayToken))

	t.Run("right token pairs", func(t *testing.T) {
		sr, wsBase := startStreamRelay(t)
		h := &harness{relayURL: relayURL, tls: clientTLS, sr: sr, wsBase: wsBase, stateDir: t.TempDir(), relayToken: relayToken}
		h.start(t)
		if _, st := h.pair(t, true); st.State != PairPaired {
			t.Fatalf("pairing ended %+v", st)
		}
	})

	for name, token := range map[string]string{
		"no token refused":    "",
		"wrong token refused": relayToken + "-wrong",
	} {
		t.Run(name, func(t *testing.T) {
			sr, _ := startStreamRelay(t)
			b, err := New(Config{StreamRelay: sr, StateDir: t.TempDir(), RelayURL: relayURL, TLS: clientTLS, Token: token})
			if err != nil {
				t.Fatal(err)
			}
			// BeginPairing retries a failed registration until its context
			// ends, so the refusal is what it returns then.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err = b.BeginPairing(ctx, BeginPairingArgs{})
			if err == nil {
				t.Fatal("a pairing began on a relay that requires a different token")
			}
			if !strings.Contains(err.Error(), relayRefusal) {
				t.Errorf("pairing failed for another reason than the relay's refusal: %v", err)
			}
		})
	}
}

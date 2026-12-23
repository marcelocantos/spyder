// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"context"
	"testing"
	"time"

	"github.com/marcelocantos/pigeon"
	"github.com/marcelocantos/spyder/internal/pigeonback/pigeontest"
)

// A relay that restricts registration (the public relay once it has a
// token) refuses a backend that sends none, and admits one that sends the
// token. The token here is a throwaway for a loopback relay.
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
	})

	t.Run("without the token", func(t *testing.T) {
		b := run(t, "")
		// Refused: it stays unregistered and says why, and keeps retrying.
		waitFor(t, 10*time.Second, "refusal reported", func() bool {
			s := b.Status()
			return !s.Registered && s.LastError != ""
		})
		time.Sleep(time.Second)
		if b.Status().Registered {
			t.Fatal("registered with a relay that requires a token, without one")
		}
	})
}

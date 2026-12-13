// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package goios

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/danielpaulus/go-ios/ios/tunnel"
)

// TestIdentityMismatch_Live resolves device A with the tunnel registry's
// answer for A replaced by its answer for device B, against two real
// devices and the real tunnel daemon. B's RSD service answers with B's
// UDID, and the resolve must refuse it; resolving each device normally
// must still work. It only reads: a tunnel lookup and an RSD handshake.
// SPYDER_LIVE_IDENTITY_UDIDS="A,B" (two iOS 17+ devices, tunnel up).
func TestIdentityMismatch_Live(t *testing.T) {
	pair := strings.Split(os.Getenv("SPYDER_LIVE_IDENTITY_UDIDS"), ",")
	if len(pair) != 2 {
		t.Skip("set SPYDER_LIVE_IDENTITY_UDIDS=A,B to run against two real iOS devices")
	}
	a, b := strings.TrimSpace(pair[0]), strings.TrimSpace(pair[1])
	for _, udid := range []string{a, b} {
		r := New("", 0)
		if _, _, err := r.SessionWithVersion(udid); err != nil {
			t.Fatalf("resolving %s normally: %v", udid, err)
		}
		t.Logf("resolved %s normally: its RSD service named it", udid)
	}
	r := New("", 0)
	real := r.tunnelInfoFn
	r.tunnelInfoFn = func(udid string) (tunnel.Tunnel, error) {
		if udid == a {
			return real(b) // the registry hands out the other device's tunnel
		}
		return real(udid)
	}
	_, _, err := r.SessionWithVersion(a)
	if !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("resolving %s through %s's tunnel: %v, want ErrIdentityMismatch", a, b, err)
	}
	t.Logf("refused: %v", err)
	r.mu.Lock()
	_, cached := r.cache[a]
	r.mu.Unlock()
	if cached {
		t.Fatal("the other device was cached under the requested UDID")
	}
}

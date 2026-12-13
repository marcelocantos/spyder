// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package goios

import (
	"context"
	"github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/installationproxy"
	"github.com/marcelocantos/spyder/internal/labtest"
	"testing"
	"time"
)

// Stalls are injected at the resolver boundary. Both devices first
// identify themselves over USB. The peer performs a fresh RSD handshake
// and service open while the other device's providers are still stuck.
func TestProviderIsolation_Live(t *testing.T) {
	stuck, healthy := labtest.Reserve(t, "ios"), labtest.Reserve(t, "ios-peer")
	if sameUDID(stuck, healthy) {
		t.Fatal("need distinct fixtures")
	}
	r := New("", 0)
	for _, id := range []string{stuck, healthy} {
		dev, major, err := r.SessionWithVersion(id)
		if err != nil || !sameUDID(dev.Properties.SerialNumber, id) {
			t.Fatalf("baseline for %s: %v", id, err)
		}
		t.Logf("baseline %s iOS %d", id, major)
		r.InvalidateSession(id)
	}
	stallDevice(t, r, stuck)
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := NewServicePool(r, func(dev ios.DeviceEntry) (*installationproxy.Connection, error) {
		if !sameUDID(dev.Properties.SerialNumber, healthy) {
			t.Errorf("wrong device %s", dev.Properties.SerialNumber)
		}
		return installationproxy.New(dev)
	}, func(c *installationproxy.Connection) error { c.Close(); return nil }, time.Minute)
	defer pool.Close()
	lease, err := pool.OpenLease(ctx, ctx, healthy)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	pressure := SetupPressures()
	t.Logf("opened installationproxy for %s in %s under pressure %+v", healthy, time.Since(start), pressure)
	if len(pressure) != 2 || pressure[0].Device != stuck || pressure[1].Device != stuck {
		t.Fatal("stall ended before peer connected")
	}
}

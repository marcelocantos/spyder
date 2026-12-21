// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// A verified Wi-Fi attachment ends the wait of a pending action or a
// standing order without USB (🎯T322).
func TestWaitReachableReturnsForVerifiedWiFi(t *testing.T) {
	dir := t.TempDir()
	// adb wait-for-device never returns: no USB.
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte("#!/bin/sh\nsleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func(f func(context.Context, string) bool, d time.Duration) { wirelessAttached, wirelessPoll = f, d }(wirelessAttached, wirelessPoll)
	var attached atomic.Bool
	wirelessAttached = func(context.Context, string) bool { return attached.Load() }
	wirelessPoll = 5 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- WaitReachable(t.Context(), "android", "PHONE") }()
	select {
	case err := <-done:
		t.Fatalf("returned before any attachment: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	attached.Store(true)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("verified Wi-Fi attachment did not end the wait")
	}
}

func TestPairingAppearanceRefreshesWaitingOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	first := make(chan struct{})
	usb := func(ctx context.Context, _, _ string) error { <-ctx.Done(); return ctx.Err() }
	probe := func(_ context.Context, id string, refresh bool) (bool, error) {
		if !refresh {
			close(first)
		}
		return refresh && id == "ipad", nil
	}
	watch := func(ctx context.Context, ch chan<- struct{}) {
		select {
		case <-first:
			ch <- struct{}{}
		case <-ctx.Done():
		}
	}
	if err := waitIOSRoute(ctx, "ipad", usb, probe, watch); err != nil {
		t.Fatal(err)
	}
}

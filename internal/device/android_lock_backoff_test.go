// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
)

// A pending action that waits for a phone to be unlocked polls every few
// seconds. Over Wi-Fi each poll is three dumpsys calls and a radio wake-up
// on a phone that is asleep in its owner's pocket, around the clock: the
// Fold took about a thousand an hour. A locked phone is asked about once
// in a while, and at once when it reconnects (a new transport) or when a
// person asks.
func TestWirelessAndroidLockProbeBacksOff(t *testing.T) {
	const id = "PHONE"
	locked := strings.NewReplacer("isKeyguardShowing=false", "isKeyguardShowing=true", "deviceLocked=0", "deviceLocked=1").Replace(a9Unlocked)
	out, calls := locked, 0
	defer SetAndroidAdbForTest(func(context.Context, ...string) ([]byte, []byte, error) {
		calls++
		return []byte(out), nil, nil
	})()
	transport, wireless := "7", true
	old := unattendedRoute
	unattendedRoute = func(_ context.Context, id string) adbserver.Route {
		return adbserver.Route{Selector: []string{"-s", id}, Wireless: wireless, Attached: true, Transport: transport}
	}
	defer func() { unattendedRoute = old; androidLocks.Delete(id) }()
	androidLocks.Delete(id)
	ctx := AllowWireless(WithUnattended(t.Context()))

	ok, reason, err := Usable(ctx, "android", id)
	if ok || err != nil || !strings.Contains(reason, "locked") || calls != 1 {
		t.Fatalf("first probe: %v %q %v after %d calls", ok, reason, err, calls)
	}
	for range 100 { // a pending action's readiness poll, every 3 s
		if ok, got, err := Usable(ctx, "android", id); ok || err != nil || got != reason {
			t.Fatalf("a cached verdict changed: %v %q %v", ok, got, err)
		}
	}
	if calls != 1 {
		t.Fatalf("a locked phone on Wi-Fi was asked %d times in a burst of polls", calls)
	}
	if ok, _, err := Usable(t.Context(), "android", id); ok || err != nil || calls != 2 {
		t.Fatalf("a manual request was answered from the cache: %v %v after %d calls", ok, err, calls)
	}

	// The phone reconnected: a person may be right there.
	transport = "8"
	if _, _, err := Usable(ctx, "android", id); err != nil || calls != 3 {
		t.Fatalf("a new transport did not prompt a fresh check (%d calls): %v", calls, err)
	}

	// Unlocking is seen when the wait ends, and a positive answer is never kept.
	out = a9Unlocked
	p, _ := androidLocks.Load(id)
	pp := p.(*networkLockProbe)
	pp.Lock()
	pp.next = time.Now().Add(-time.Second)
	pp.Unlock()
	if ok, _, err := Usable(ctx, "android", id); !ok || err != nil {
		t.Fatalf("unlocked phone: %v %v", ok, err)
	}
	if ok, _, _ := Usable(ctx, "android", id); !ok || calls != 5 {
		t.Fatalf("a positive answer was cached (%d calls)", calls)
	}

	// A phone on USB costs no radio: always asked.
	wireless, out = false, locked
	before := calls
	for range 3 {
		Usable(ctx, "android", id)
	}
	if calls != before+3 {
		t.Fatalf("USB was backed off: %d calls for 3 polls", calls-before)
	}
}

// A probe that fails is not a reason to stop asking for ten minutes on a
// phone: unlike an iPad, it was reached by a transport adb itself reports.
func TestWirelessAndroidLockProbeRetriesAFailureSoon(t *testing.T) {
	const id = "PHONE"
	calls := 0
	defer SetAndroidAdbForTest(func(context.Context, ...string) ([]byte, []byte, error) {
		calls++
		return nil, []byte("error: closed"), context.DeadlineExceeded
	})()
	old := unattendedRoute
	unattendedRoute = func(_ context.Context, id string) adbserver.Route {
		return adbserver.Route{Selector: []string{"-s", id}, Wireless: true, Attached: true, Transport: "7"}
	}
	defer func() { unattendedRoute = old; androidLocks.Delete(id) }()
	androidLocks.Delete(id)
	ctx := AllowWireless(WithUnattended(t.Context()))
	if _, _, err := Usable(ctx, "android", id); err == nil {
		t.Fatal("a failed probe was not an error")
	}
	if _, _, err := Usable(ctx, "android", id); err == nil || calls != 1 {
		t.Fatalf("the failure was not remembered (%d calls): %v", calls, err)
	}
	p, _ := androidLocks.Load(id)
	pp := p.(*networkLockProbe)
	pp.Lock()
	defer pp.Unlock()
	if d := time.Until(pp.next); d > lockedRetry || d < lockedRetry-time.Minute {
		t.Fatalf("retry in %v, want about %v", d, lockedRetry)
	}
}

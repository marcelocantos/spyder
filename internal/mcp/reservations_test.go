// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/reservations"
)

// newHandlerWithReservations returns a Handler wired up with a real
// reservation Store (in-memory; no file) plus the given stubs.
func newHandlerWithReservations(t *testing.T, ios, android device.Adapter) (*Handler, *reservations.Store) {
	t.Helper()
	s, err := reservations.New("") // in-memory
	if err != nil {
		t.Fatalf("reservations.New: %v", err)
	}
	h := newTestHandler(t)
	if ios != nil {
		h.ios = ios
	}
	if android != nil {
		h.android = android
	}
	h.reservations = s
	return h, s
}

// --- reserve / release / renew / reservations ------------------------

func TestHandleReserve_HappyPath(t *testing.T) {
	h, _ := newHandlerWithReservations(t, nil, nil)
	r := dispatchJSON(t, h, "reserve", map[string]any{
		"device":      "iPad",
		"owner":       "tiltbuggy",
		"ttl_seconds": 60.0,
		"note":        "unit test",
	})
	if r.IsError {
		t.Fatalf("reserve should succeed; body=%s", resultText(t, &r))
	}
	body := resultText(t, &r)
	for _, want := range []string{"iPad", "tiltbuggy", "unit test", "expires_at"} {
		if !strings.Contains(body, want) {
			t.Errorf("reserve body missing %q: %s", want, body)
		}
	}
}

func TestHandleReserve_Conflict(t *testing.T) {
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "someone-else", 0, "testing")

	r := dispatchJSON(t, h, "reserve", map[string]any{
		"device": "iPad",
		"owner":  "tiltbuggy",
	})
	if !r.IsError {
		t.Fatal("reserve of already-held device should be an error")
	}
	if !strings.Contains(resultText(t, &r), "someone-else") {
		t.Errorf("conflict should name the holder; got %s", resultText(t, &r))
	}
}

func TestHandleRelease_ByOwner(t *testing.T) {
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "tiltbuggy", 0, "")

	r := dispatchJSON(t, h, "release", map[string]any{
		"device": "iPad",
		"owner":  "tiltbuggy",
	})
	if r.IsError {
		t.Fatalf("owner release should succeed; body=%s", resultText(t, &r))
	}
	if _, held := s.Get("iPad"); held {
		t.Error("reservation should be gone after release")
	}
}

func TestHandleRelease_NonOwner_Conflicts(t *testing.T) {
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "tiltbuggy", 0, "")

	r := dispatchJSON(t, h, "release", map[string]any{
		"device": "iPad",
		"owner":  "otherproj",
	})
	if !r.IsError {
		t.Fatal("non-owner release should conflict")
	}
}

func TestHandleRenew(t *testing.T) {
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "tiltbuggy", 0, "")

	r := dispatchJSON(t, h, "renew", map[string]any{
		"device":      "iPad",
		"owner":       "tiltbuggy",
		"ttl_seconds": 7200.0,
	})
	if r.IsError {
		t.Fatalf("renew should succeed; body=%s", resultText(t, &r))
	}
}

func TestHandleReservations_List(t *testing.T) {
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "tiltbuggy", 0, "")
	_, _ = s.Acquire("Raspberry", "otherproj", 0, "")

	r := dispatchJSON(t, h, "reservations", map[string]any{})
	if r.IsError {
		t.Fatalf("reservations should succeed; body=%s", resultText(t, &r))
	}
	body := resultText(t, &r)
	for _, want := range []string{"iPad", "Raspberry", "tiltbuggy", "otherproj"} {
		if !strings.Contains(body, want) {
			t.Errorf("list missing %q: %s", want, body)
		}
	}
}

func TestHandleReservations_NoStore_EmptyList(t *testing.T) {
	h := newTestHandler(t) // no reservations store
	r := dispatchJSON(t, h, "reservations", map[string]any{})
	if r.IsError {
		t.Fatalf("reservations without store should return empty list, not error; body=%s", resultText(t, &r))
	}
	if !strings.Contains(resultText(t, &r), "[]") {
		t.Errorf("expected empty list; got %s", resultText(t, &r))
	}
}

// --- strict enforcement on mutating tools -----------------------------

func TestHandleLaunchApp_RejectsWhenHeld(t *testing.T) {
	ios := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		t.Fatal("LaunchApp should NOT be called")
		return nil
	}}
	h, s := newHandlerWithReservations(t, ios, nil)
	_, _ = s.Acquire("iPad", "someone-else", 0, "")

	r := dispatchJSON(t, h, "launch_app", map[string]any{
		"device":    "iPad",
		"bundle_id": "com.foo",
	})
	if !r.IsError {
		t.Fatal("launch_app on reserved device should fail")
	}
}

func TestHandleTerminateApp_RejectsWhenHeld(t *testing.T) {
	ios := &stubAdapter{terminateApp: func(id, bundle string) error {
		t.Fatal("TerminateApp should NOT be called")
		return nil
	}}
	h, s := newHandlerWithReservations(t, ios, nil)
	_, _ = s.Acquire("iPad", "someone-else", 0, "")

	r := dispatchJSON(t, h, "terminate_app", map[string]any{
		"device":    "iPad",
		"bundle_id": "com.foo",
	})
	if !r.IsError {
		t.Fatal("terminate_app on reserved device should fail")
	}
}

// Screenshot is observational and must succeed regardless of who (if
// anyone) currently holds the device — see the analogous read-tool
// tests below.
func TestHandleScreenshot_IgnoresReservation(t *testing.T) {
	called := false
	ios := &stubAdapter{screenshot: func(id string) ([]byte, error) {
		called = true
		return []byte("PNG"), nil
	}}
	h, s := newHandlerWithReservations(t, ios, nil)
	_, _ = s.Acquire("iPad", "someone-else", 0, "")

	r := dispatchJSON(t, h, "screenshot", map[string]any{"device": "iPad"})
	if r.IsError {
		t.Fatalf("screenshot must not be gated by reservations; body=%s", resultText(t, &r))
	}
	if !called {
		t.Error("adapter Screenshot should have been called")
	}
}

// --- read tools ignore reservations -----------------------------------

func TestReadTools_IgnoreReservations(t *testing.T) {
	battery := 87
	charging := true
	ios := &stubAdapter{
		state: func(id string) (device.State, error) {
			return device.State{BatteryLevel: &battery, Charging: &charging}, nil
		},
	}
	h, s := newHandlerWithReservations(t, ios, nil)
	_, _ = s.Acquire("iPad", "someone-else", 0, "")

	// device_state is read-only → should proceed without owner.
	r := dispatchJSON(t, h, "device_state", map[string]any{"device": "iPad"})
	if r.IsError {
		t.Errorf("device_state should be read-only and unaffected by reservations; body=%s", resultText(t, &r))
	}

	// resolve is read-only too.
	r = dispatchJSON(t, h, "resolve", map[string]any{"name": "iPad"})
	if r.IsError {
		t.Errorf("resolve should be read-only; body=%s", resultText(t, &r))
	}
}

// --- anonymous calls on held device -----------------------------------

func TestMutatingTool_AnonymousCaller_Rejected(t *testing.T) {
	ios := &stubAdapter{terminateApp: func(id, bundle string) error {
		t.Fatal("TerminateApp should NOT be called on a held device")
		return nil
	}}
	h, s := newHandlerWithReservations(t, ios, nil)
	_, _ = s.Acquire("iPad", "tiltbuggy", 0, "")

	// No owner arg → treated as anonymous → rejected because device is held.
	r := dispatchJSON(t, h, "terminate_app", map[string]any{
		"device":    "iPad",
		"bundle_id": "com.foo",
	})
	if !r.IsError {
		t.Fatal("anonymous mutating call on held device should reject")
	}
}

func TestMutatingTool_AnonymousCaller_FreeDevice_Proceeds(t *testing.T) {
	called := false
	ios := &stubAdapter{terminateApp: func(id, bundle string) error {
		called = true
		return nil
	}, appPID: func(id, bundle string) (int, error) { return 0, nil }}
	h, _ := newHandlerWithReservations(t, ios, nil)

	// No reservation → anonymous caller proceeds.
	r := dispatchJSON(t, h, "terminate_app", map[string]any{
		"device":    "iPad",
		"bundle_id": "com.foo",
	})
	if r.IsError {
		t.Fatalf("free-device anonymous call should succeed; body=%s", resultText(t, &r))
	}
	if !called {
		t.Error("adapter should have been called")
	}
}

// --- reservation_status (🎯T116) ---------------------------------------

func TestReservationStatus_FreeDevice(t *testing.T) {
	h, _ := newHandlerWithReservations(t, nil, nil)
	r := dispatchJSON(t, h, "reservation_status", map[string]any{
		"device": "iPad",
		"owner":  "tiltbuggy",
	})
	if r.IsError {
		t.Fatalf("reservation_status should succeed; body=%s", resultText(t, &r))
	}
	body := resultText(t, &r)
	for _, want := range []string{`"reserved": false`, `"would_gate": false`, `"caller_holds": false`, "gated_verbs", "deploy_app", "policy"} {
		if !strings.Contains(body, want) {
			t.Errorf("free-device status missing %q: %s", want, body)
		}
	}
}

// wifi_reconnect refuses a device another owner holds
// (TestWiFiReconnectRefusesADeviceAnotherOwnerHolds); reservation_status
// must say so, or callers are told the verb is free to use (🎯T266).
func TestReservationStatus_ListsWiFiReconnectAsGated(t *testing.T) {
	h, _ := newHandlerWithReservations(t, nil, nil)
	r := dispatchJSON(t, h, "reservation_status", map[string]any{"device": "Raspberry"})
	if r.IsError {
		t.Fatalf("reservation_status should succeed; body=%s", resultText(t, &r))
	}
	var out struct {
		GatedVerbs []string `json:"gated_verbs"`
	}
	if err := json.Unmarshal([]byte(resultText(t, &r)), &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(out.GatedVerbs, "wifi_reconnect") {
		t.Fatalf("gated_verbs does not list wifi_reconnect: %q", out.GatedVerbs)
	}
}

func TestReservationStatus_HeldByOther(t *testing.T) {
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "someone-else", 0, "long soak")

	r := dispatchJSON(t, h, "reservation_status", map[string]any{
		"device": "iPad",
		"owner":  "tiltbuggy",
	})
	if r.IsError {
		t.Fatalf("reservation_status should succeed; body=%s", resultText(t, &r))
	}
	body := resultText(t, &r)
	for _, want := range []string{`"reserved": true`, `"would_gate": true`, `"caller_holds": false`, "someone-else", "expires_at", "long soak", "launch_app", "terminate_app"} {
		if !strings.Contains(body, want) {
			t.Errorf("held-by-other status missing %q: %s", want, body)
		}
	}
}

func TestReservationStatus_HeldByCaller(t *testing.T) {
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "tiltbuggy", 0, "")

	r := dispatchJSON(t, h, "reservation_status", map[string]any{
		"device": "iPad",
		"owner":  "tiltbuggy",
	})
	if r.IsError {
		t.Fatalf("reservation_status should succeed; body=%s", resultText(t, &r))
	}
	body := resultText(t, &r)
	for _, want := range []string{`"reserved": true`, `"would_gate": false`, `"caller_holds": true`} {
		if !strings.Contains(body, want) {
			t.Errorf("held-by-caller status missing %q: %s", want, body)
		}
	}
}

func TestReservationStatus_NoStore(t *testing.T) {
	h := newTestHandler(t) // no reservation store wired
	r := dispatchJSON(t, h, "reservation_status", map[string]any{"device": "iPad"})
	if r.IsError {
		t.Fatalf("reservation_status should succeed without a store; body=%s", resultText(t, &r))
	}
	body := resultText(t, &r)
	if !strings.Contains(body, "not configured") || !strings.Contains(body, `"would_gate": false`) {
		t.Errorf("no-store status should note absence and gate nothing: %s", body)
	}
}

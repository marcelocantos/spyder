// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/testhome"
)

const testInventory = `[
  {
    "alias": "iPad",
    "platform": "ios",
    "ios_uuid": "00008103-001122334455667A",
    "ios_coredevice": "00000000-0000-0000-0000-000000000001"
  },
  {
    "alias": "Raspberry",
    "platform": "android",
    "android_serial": "R5CR112X76K"
  }
]`

// newTestHandler sets HOME to a temp dir containing testInventory
// and returns a Handler backed by it.
func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	tmp := t.TempDir()
	testhome.Set(t, tmp)
	dir := filepath.Join(tmp, ".spyder")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "inventory.json"), []byte(testInventory), 0o600); err != nil {
		t.Fatalf("write inventory: %v", err)
	}
	h := NewHandler()
	// Hermetic default: don't exec live ioreg in unit tests (🎯T131).
	h.readUSBCensus = func() ([]byte, error) { return []byte{}, nil }
	h.noProvenanceProbe = true // no live adb/go-ios probes on reserve (🎯T166)
	return h
}

func TestHasMobileInventory(t *testing.T) {
	h := newTestHandler(t)
	if !h.HasMobileInventory() {
		t.Fatal("test inventory has iOS+Android; HasMobileInventory should be true")
	}
	testhome.Set(t, t.TempDir())
	empty := NewHandler()
	if empty.HasMobileInventory() {
		t.Fatal("empty inventory should not look mobile")
	}
}

func TestResolveAdapter_InventoryIOS(t *testing.T) {
	h := newTestHandler(t)
	adp, platform, id, err := h.resolveAdapter("iPad")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if platform != "ios" {
		t.Errorf("platform = %q; want ios", platform)
	}
	// iOS picks IOSUUID first.
	if id != "00008103-001122334455667A" {
		t.Errorf("id = %q; want iOS hardware UDID", id)
	}
	if adp == nil {
		t.Error("adapter is nil")
	}
}

func TestResolveAdapter_InventoryAndroid(t *testing.T) {
	h := newTestHandler(t)
	_, platform, id, err := h.resolveAdapter("Raspberry")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if platform != "android" {
		t.Errorf("platform = %q; want android", platform)
	}
	if id != "R5CR112X76K" {
		t.Errorf("id = %q; want R5CR112X76K", id)
	}
}

func TestResolveAdapter_RawIOSUDID(t *testing.T) {
	h := newTestHandler(t)
	_, platform, id, err := h.resolveAdapter("ABCDEF12-1234567890ABCDEF") // not in inventory
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if platform != "ios" {
		t.Errorf("platform = %q; want ios", platform)
	}
	if id != "ABCDEF12-1234567890ABCDEF" {
		t.Errorf("id = %q; want echo-back", id)
	}
}

func TestResolveAdapter_RawCoreDeviceUUID(t *testing.T) {
	h := newTestHandler(t)
	_, platform, _, err := h.resolveAdapter("12345678-1234-1234-1234-1234567890AB") // not in inventory
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if platform != "ios" {
		t.Errorf("platform = %q; want ios", platform)
	}
}

func TestResolveAdapter_RawAndroidSerial(t *testing.T) {
	h := newHandlerWithStubs(t, &stubAdapter{}, &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: "R58M1234ABC", Platform: "android"}}, nil
	}})
	_, platform, id, err := h.resolveAdapter("R58M1234ABC")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if platform != "android" || id != "R58M1234ABC" {
		t.Errorf("got %s/%q; want connected adb serial", platform, id)
	}
}

func TestResolveAdapter_ADBTransportAddressNeedsNoCensus(t *testing.T) {
	census := &stubAdapter{list: func() ([]device.Info, error) {
		t.Error("emulator/TCP serials resolve without listing devices")
		return nil, nil
	}}
	h := newHandlerWithStubs(t, census, census)
	for _, ref := range []string{"emulator-5554", "192.168.1.50:5555"} {
		if _, platform, id, err := h.resolveAdapter(ref); err != nil || platform != "android" || id != ref {
			t.Errorf("%s: got %s/%q/%v", ref, platform, id, err)
		}
	}
}

// 🎯T176: a daemon with a fresh SPYDER_DATA_DIR has no aliases. The
// iPhone's device name must resolve to iOS, not be handed to adb.
func TestResolveAdapter_UninventoriedIOSNameResolvesToIOS(t *testing.T) {
	ios := &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: "00008110-0014182E0AC2801E", Name: "Minicades Test iPhone", Platform: "ios"}}, nil
	}}
	h := newHandlerWithStubs(t, ios, &stubAdapter{})
	adapter, platform, id, err := h.resolveAdapter("minicades test iphone")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if platform != "ios" || id != "00008110-0014182E0AC2801E" || adapter != device.Adapter(ios) {
		t.Errorf("got %s/%q; want the iOS UDID", platform, id)
	}
}

func TestResolveAdapter_UnknownRefIsRefusedNotSentToADB(t *testing.T) {
	h := newHandlerWithStubs(t, &stubAdapter{}, &stubAdapter{})
	_, _, _, err := h.resolveAdapter("Jevons Prime")
	if err == nil || !strings.Contains(err.Error(), "unknown device") {
		t.Fatalf("err = %v; want a clear unknown-device refusal", err)
	}
}

func TestDispatch_UnknownTool(t *testing.T) {
	h := newTestHandler(t)
	_, err := h.Dispatch(context.Background(), "nonexistent_tool", map[string]any{})
	if err == nil {
		t.Error("Dispatch(unknown) returned nil err; want error")
	}
}

func TestDispatch_ResolveMissingName(t *testing.T) {
	h := newTestHandler(t)
	_, err := h.Dispatch(context.Background(), "resolve", map[string]any{})
	if err == nil {
		t.Error("Dispatch(resolve, {}) returned nil err; want error for missing name")
	}
}

// TestResolve_Selector covers 🎯T38.3: resolve accepts a selector
// predicate and returns the inventory entry of the first matching device.
func TestResolve_Selector(t *testing.T) {
	h, _ := newHandlerWithReservationsAndDevices(t, []device.Info{
		{
			UUID:     "00008103-001122334455667A",
			Name:     "iPad",
			Platform: "ios",
			Model:    "iPad Air",
			OS:       "17.4",
		},
	})
	r := dispatchJSON(t, h, "resolve", map[string]any{
		"selector": `{"platform":"ios"}`,
	})
	if r.IsError {
		t.Fatalf("resolve with selector should succeed; body=%s", resultText(t, &r))
	}
	body := resultText(t, &r)
	if !strings.Contains(body, "iPad") {
		t.Errorf("resolve should return iPad's entry; got %s", body)
	}
}

// TestResolve_SelectorAndNameMutualExclusion validates the input contract.
func TestResolve_SelectorAndNameMutualExclusion(t *testing.T) {
	h := newTestHandler(t)
	r := dispatchJSON(t, h, "resolve", map[string]any{
		"name":     "iPad",
		"selector": `{"platform":"ios"}`,
	})
	if !r.IsError {
		t.Fatal("resolve with both name and selector should be a tool error")
	}
}

// TestResolve_SelectorBadJSON ensures malformed selector JSON surfaces a
// tool error (not a panic).
func TestResolve_SelectorBadJSON(t *testing.T) {
	h := newTestHandler(t)
	r := dispatchJSON(t, h, "resolve", map[string]any{
		"selector": `not json`,
	})
	if !r.IsError {
		t.Fatal("malformed selector JSON should be a tool error")
	}
}

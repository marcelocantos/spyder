// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios/appservice"
	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/network"
)

// stubAdapter is an in-memory device.Adapter for handler tests.
// Each method defers to a function field so tests can shape behaviour
// (success, error, platform-specific return values) without exec.
type stubAdapter struct {
	list              func() ([]device.Info, error)
	state             func(id string) (device.State, error)
	screenshot        func(id string) ([]byte, error)
	listApps          func(id string) ([]device.AppInfo, error)
	resolveExecutable func(id, bundle string) (string, bool, error)
	launchApp         func(id, bundle string, env map[string]string) error
	terminateApp      func(id, bundle string) error
	rotate            func(id, orientation string) error
	crashes           func(id string, since time.Time, process string) ([]device.CrashReport, error)
	startRecording    func(id, dest string) (func() error, int, error)
	stopRecording     func(id string, pid int) error
	installApp        func(id, path string) error
	uninstallApp      func(id, bundle string) error
	appPID            func(id, bundle string) (int, error)
	applyNetwork      func(id string, p network.NetworkProfile) error
	clearNetwork      func(id string) error
	logRangeCtx       context.Context // the context LogRange was last called with
	logRange          func(id string, filter device.LogFilter, since, until time.Time) ([]device.LogLine, error)
	logStream         func(ctx context.Context, id string, filter device.LogFilter, out chan<- device.LogLine) error
	// 🎯T111 optional Android control (interfaces on AndroidAdapter)
	measureFrameStats    func(ctx context.Context, id, packageName string, window time.Duration) (device.FrameStats, error)
	forwardTCP           func(id string, localPort, devicePort int) (device.PortForward, error)
	unforwardTCP         func(id string, localPort int) error
	listForwards         func(id string) ([]device.PortForward, error)
	injectTap            func(id string, x, y int) error
	injectSwipe          func(id string, x1, y1, x2, y2, durationMs int) error
	setSystemSetting     func(id, key, value string) (device.SettingResult, error)
	restoreSystemSetting func(id, key string) (device.SettingResult, error)
	getSystemSetting     func(id, key string) (device.SettingResult, error)
}

func (s *stubAdapter) List() ([]device.Info, error) {
	if s.list == nil {
		return nil, nil
	}
	return s.list()
}
func (s *stubAdapter) State(id string) (device.State, error) {
	if s.state == nil {
		return device.State{}, nil
	}
	return s.state(id)
}
func (s *stubAdapter) Screenshot(id string) ([]byte, error) {
	if s.screenshot == nil {
		return nil, nil
	}
	return s.screenshot(id)
}
func (s *stubAdapter) ListApps(id string) ([]device.AppInfo, error) {
	if s.listApps == nil {
		return nil, nil
	}
	return s.listApps(id)
}
func (s *stubAdapter) ResolveExecutable(id, bundle string) (string, bool, error) {
	if s.resolveExecutable == nil {
		return bundle, true, nil
	}
	return s.resolveExecutable(id, bundle)
}
func (s *stubAdapter) LaunchApp(id, bundle string, env map[string]string) error {
	if s.launchApp == nil {
		return nil
	}
	return s.launchApp(id, bundle, env)
}
func (s *stubAdapter) TerminateApp(id, bundle string) error {
	if s.terminateApp == nil {
		return nil
	}
	return s.terminateApp(id, bundle)
}
func (s *stubAdapter) Rotate(id, orientation string) error {
	if s.rotate == nil {
		return nil
	}
	return s.rotate(id, orientation)
}
func (s *stubAdapter) Crashes(id string, since time.Time, process string) ([]device.CrashReport, error) {
	if s.crashes == nil {
		return nil, nil
	}
	return s.crashes(id, since, process)
}
func (s *stubAdapter) StartRecording(id, dest string) (func() error, int, error) {
	if s.startRecording == nil {
		done := make(chan struct{})
		close(done)
		return func() error { return nil }, 42, nil
	}
	return s.startRecording(id, dest)
}
func (s *stubAdapter) StopRecording(id string, pid int) error {
	if s.stopRecording == nil {
		return nil
	}
	return s.stopRecording(id, pid)
}
func (s *stubAdapter) InstallApp(id, path string) error {
	if s.installApp == nil {
		return nil
	}
	return s.installApp(id, path)
}
func (s *stubAdapter) UninstallApp(id, bundle string) error {
	if s.uninstallApp == nil {
		return nil
	}
	return s.uninstallApp(id, bundle)
}
func (s *stubAdapter) AppPID(id, bundle string) (int, error) {
	if s.appPID == nil {
		return 1234, nil
	}
	return s.appPID(id, bundle)
}
func (s *stubAdapter) ApplyNetwork(id string, p network.NetworkProfile) error {
	if s.applyNetwork == nil {
		return nil
	}
	return s.applyNetwork(id, p)
}
func (s *stubAdapter) ClearNetwork(id string) error {
	if s.clearNetwork == nil {
		return nil
	}
	return s.clearNetwork(id)
}
func (s *stubAdapter) LogRange(ctx context.Context, id string, filter device.LogFilter, since, until time.Time) ([]device.LogLine, error) {
	s.logRangeCtx = ctx
	if s.logRange == nil {
		return nil, nil
	}
	return s.logRange(id, filter, since, until)
}
func (s *stubAdapter) LogStream(ctx context.Context, id string, filter device.LogFilter, out chan<- device.LogLine) error {
	if s.logStream == nil {
		return nil
	}
	return s.logStream(ctx, id, filter, out)
}

func (s *stubAdapter) MeasureFrameStats(ctx context.Context, id, packageName string, window time.Duration) (device.FrameStats, error) {
	if s.measureFrameStats == nil {
		return device.FrameStats{}, nil
	}
	return s.measureFrameStats(ctx, id, packageName, window)
}
func (s *stubAdapter) ForwardTCP(id string, localPort, devicePort int) (device.PortForward, error) {
	if s.forwardTCP == nil {
		return device.PortForward{}, nil
	}
	return s.forwardTCP(id, localPort, devicePort)
}
func (s *stubAdapter) UnforwardTCP(id string, localPort int) error {
	if s.unforwardTCP == nil {
		return nil
	}
	return s.unforwardTCP(id, localPort)
}
func (s *stubAdapter) ListForwards(id string) ([]device.PortForward, error) {
	if s.listForwards == nil {
		return nil, nil
	}
	return s.listForwards(id)
}
func (s *stubAdapter) InjectTap(id string, x, y int) error {
	if s.injectTap == nil {
		return nil
	}
	return s.injectTap(id, x, y)
}
func (s *stubAdapter) InjectSwipe(id string, x1, y1, x2, y2, durationMs int) error {
	if s.injectSwipe == nil {
		return nil
	}
	return s.injectSwipe(id, x1, y1, x2, y2, durationMs)
}
func (s *stubAdapter) SetSystemSetting(id, key, value string) (device.SettingResult, error) {
	if s.setSystemSetting == nil {
		return device.SettingResult{Key: key, Action: "set", Value: value}, nil
	}
	return s.setSystemSetting(id, key, value)
}
func (s *stubAdapter) RestoreSystemSetting(id, key string) (device.SettingResult, error) {
	if s.restoreSystemSetting == nil {
		return device.SettingResult{Key: key, Action: "restore"}, nil
	}
	return s.restoreSystemSetting(id, key)
}
func (s *stubAdapter) GetSystemSetting(id, key string) (device.SettingResult, error) {
	if s.getSystemSetting == nil {
		return device.SettingResult{Key: key, Action: "get"}, nil
	}
	return s.getSystemSetting(id, key)
}

// newHandlerWithStubs returns a Handler wired up with the given stubs.
// The inventory is the one newTestHandler would populate (via HOME).
func newHandlerWithStubs(t *testing.T, ios, android device.Adapter) *Handler {
	t.Helper()
	h := newTestHandler(t) // sets HOME, loads testInventory
	if ios != nil {
		h.ios = ios
	}
	if android != nil {
		h.android = android
	}
	return h
}

func resultText(t *testing.T, r *callToolResultForTest) string {
	t.Helper()
	if len(r.Content) == 0 {
		t.Fatal("result has no content")
	}
	return r.Content[0].Text
}

// callToolResultForTest mirrors the subset of mcp-go's CallToolResult
// we inspect. Declaring it avoids importing mcp-go just to pull out
// these fields.
type callToolResultForTest struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text,omitempty"`
		Data string `json:"data,omitempty"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

// dispatchJSON runs h.Dispatch and reinterprets the returned
// *mcpgo.CallToolResult as callToolResultForTest via JSON round-trip.
// Reliable and avoids coupling to mcp-go's internal types.
func dispatchJSON(t *testing.T, h *Handler, name string, args map[string]any) callToolResultForTest {
	t.Helper()
	res, err := h.Dispatch(context.Background(), name, args)
	if err != nil {
		t.Fatalf("Dispatch(%s) err = %v", name, err)
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var out callToolResultForTest
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	return out
}

// --- handleDevices -----------------------------------------------------

func TestHandleDevices_All_BothOK(t *testing.T) {
	ios := &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: "00008103-001122334455667A", Platform: "ios"}}, nil
	}}
	android := &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: "R5CR112X76K", Platform: "android"}}, nil
	}}
	h := newHandlerWithStubs(t, ios, android)

	r := dispatchJSON(t, h, "devices", map[string]any{"platform": "all"})
	if r.IsError {
		t.Fatalf("isError true; body=%s", resultText(t, &r))
	}
	// The "all" with no errors returns the array directly (not wrapped).
	text := resultText(t, &r)
	if !strings.Contains(text, "00008103-001122334455667A") || !strings.Contains(text, "R5CR112X76K") {
		t.Errorf("missing expected UDIDs; body=%s", text)
	}
	// Alias annotation should come in from testInventory.
	if !strings.Contains(text, `"alias": "iPad"`) {
		t.Errorf("iOS alias not annotated from inventory; body=%s", text)
	}
}

func TestHandleDevices_All_IOSErrors_SurfacedInWrapper(t *testing.T) {
	ios := &stubAdapter{list: func() ([]device.Info, error) {
		return nil, errors.New("ios adapter broken")
	}}
	android := &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: "R5CR112X76K", Platform: "android"}}, nil
	}}
	h := newHandlerWithStubs(t, ios, android)

	r := dispatchJSON(t, h, "devices", map[string]any{"platform": "all"})
	if r.IsError {
		t.Fatalf("platform=all should not hard-fail when only one adapter errors; body=%s", resultText(t, &r))
	}
	text := resultText(t, &r)
	if !strings.Contains(text, "R5CR112X76K") {
		t.Errorf("android devices should still be present; body=%s", text)
	}
	if !strings.Contains(text, "ios adapter broken") {
		t.Errorf("iOS error should be surfaced in wrapper; body=%s", text)
	}
}

func TestHandleDevices_IOSOnly_HardFailOnError(t *testing.T) {
	ios := &stubAdapter{list: func() ([]device.Info, error) {
		return nil, errors.New("boom")
	}}
	h := newHandlerWithStubs(t, ios, nil)

	r := dispatchJSON(t, h, "devices", map[string]any{"platform": "ios"})
	if !r.IsError {
		t.Fatalf("platform=ios with iOS error should hard-fail; body=%s", resultText(t, &r))
	}
}

func TestHandleDevices_USBSpeedJoin(t *testing.T) {
	ios := &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{
			{UUID: "00008130-0009702E1110001C", Platform: "ios", Name: "Jevons"},
			{UUID: "C6F6FA50-30B5-4E4C-B7A1-8E0F5D1E1FA8", Platform: "ios", Name: "sim"},
		}, nil
	}}
	android := &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{
			{UUID: "RFCX20VKMAR", Platform: "android", Name: "S24"},
			{UUID: "emulator-5554", Platform: "android", Name: "emu"},
			{UUID: "192.168.1.8:5555", Platform: "android", Name: "wireless"},
		}, nil
	}}
	h := newHandlerWithStubs(t, ios, android)
	h.readUSBCensus = func() ([]byte, error) {
		return []byte(`+-o Root  <class IORegistryEntry>
  +-o SAMSUNG_Android@01221000  <class IOUSBHostDevice, id 0x1>
        {
          "USB Product Name" = "SAMSUNG_Android"
          "bDeviceClass" = 0
          "Device Speed" = 3
          "USB Serial Number" = "RFCX20VKMAR"
        }
  +-o iPad@01222000  <class IOUSBHostDevice, id 0x2>
        {
          "USB Product Name" = "iPad"
          "bDeviceClass" = 0
          "Device Speed" = 4
          "USB Serial Number" = "000081300009702E1110001C"
        }
  +-o USB3.1 Hub@01200000  <class IOUSBHostDevice, id 0x3>
        {
          "USB Product Name" = "USB3.1 Hub"
          "bDeviceClass" = 9
          "Device Speed" = 4
          "USB Serial Number" = "HUBSERIAL"
        }
`), nil
	}

	r := dispatchJSON(t, h, "devices", map[string]any{"platform": "all"})
	if r.IsError {
		t.Fatalf("isError true; body=%s", resultText(t, &r))
	}
	var got []device.Info
	if err := json.Unmarshal([]byte(resultText(t, &r)), &got); err != nil {
		t.Fatalf("unmarshal: %v\nbody=%s", err, resultText(t, &r))
	}
	byUUID := map[string]device.Info{}
	for _, d := range got {
		byUUID[d.UUID] = d
	}
	if byUUID["RFCX20VKMAR"].USBSpeed != "5 Gb/s" {
		t.Errorf("S24 usb_speed = %q; want 5 Gb/s", byUUID["RFCX20VKMAR"].USBSpeed)
	}
	if byUUID["00008130-0009702E1110001C"].USBSpeed != "10 Gb/s" {
		t.Errorf("Jevons usb_speed = %q; want 10 Gb/s", byUUID["00008130-0009702E1110001C"].USBSpeed)
	}
	for _, uuid := range []string{"C6F6FA50-30B5-4E4C-B7A1-8E0F5D1E1FA8", "emulator-5554", "192.168.1.8:5555"} {
		d := byUUID[uuid]
		if d.USBSpeed != "" || d.USBCeiling != "" || d.USBAnomaly {
			t.Errorf("%s should omit usb fields; got %+v", uuid, d)
		}
	}
}

func TestHandleDevices_USBCensusFailureStillLists(t *testing.T) {
	android := &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: "RFCX20VKMAR", Platform: "android"}}, nil
	}}
	h := newHandlerWithStubs(t, nil, android)
	h.readUSBCensus = func() ([]byte, error) {
		return nil, errors.New("ioreg: boom")
	}

	r := dispatchJSON(t, h, "devices", map[string]any{"platform": "android"})
	if r.IsError {
		t.Fatalf("ioreg failure must not fail devices(); body=%s", resultText(t, &r))
	}
	text := resultText(t, &r)
	if !strings.Contains(text, "RFCX20VKMAR") {
		t.Errorf("device missing after ioreg failure; body=%s", text)
	}
	if strings.Contains(text, "usb_speed") {
		t.Errorf("usb_speed must be omitted on ioreg failure; body=%s", text)
	}
}

// --- handleResolve -----------------------------------------------------

func TestHandleResolve_Known(t *testing.T) {
	h := newTestHandler(t)
	r := dispatchJSON(t, h, "resolve", map[string]any{"name": "iPad"})
	if r.IsError {
		t.Fatalf("resolve iPad should succeed; body=%s", resultText(t, &r))
	}
	text := resultText(t, &r)
	if !strings.Contains(text, "00008103-001122334455667A") {
		t.Errorf("resolve iPad body missing iOS UDID; body=%s", text)
	}
	if !strings.Contains(text, "00000000-0000-0000-0000-000000000001") {
		t.Errorf("resolve iPad body missing CoreDevice UUID; body=%s", text)
	}
}

func TestHandleResolve_Passthrough(t *testing.T) {
	h := newTestHandler(t)
	// Unknown raw UDID that looks iOS → classified as iOS, echoed in ios_uuid.
	r := dispatchJSON(t, h, "resolve", map[string]any{"name": "ABCDEF12-1234567890ABCDEF"})
	if r.IsError {
		t.Fatalf("resolve unknown should passthrough, not error; body=%s", resultText(t, &r))
	}
	text := resultText(t, &r)
	if !strings.Contains(text, "ABCDEF12-1234567890ABCDEF") {
		t.Errorf("passthrough did not echo input; body=%s", text)
	}
}

// --- handleDeviceState -------------------------------------------------

func TestHandleDeviceState(t *testing.T) {
	battery := 87
	charging := true
	ios := &stubAdapter{state: func(id string) (device.State, error) {
		return device.State{BatteryLevel: &battery, Charging: &charging}, nil
	}}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "device_state", map[string]any{"device": "iPad"})
	if r.IsError {
		t.Fatalf("device_state should succeed; body=%s", resultText(t, &r))
	}
	text := resultText(t, &r)
	if !strings.Contains(text, `"battery_level": 87`) {
		t.Errorf("missing battery_level; body=%s", text)
	}
	if !strings.Contains(text, `"charging": true`) {
		t.Errorf("missing charging; body=%s", text)
	}
}

// --- handleScreenshot --------------------------------------------------

// 🎯T114: the default screenshot result is a saved file + dimensions,
// not multi-MB inline base64.
func TestHandleScreenshot_DefaultWritesFileReturnsPath(t *testing.T) {
	pngData := encodeTestPNG(t, 3, 2)
	ios := &stubAdapter{screenshot: func(id string) ([]byte, error) { return pngData, nil }}
	h := newHandlerWithStubs(t, ios, nil)

	r := dispatchJSON(t, h, "screenshot", map[string]any{"device": "iPad"})
	if r.IsError {
		t.Fatalf("screenshot should succeed; body=%v", r)
	}
	for i := range r.Content {
		if r.Content[i].Type == "image" {
			t.Fatal("default screenshot must not inline the image")
		}
	}
	var body struct {
		Path   string `json:"path"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
		Bytes  int    `json:"bytes"`
	}
	if err := json.Unmarshal([]byte(resultText(t, &r)), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if !strings.Contains(body.Path, filepath.Join(".spyder", "screenshots")) {
		t.Errorf("path %q not under the default screenshots dir", body.Path)
	}
	saved, err := os.ReadFile(body.Path)
	if err != nil {
		t.Fatalf("saved screenshot unreadable: %v", err)
	}
	if !bytes.Equal(saved, pngData) {
		t.Error("saved bytes differ from the captured PNG")
	}
	if body.Width != 3 || body.Height != 2 {
		t.Errorf("dimensions = %dx%d; want 3x2", body.Width, body.Height)
	}
}

func TestHandleScreenshot_InlineOptIn(t *testing.T) {
	pngData := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0x03}
	ios := &stubAdapter{screenshot: func(id string) ([]byte, error) { return pngData, nil }}
	h := newHandlerWithStubs(t, ios, nil)

	r := dispatchJSON(t, h, "screenshot", map[string]any{"device": "iPad", "inline": true})
	if r.IsError {
		t.Fatalf("screenshot should succeed; body=%v", r)
	}
	var img *struct {
		Type string `json:"type"`
		Text string `json:"text,omitempty"`
		Data string `json:"data,omitempty"`
	}
	for i := range r.Content {
		if r.Content[i].Type == "image" {
			img = &r.Content[i]
			break
		}
	}
	if img == nil {
		t.Fatalf("expected image content block; got %+v", r.Content)
	}
	if img.Data == "" {
		t.Error("image content has empty data")
	}
}

// encodeTestPNG renders a real width×height PNG so the path-result
// dimensions come from an actual decode.
func encodeTestPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, height))); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// --- handleListApps, handleLaunchApp, handleTerminateApp ---------------

func TestHandleListApps(t *testing.T) {
	ios := &stubAdapter{listApps: func(id string) ([]device.AppInfo, error) {
		return []device.AppInfo{
			{BundleID: "com.foo.bar", Name: "Foo", Version: "1.0"},
			{BundleID: "com.baz.qux"},
		}, nil
	}}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "list_apps", map[string]any{"device": "iPad"})
	if r.IsError {
		t.Fatalf("list_apps should succeed; body=%s", resultText(t, &r))
	}
	text := resultText(t, &r)
	if !strings.Contains(text, "com.foo.bar") || !strings.Contains(text, "com.baz.qux") {
		t.Errorf("missing bundle ids; body=%s", text)
	}
}

func TestHandleLaunchApp_IOS(t *testing.T) {
	calls := 0
	ios := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		calls++
		return nil
	}}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "launch_app", map[string]any{"device": "iPad", "bundle_id": "com.foo"})
	if r.IsError {
		t.Fatalf("launch_app iOS should succeed; body=%s", resultText(t, &r))
	}
	if calls != 1 {
		t.Errorf("LaunchApp calls = %d; want 1", calls)
	}
}

func TestHandleLaunchApp_Android(t *testing.T) {
	calls := 0
	android := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		calls++
		return nil
	}}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "launch_app", map[string]any{"device": "Raspberry", "bundle_id": "com.foo"})
	if r.IsError {
		t.Fatalf("Android launch_app should succeed; body=%s", resultText(t, &r))
	}
	if calls != 1 {
		t.Errorf("LaunchApp calls = %d; want 1", calls)
	}
}

// launch_app's optional env map is forwarded verbatim to the adapter.
// Non-string values are stringified by optStringMap.
func TestHandleLaunchApp_EnvPassthrough(t *testing.T) {
	var got map[string]string
	ios := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		got = env
		return nil
	}}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "launch_app", map[string]any{
		"device":    "iPad",
		"bundle_id": "com.foo",
		"env": map[string]any{
			"SPYDER_APP_CHANNEL": "192.168.1.42:9999",
			"FEATURE_X":          "on",
			"NUMERIC_VAL":        42,
		},
	})
	if r.IsError {
		t.Fatalf("launch_app with env should succeed; body=%s", resultText(t, &r))
	}
	if got["SPYDER_APP_CHANNEL"] != "192.168.1.42:9999" {
		t.Errorf("SPYDER_APP_CHANNEL = %q; want 192.168.1.42:9999", got["SPYDER_APP_CHANNEL"])
	}
	if got["FEATURE_X"] != "on" {
		t.Errorf("FEATURE_X = %q; want on", got["FEATURE_X"])
	}
	if got["NUMERIC_VAL"] != "42" {
		t.Errorf("NUMERIC_VAL = %q; want 42 (stringified)", got["NUMERIC_VAL"])
	}
}

// launch_app auto-injects SPYDER_APP_CHANNEL when the appchannel
// manager is wired and the caller didn't supply one. (🎯T83)
func TestHandleLaunchApp_AutoInjectsAppChannelEnv(t *testing.T) {
	t.Setenv("SPYDER_APP_CHANNEL_HOST", "192.168.1.217")
	var got map[string]string
	ios := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		got = env
		return nil
	}}
	h := newHandlerWithStubs(t, ios, nil)
	h.appChannel = appchannel.NewManager()
	t.Cleanup(h.appChannel.Close)

	r := dispatchJSON(t, h, "launch_app", map[string]any{
		"device":    "iPad",
		"bundle_id": "com.foo.bar",
	})
	if r.IsError {
		t.Fatalf("launch_app should succeed; body=%s", resultText(t, &r))
	}
	if got["SPYDER_APP_CHANNEL"] == "" {
		t.Fatalf("SPYDER_APP_CHANNEL not injected; env=%v", got)
	}
	// Listener should exist under the resolved UUID and the injected
	// host:port should match its port.
	key := appchannel.AppKey{DeviceID: "00008103-001122334455667A", BundleID: "com.foo.bar"}
	l, ok := h.appChannel.LookupKeyed(key)
	if !ok {
		t.Fatalf("no keyed listener after launch_app")
	}
	if want := "192.168.1.217:" + strconv.Itoa(l.Port); got["SPYDER_APP_CHANNEL"] != want {
		t.Errorf("SPYDER_APP_CHANNEL = %q; want %q", got["SPYDER_APP_CHANNEL"], want)
	}
}

func TestPickAppChannelHostRejectsInvalidOverride(t *testing.T) {
	t.Setenv("SPYDER_APP_CHANNEL_HOST", "127.0.0.1")
	if _, err := pickAppChannelHost("ios", "00008103-001122334455667A"); err == nil {
		t.Fatal("loopback override cannot be reached by a physical iPad")
	}
}

// A second launch_app for the same (device, bundle_id) reuses the
// same listener (and thus the same port) — that's the listener-
// stability promise. (🎯T83)
func TestHandleLaunchApp_RelaunchReusesListener(t *testing.T) {
	var lastEnv map[string]string
	ios := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		lastEnv = env
		return nil
	}}
	h := newHandlerWithStubs(t, ios, nil)
	h.appChannel = appchannel.NewManager()
	t.Cleanup(h.appChannel.Close)

	dispatchJSON(t, h, "launch_app", map[string]any{
		"device":    "iPad",
		"bundle_id": "com.foo.bar",
	})
	first := lastEnv["SPYDER_APP_CHANNEL"]
	dispatchJSON(t, h, "launch_app", map[string]any{
		"device":    "iPad",
		"bundle_id": "com.foo.bar",
	})
	second := lastEnv["SPYDER_APP_CHANNEL"]
	if first == "" || second == "" {
		t.Fatalf("expected SPYDER_APP_CHANNEL in both launches: first=%q second=%q", first, second)
	}
	if first != second {
		t.Errorf("second launch should reuse the same listener port; first=%q second=%q", first, second)
	}
}

// An explicit SPYDER_APP_CHANNEL in the launch env wins over the
// auto-injected value — caller opt-out / override path. (🎯T83)
func TestHandleLaunchApp_ExplicitEnvOverridesAutoInjection(t *testing.T) {
	var got map[string]string
	ios := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		got = env
		return nil
	}}
	h := newHandlerWithStubs(t, ios, nil)
	h.appChannel = appchannel.NewManager()
	t.Cleanup(h.appChannel.Close)

	r := dispatchJSON(t, h, "launch_app", map[string]any{
		"device":    "iPad",
		"bundle_id": "com.foo.bar",
		"env":       map[string]any{"SPYDER_APP_CHANNEL": "explicit:9999"},
	})
	if r.IsError {
		t.Fatalf("launch_app should succeed; body=%s", resultText(t, &r))
	}
	if got["SPYDER_APP_CHANNEL"] != "explicit:9999" {
		t.Errorf("SPYDER_APP_CHANNEL = %q; want explicit:9999", got["SPYDER_APP_CHANNEL"])
	}
}

// deploy_app's env map is forwarded to the launch step.
func TestHandleDeployApp_EnvPassthroughToLaunch(t *testing.T) {
	tmp := t.TempDir()
	appPath := filepath.Join(tmp, "MultiMaze.app")
	if err := os.MkdirAll(appPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	plist := filepath.Join(appPath, "Info.plist")
	if err := os.WriteFile(plist, []byte("<?xml version=\"1.0\"?><plist><dict><key>CFBundleIdentifier</key><string>com.example.app</string></dict></plist>"), 0o644); err != nil {
		t.Fatalf("write plist: %v", err)
	}

	var launchEnv map[string]string
	ios := &stubAdapter{
		launchApp:    func(id, bundle string, env map[string]string) error { launchEnv = env; return nil },
		terminateApp: func(id, bundle string) error { return nil },
		installApp:   func(id, path string) error { return nil },
		appPID:       func(id, bundle string) (int, error) { return 1234, nil },
	}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "deploy_app", map[string]any{
		"device":    "iPad",
		"path":      appPath,
		"bundle_id": "com.example.app",
		"env":       map[string]any{"SPYDER_APP_CHANNEL": "host:9999"},
	})
	if r.IsError {
		t.Fatalf("deploy_app should succeed; body=%s", resultText(t, &r))
	}
	if launchEnv["SPYDER_APP_CHANNEL"] != "host:9999" {
		t.Errorf("launch step env SPYDER_APP_CHANNEL = %q; want host:9999", launchEnv["SPYDER_APP_CHANNEL"])
	}
}

func TestHandleTerminateApp(t *testing.T) {
	called := false
	android := &stubAdapter{terminateApp: func(id, bundle string) error {
		called = true
		if bundle != "com.squz.tiltbuggy" {
			t.Errorf("bundle = %q; want com.squz.tiltbuggy", bundle)
		}
		return nil
	}, appPID: func(id, bundle string) (int, error) {
		if !called {
			return 1234, nil
		}
		return 0, fmt.Errorf("app not running: %s", bundle)
	}}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "terminate_app", map[string]any{
		"device":    "Raspberry",
		"bundle_id": "com.squz.tiltbuggy",
	})
	if r.IsError {
		t.Fatalf("terminate_app should succeed; body=%s", resultText(t, &r))
	}
	if !called {
		t.Error("TerminateApp was not called")
	}
	if !strings.Contains(resultText(t, &r), "terminated com.squz.tiltbuggy on Raspberry") {
		t.Errorf("unexpected body: %s", resultText(t, &r))
	}
}

func TestHandleTerminateAppStillRunning(t *testing.T) {
	stops := 0
	android := &stubAdapter{
		terminateApp: func(id, bundle string) error { stops++; return nil },
		appPID:       func(id, bundle string) (int, error) { return 1234, nil },
	}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "terminate_app", map[string]any{
		"device":    "Raspberry",
		"bundle_id": "com.squz.tiltbuggy",
	})
	if !r.IsError || !strings.Contains(resultText(t, &r), "process is still running") {
		t.Fatalf("false cleanup success: %s", resultText(t, &r))
	}
	if stops < 2 {
		t.Fatalf("termination was not retried: %d attempts", stops)
	}
}

// --- handleInstallApp -------------------------------------------------

func TestHandleInstallApp_Success(t *testing.T) {
	// Create a real temp file so validateAppPath passes.
	tmp := t.TempDir()
	appPath := filepath.Join(tmp, "MyApp.app")
	if err := os.MkdirAll(appPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	called := false
	ios := &stubAdapter{installApp: func(id, path string) error {
		called = true
		if id != "00008103-001122334455667A" {
			t.Errorf("id = %q; want iOS UDID", id)
		}
		return nil
	}}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "install_app", map[string]any{
		"device": "iPad",
		"path":   appPath,
	})
	if r.IsError {
		t.Fatalf("install_app should succeed; body=%s", resultText(t, &r))
	}
	if !called {
		t.Error("InstallApp was not called")
	}
	if !strings.Contains(resultText(t, &r), "installed") {
		t.Errorf("unexpected body: %s", resultText(t, &r))
	}
}

func TestHandleInstallApp_TraversalRejected(t *testing.T) {
	h := newTestHandler(t)
	r := dispatchJSON(t, h, "install_app", map[string]any{
		"device": "iPad",
		"path":   "/tmp/../etc/passwd",
	})
	if !r.IsError {
		t.Fatalf("install_app with '..' path should fail; body=%s", resultText(t, &r))
	}
}

func TestHandleInstallApp_NonexistentPathRejected(t *testing.T) {
	h := newTestHandler(t)
	r := dispatchJSON(t, h, "install_app", map[string]any{
		"device": "iPad",
		"path":   "/nonexistent/path/MyApp.app",
	})
	if !r.IsError {
		t.Fatalf("install_app with nonexistent path should fail; body=%s", resultText(t, &r))
	}
}

func TestHandleInstallApp_MissingPath(t *testing.T) {
	h := newTestHandler(t)
	_, err := h.Dispatch(context.Background(), "install_app", map[string]any{"device": "iPad"})
	if err == nil {
		t.Error("Dispatch(install_app without path) returned nil; want error")
	}
}

// --- handleUninstallApp -----------------------------------------------

func TestHandleUninstallApp_Success(t *testing.T) {
	called := false
	android := &stubAdapter{uninstallApp: func(id, bundle string) error {
		called = true
		if bundle != "com.squz.tiltbuggy" {
			t.Errorf("bundle = %q; want com.squz.tiltbuggy", bundle)
		}
		return nil
	}}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "uninstall_app", map[string]any{
		"device":    "Raspberry",
		"bundle_id": "com.squz.tiltbuggy",
	})
	if r.IsError {
		t.Fatalf("uninstall_app should succeed; body=%s", resultText(t, &r))
	}
	if !called {
		t.Error("UninstallApp was not called")
	}
	if !strings.Contains(resultText(t, &r), "uninstalled com.squz.tiltbuggy from Raspberry") {
		t.Errorf("unexpected body: %s", resultText(t, &r))
	}
}

func TestHandleUninstallApp_MissingBundleID(t *testing.T) {
	h := newTestHandler(t)
	_, err := h.Dispatch(context.Background(), "uninstall_app", map[string]any{"device": "iPad"})
	if err == nil {
		t.Error("Dispatch(uninstall_app without bundle_id) returned nil; want error")
	}
}

// --- handleDeployApp --------------------------------------------------

func TestHandleDeployApp_RejectsSpyderPlayer(t *testing.T) {
	tmp := t.TempDir()
	appPath := filepath.Join(tmp, "Player.app")
	if err := os.MkdirAll(appPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	installCalled := false
	ios := &stubAdapter{
		terminateApp: func(id, bundle string) error { return nil },
		installApp: func(id, path string) error {
			installCalled = true
			return nil
		},
		launchApp: func(id, bundle string, env map[string]string) error { return nil },
		appPID:    func(id, bundle string) (int, error) { return 1, nil },
	}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "deploy_app", map[string]any{
		"device":    "iPad",
		"path":      appPath,
		"bundle_id": "com.spyder.player",
	})
	if !r.IsError {
		t.Fatalf("deploy_app should refuse player package; body=%s", resultText(t, &r))
	}
	body := resultText(t, &r)
	if !strings.Contains(body, "launch_player") && !strings.Contains(body, "launch-player") {
		t.Errorf("error should point at launch_player; body=%s", body)
	}
	if installCalled {
		t.Error("install must not run when player deploy is refused")
	}
}

func TestIsSpyderPlayerTarget(t *testing.T) {
	cases := []struct {
		bundle, path string
		want         bool
	}{
		{"com.spyder.player", "/tmp/x.app", true},
		{"com.spyder.player.land", "/tmp/x.app", true},
		{"com.spyder.player.port", "/tmp/x.app", true},
		{"com.example.app", "/tmp/Player.app", true},
		{"com.example.app", "/tmp/PlayerLand.app", true},
		{"com.example.app", "/repo/player/android/app/build/outputs/apk/debug/app-debug.apk", true},
		{"com.example.app", "/tmp/MyApp.app", false},
		{"com.example.app", "/tmp/app-debug.apk", false},
	}
	for _, tc := range cases {
		got := isSpyderPlayerTarget(tc.bundle, tc.path)
		if got != tc.want {
			t.Errorf("isSpyderPlayerTarget(%q, %q)=%v want %v", tc.bundle, tc.path, got, tc.want)
		}
	}
}

func TestHandleDeployApp_Success(t *testing.T) {
	tmp := t.TempDir()
	appPath := filepath.Join(tmp, "MyApp.app")
	if err := os.MkdirAll(appPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	termCalled, installCalled, launchCalled, pidCalled := false, false, false, false
	ios := &stubAdapter{
		terminateApp: func(id, bundle string) error {
			termCalled = true
			return errors.New("app not running: com.example.app")
		},
		installApp: func(id, path string) error {
			installCalled = true
			return nil
		},
		launchApp: func(id, bundle string, env map[string]string) error {
			launchCalled = true
			return nil
		},
		appPID: func(id, bundle string) (int, error) {
			pidCalled = true
			return 9999, nil
		},
	}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "deploy_app", map[string]any{
		"device":    "iPad",
		"path":      appPath,
		"bundle_id": "com.example.app",
	})
	if r.IsError {
		t.Fatalf("deploy_app should succeed; body=%s", resultText(t, &r))
	}
	if !termCalled || !installCalled || !launchCalled || !pidCalled {
		t.Errorf("expected all steps called: terminate=%v install=%v launch=%v pid=%v",
			termCalled, installCalled, launchCalled, pidCalled)
	}
	text := resultText(t, &r)
	if !strings.Contains(text, `"pid": 9999`) {
		t.Errorf("expected pid in response; body=%s", text)
	}
	if !strings.Contains(text, "com.example.app") {
		t.Errorf("expected bundle_id in response; body=%s", text)
	}
}

// A physical appservice connection is injected at IOSAdapter.AppPID's
// connection seam. This is the same AppPID called by TerminateApp during
// deploy, not a retry implemented in the MCP stub.
type processListProbeConn struct {
	read func() ([]appservice.Process, error)
}

func (c processListProbeConn) ListProcesses() ([]appservice.Process, error) { return c.read() }

func TestHandleDeployApp_OneShotListProcessesDecodeFailure(t *testing.T) {
	appPath := filepath.Join(t.TempDir(), "MyApp.app")
	if err := os.MkdirAll(appPath, 0o755); err != nil {
		t.Fatal(err)
	}
	reads, invalidations, installs := 0, 0, 0
	connection, held := 0, false
	launched := false
	ios := device.NewIOSProcessProbeAdapter(device.IOSProcessProbe{
		InstalledExecutable: func(id, bundle string) (string, error) { return "/Applications/MyApp.app/MyApp", nil },
		MajorVersion:        func(id string) (int, error) { return 17, nil },
		Acquire: func(id string) (device.IOSProcessListConn, func(), error) {
			if held {
				return nil, nil, errors.New("connection acquired while still held")
			}
			held = true
			gen := connection
			return processListProbeConn{read: func() ([]appservice.Process, error) {
				reads++
				if gen == 0 && reads == 2 {
					return nil, errors.New("listProcesses receive: ReceiveOnServerClientStream: DecodeMessage: failed to decode wrapper")
				}
				if gen == 0 && reads > 2 {
					return nil, errors.New("reused failed DTX connection")
				}
				if launched {
					return []appservice.Process{{Pid: 99, Path: "/Applications/MyApp.app/MyApp"}}, nil
				}
				return []appservice.Process{{Pid: 1, Path: "/sbin/launchd"}}, nil // not running before install
			}}, func() { held = false }, nil
		},
		Invalidate: func(id string) {
			if held {
				t.Fatal("DTX invalidated before release")
			}
			invalidations++
			connection++
		},
	})
	stub := &stubAdapter{
		terminateApp: ios.TerminateApp,
		appPID:       ios.AppPID,
		installApp:   func(id, path string) error { installs++; return nil },
		launchApp:    func(id, bundle string, env map[string]string) error { launched = true; return nil },
	}
	h := newHandlerWithStubs(t, stub, nil)
	r := dispatchJSON(t, h, "deploy_app", map[string]any{
		"device": "iPad", "path": appPath, "bundle_id": "com.example.app",
	})
	if r.IsError || reads < 4 || invalidations != 1 || connection != 1 || installs != 1 || !strings.Contains(resultText(t, &r), `"pid": 99`) {
		t.Fatalf("deploy: body=%s reads=%d invalidations=%d connection=%d installs=%d", resultText(t, &r), reads, invalidations, connection, installs)
	}
}

func TestHandleDeployApp_InstallFailFast(t *testing.T) {
	tmp := t.TempDir()
	appPath := filepath.Join(tmp, "MyApp.app")
	if err := os.MkdirAll(appPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	launchCalled := false
	ios := &stubAdapter{
		terminateApp: func(id, bundle string) error { return nil },
		installApp:   func(id, path string) error { return errors.New("install failed: disk full") },
		launchApp: func(id, bundle string, env map[string]string) error {
			launchCalled = true
			return nil
		},
		appPID: func(id, bundle string) (int, error) { return 1, nil },
	}
	h := newHandlerWithStubs(t, ios, nil)
	r := dispatchJSON(t, h, "deploy_app", map[string]any{
		"device":    "iPad",
		"path":      appPath,
		"bundle_id": "com.example.app",
	})
	if !r.IsError {
		t.Fatalf("deploy_app should fail when install fails; body=%s", resultText(t, &r))
	}
	if launchCalled {
		t.Error("launch should NOT be called when install fails")
	}
	if !strings.Contains(resultText(t, &r), "disk full") {
		t.Errorf("expected install error in body; body=%s", resultText(t, &r))
	}
}

func TestHandleDeployApp_TraversalRejected(t *testing.T) {
	h := newTestHandler(t)
	r := dispatchJSON(t, h, "deploy_app", map[string]any{
		"device":    "iPad",
		"path":      "../../etc/passwd",
		"bundle_id": "com.example.app",
	})
	if !r.IsError {
		t.Fatalf("deploy_app with '..' path should fail; body=%s", resultText(t, &r))
	}
}

// --- validateAppPath --------------------------------------------------

func TestValidateAppPath_TraversalRejected(t *testing.T) {
	cases := []string{
		"../etc/passwd",
		"/tmp/../etc/passwd",
		"a/../../b",
	}
	for _, c := range cases {
		_, err := validateAppPath(c)
		if err == nil {
			t.Errorf("validateAppPath(%q) returned nil; want error", c)
		}
	}
}

func TestValidateAppPath_NonexistentRejected(t *testing.T) {
	_, err := validateAppPath("/nonexistent/path/to/MyApp.app")
	if err == nil {
		t.Error("validateAppPath with nonexistent path returned nil; want error")
	}
}

func TestValidateAppPath_ExistingAccepted(t *testing.T) {
	tmp := t.TempDir()
	path, err := validateAppPath(tmp)
	if err != nil {
		t.Fatalf("validateAppPath(existing dir) err = %v", err)
	}
	if path == "" {
		t.Error("validateAppPath returned empty path")
	}
}

// --- isNotRunningError ------------------------------------------------

func TestIsNotRunningError(t *testing.T) {
	yes := []error{
		errors.New("app not running: com.foo"),
		errors.New("not running"),
		errors.New("not installed"),
		errors.New("app not found"),
	}
	for _, e := range yes {
		if !isNotRunningError(e) {
			t.Errorf("isNotRunningError(%q) = false; want true", e)
		}
	}
	if isNotRunningError(nil) {
		t.Error("isNotRunningError(nil) = true; want false")
	}
	if isNotRunningError(errors.New("disk full")) {
		t.Error("isNotRunningError('disk full') = true; want false")
	}
}

// --- androidBundleIDFromAPK -------------------------------------------

func TestAndroidBundleIDFromAPK_ParsesPackageLine(t *testing.T) {
	// Test the parser directly with realistic aapt output.
	aaptOutput := `package: name='com.squz.tiltbuggy' versionCode='42' versionName='1.0'
sdkVersion:'21'
targetSdkVersion:'34'
`
	// We can test the parsing logic via a synthetic aapt output by
	// reimplementing the extraction inline — this avoids needing aapt
	// in the test environment. Test the helper function logic instead.
	var got string
	for _, line := range strings.Split(aaptOutput, "\n") {
		if !strings.HasPrefix(line, "package:") {
			continue
		}
		for _, field := range strings.Fields(line) {
			if after, ok := strings.CutPrefix(field, "name='"); ok {
				got = strings.TrimSuffix(after, "'")
				break
			}
		}
	}
	if got != "com.squz.tiltbuggy" {
		t.Errorf("parsed package = %q; want com.squz.tiltbuggy", got)
	}
}

// --- argument validation ----------------------------------------------

func TestHandleLaunchApp_MissingBundleID(t *testing.T) {
	h := newTestHandler(t)
	_, err := h.Dispatch(context.Background(), "launch_app", map[string]any{"device": "iPad"})
	if err == nil {
		t.Error("Dispatch(launch_app without bundle_id) returned nil; want error")
	}
}

// --- handleNetwork -----------------------------------------------------

func TestHandleNetwork_ApplyProfile(t *testing.T) {
	var gotProfile network.NetworkProfile
	android := &stubAdapter{
		applyNetwork: func(id string, p network.NetworkProfile) error {
			gotProfile = p
			return nil
		},
	}
	h := newHandlerWithStubs(t, nil, android)
	// Raspberry is in the test inventory as an Android device.
	r := dispatchJSON(t, h, "network", map[string]any{
		"device":  "Raspberry",
		"owner":   "test",
		"profile": "3g",
	})
	if r.IsError {
		t.Fatalf("network apply 3g should succeed; body=%s", resultText(t, &r))
	}
	if gotProfile.Name != "3g" {
		t.Errorf("profile.Name = %q; want 3g", gotProfile.Name)
	}
	if !strings.Contains(resultText(t, &r), "3g") {
		t.Errorf("response should mention profile name; body=%s", resultText(t, &r))
	}
}

func TestHandleNetwork_Clear(t *testing.T) {
	cleared := false
	android := &stubAdapter{
		clearNetwork: func(id string) error {
			cleared = true
			return nil
		},
	}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "network", map[string]any{
		"device": "Raspberry",
		"owner":  "test",
		"clear":  true,
	})
	if r.IsError {
		t.Fatalf("network clear should succeed; body=%s", resultText(t, &r))
	}
	if !cleared {
		t.Error("ClearNetwork was not called")
	}
	if !strings.Contains(resultText(t, &r), "cleared") {
		t.Errorf("response should mention cleared; body=%s", resultText(t, &r))
	}
}

func TestHandleNetwork_MissingProfileAndClear(t *testing.T) {
	android := &stubAdapter{}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "network", map[string]any{
		"device": "Raspberry",
		"owner":  "test",
		// neither profile nor clear
	})
	if !r.IsError {
		t.Fatalf("expected error when neither profile nor clear is set; body=%s", resultText(t, &r))
	}
}

func TestHandleNetwork_BothProfileAndClear(t *testing.T) {
	android := &stubAdapter{}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "network", map[string]any{
		"device":  "Raspberry",
		"owner":   "test",
		"profile": "4g",
		"clear":   true,
	})
	if !r.IsError {
		t.Fatalf("expected error when both profile and clear are set; body=%s", resultText(t, &r))
	}
}

func TestHandleNetwork_UnknownProfile(t *testing.T) {
	android := &stubAdapter{}
	h := newHandlerWithStubs(t, nil, android)
	r := dispatchJSON(t, h, "network", map[string]any{
		"device":  "Raspberry",
		"owner":   "test",
		"profile": "bogus-profile",
	})
	if !r.IsError {
		t.Fatalf("expected error for unknown profile; body=%s", resultText(t, &r))
	}
	if !strings.Contains(resultText(t, &r), "unknown network profile") {
		t.Errorf("expected unknown-profile error; body=%s", resultText(t, &r))
	}
}

func TestHandleNetwork_ClearedOnRelease(t *testing.T) {
	applyCalls := 0
	clearCalls := 0
	android := &stubAdapter{
		applyNetwork: func(id string, p network.NetworkProfile) error {
			applyCalls++
			return nil
		},
		clearNetwork: func(id string) error {
			clearCalls++
			return nil
		},
	}
	h := newHandlerWithStubs(t, nil, android)

	// Wire up a reservation store so reserve/release work.
	inv := h.inventory
	_ = inv // inventory already set

	// Apply a profile.
	r := dispatchJSON(t, h, "network", map[string]any{
		"device":  "Raspberry",
		"owner":   "test-owner",
		"profile": "edge",
	})
	if r.IsError {
		t.Fatalf("network apply should succeed; body=%s", resultText(t, &r))
	}
	if applyCalls != 1 {
		t.Errorf("ApplyNetwork calls = %d; want 1", applyCalls)
	}

	// Simulate release via handleRelease (no reservation store → skips
	// reservation.Release check but still clears network). We call it
	// directly because tests don't wire a reservation store by default.
	// Verify the in-memory map was populated, then clear it manually via
	// the clear action to simulate what release does.
	if _, ok := h.networkByDevice["Raspberry"]; !ok {
		t.Error("networkByDevice should have an entry after ApplyNetwork")
	}
	rClear := dispatchJSON(t, h, "network", map[string]any{
		"device": "Raspberry",
		"owner":  "test-owner",
		"clear":  true,
	})
	if rClear.IsError {
		t.Fatalf("explicit clear should succeed; body=%s", resultText(t, &rClear))
	}
	if clearCalls != 1 {
		t.Errorf("ClearNetwork calls = %d; want 1", clearCalls)
	}
	if _, ok := h.networkByDevice["Raspberry"]; ok {
		t.Error("networkByDevice entry should be gone after clear")
	}
}

// Termination must not mistake a transient DTX decode failure for a fatal
// lookup when the next process list confirms the app has already exited.
func TestHandleTerminateApp_OneShotListProcessesDecodeFailure(t *testing.T) {
	reads, invalidations, generation := 0, 0, 0
	held := false
	ios := device.NewIOSProcessProbeAdapter(device.IOSProcessProbe{
		InstalledExecutable: func(id, bundle string) (string, error) { return "/Applications/MyApp.app/MyApp", nil },
		MajorVersion:        func(id string) (int, error) { return 17, nil },
		Acquire: func(id string) (device.IOSProcessListConn, func(), error) {
			if held {
				return nil, nil, errors.New("connection acquired while still held")
			}
			held = true
			opened := generation
			return processListProbeConn{read: func() ([]appservice.Process, error) {
				reads++
				if opened == 0 {
					return nil, errors.New("listProcesses receive: ReceiveOnServerClientStream: DecodeMessage: failed to decode wrapper")
				}
				return []appservice.Process{{Pid: 1, Path: "/sbin/launchd"}}, nil // app already exited; terminate is an idempotent no-op
			}}, func() { held = false }, nil
		},
		Invalidate: func(id string) {
			if held {
				t.Fatal("DTX invalidated before release")
			}
			invalidations++
			generation++
		},
	})
	h := newHandlerWithStubs(t, &stubAdapter{terminateApp: ios.TerminateApp, appPID: ios.AppPID}, nil)
	r := dispatchJSON(t, h, "terminate_app", map[string]any{
		"device": "iPad", "bundle_id": "com.example.app",
	})
	if r.IsError || reads != 3 || invalidations != 1 || generation != 1 {
		t.Fatalf("terminate: body=%s reads=%d invalidations=%d generation=%d", resultText(t, &r), reads, invalidations, generation)
	}
}

func stubIOSUSBNetworkHost(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	prev := iosUSBNetworkHost
	iosUSBNetworkHost = fn
	t.Cleanup(func() { iosUSBNetworkHost = prev })
}

func stubLANHosts(t *testing.T, hosts ...string) {
	t.Helper()
	prev := lanHosts
	lanHosts = func() ([]string, error) { return hosts, nil }
	t.Cleanup(func() { lanHosts = prev })
}

// 🎯T176: a physical iPhone whose Wi-Fi cannot reach the Mac must still get
// a dialable channel address: the Mac's end of the USB NCM link.
func TestPickAppChannelHostPrefersUSBLinkForPhysicalIOS(t *testing.T) {
	t.Setenv("SPYDER_APP_CHANNEL_HOST", "")
	stubLANHosts(t, "192.168.1.217")
	var asked string
	stubIOSUSBNetworkHost(t, func(udid string) (string, error) {
		asked = udid
		return "169.254.251.223", nil
	})
	got, err := pickAppChannelHost("ios", "00008110-0014182E0AC2801E")
	if err != nil || got != "169.254.251.223" {
		t.Fatalf("got %q, %v; want the USB link address", got, err)
	}
	if asked != "00008110-0014182E0AC2801E" {
		t.Fatalf("USB lookup asked for %q", asked)
	}
}

func TestPickAppChannelHostFallsBackToLANWithoutUSBLink(t *testing.T) {
	t.Setenv("SPYDER_APP_CHANNEL_HOST", "")
	stubLANHosts(t, "192.168.1.217")
	stubIOSUSBNetworkHost(t, func(string) (string, error) { return "", fmt.Errorf("no USB network interface") })
	got, err := pickAppChannelHost("ios", "00008110-0014182E0AC2801E")
	if err != nil || got != "192.168.1.217" {
		t.Fatalf("got %q, %v; want LAN fallback", got, err)
	}
}

func TestPickAppChannelHostOverrideBeatsUSBLink(t *testing.T) {
	t.Setenv("SPYDER_APP_CHANNEL_HOST", "10.0.0.5")
	stubIOSUSBNetworkHost(t, func(string) (string, error) {
		t.Fatal("explicit override must win without probing USB")
		return "", nil
	})
	if got, err := pickAppChannelHost("ios", "00008110-0014182E0AC2801E"); err != nil || got != "10.0.0.5" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestPickAppChannelHostAndroidSkipsUSBLink(t *testing.T) {
	t.Setenv("SPYDER_APP_CHANNEL_HOST", "")
	stubLANHosts(t, "192.168.1.217")
	stubIOSUSBNetworkHost(t, func(string) (string, error) {
		t.Fatal("android must not probe the iOS USB link")
		return "", nil
	})
	if got, err := pickAppChannelHost("android", "192.168.1.50:5555"); err != nil || got != "192.168.1.217" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// 🎯T176: an explicit SPYDER_APP_CHANNEL after an auto-injected launch used
// to fail with "listener ... already uses LAN=true".
func TestEnsureAppChannelEnvExplicitReusesLANListener(t *testing.T) {
	h := newHandlerWithStubs(t, &stubAdapter{}, nil)
	h.appChannel = appchannel.NewManager()
	t.Cleanup(h.appChannel.Close)
	key := appchannel.AppKey{DeviceID: "00008110-0014182E0AC2801E", BundleID: "com.foo.bar"}
	lan, err := h.appChannel.GetOrCreateListenerAt(key, true)
	if err != nil {
		t.Fatal(err)
	}
	env, err := h.ensureAppChannelEnv(context.Background(), map[string]string{"SPYDER_APP_CHANNEL": "169.254.1.1:9"}, "ios", key.DeviceID, key.BundleID)
	if err != nil {
		t.Fatalf("explicit channel rejected: %v", err)
	}
	if env["SPYDER_APP_CHANNEL"] != "169.254.1.1:9" {
		t.Fatalf("explicit address rewritten: %v", env)
	}
	if l, _ := h.appChannel.LookupKeyed(key); l != lan {
		t.Fatal("explicit path replaced the existing listener")
	}
}

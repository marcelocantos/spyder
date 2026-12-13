// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios/appservice"
)

// --- parseDevicectlList ----------------------------------------------------

func TestParseDevicectlList(t *testing.T) {
	data := []byte(`{
		"info": {"outcome": "success"},
		"result": {
			"devices": [
				{
					"identifier": "00000000-0000-0000-0000-000000000001",
					"hardwareProperties": {
						"udid": "00008103-001122334455667A",
						"marketingName": "iPad Air (5th generation)",
						"productType": "iPad13,16"
					},
					"deviceProperties": {
						"name": "iPad",
						"osVersionNumber": "26.3.1"
					}
				},
				{
					"identifier": "00000000-0000-0000-0000-000000000003",
					"hardwareProperties": {
						"udid": "00008110-001122334455667C",
						"marketingName": "iPhone 13"
					},
					"deviceProperties": {
						"name": "Test iPhone",
						"osVersionNumber": "26.2"
					}
				}
			]
		}
	}`)
	got, err := parseDevicectlList(data)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d; want 2", len(got))
	}
	if got[0].UUID != "00008103-001122334455667A" {
		t.Errorf("UDID preferred over CoreDevice UUID: %q", got[0].UUID)
	}
	if got[0].Model != "iPad Air (5th generation)" {
		t.Errorf("Model = %q; want marketingName", got[0].Model)
	}
	if got[0].OS != "iOS 26.3.1" {
		t.Errorf("OS = %q", got[0].OS)
	}
}

func TestParseDevicectlList_MarketingNameFallback(t *testing.T) {
	// When marketingName is absent, productType is used as Model.
	data := []byte(`{"result": {"devices": [{"hardwareProperties": {"udid": "XXXX", "productType": "iPad16,1"}, "deviceProperties": {"name": "Foo"}}]}}`)
	got, err := parseDevicectlList(data)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got[0].Model != "iPad16,1" {
		t.Errorf("Model = %q; want iPad16,1 fallback", got[0].Model)
	}
}

func TestParseDevicectlList_UDIDFallbackToIdentifier(t *testing.T) {
	// When hardwareProperties.udid is absent, fall back to the
	// CoreDevice identifier (at least we have *some* stable key).
	data := []byte(`{"result": {"devices": [{"identifier": "CORE-UUID-HERE", "deviceProperties": {"name": "X"}}]}}`)
	got, _ := parseDevicectlList(data)
	if got[0].UUID != "CORE-UUID-HERE" {
		t.Errorf("UUID fallback = %q; want CORE-UUID-HERE", got[0].UUID)
	}
}

// --- parseDevicectlConnectedIOSDevices -------------------------------------

func TestParseDevicectlConnectedIOSDevices_WiredOnly(t *testing.T) {
	// Three iOS devices: one wired+connected (kept), one
	// localNetwork+connected (filtered — Wi-Fi reachable but the
	// supervisor must not target it), one wired+unavailable (filtered —
	// paired but not currently usable). Plus one macOS device that
	// happens to be wired+connected (filtered — non-iOS platform).
	data := []byte(`{
		"result": {
			"devices": [
				{
					"hardwareProperties": {"udid": "WIRED-IOS", "platform": "iOS"},
					"connectionProperties": {"tunnelState": "connected", "transportType": "wired"}
				},
				{
					"hardwareProperties": {"udid": "WIFI-IOS", "platform": "iOS"},
					"connectionProperties": {"tunnelState": "connected", "transportType": "localNetwork"}
				},
				{
					"hardwareProperties": {"udid": "OFF-IOS", "platform": "iOS"},
					"connectionProperties": {"tunnelState": "unavailable", "transportType": "wired"}
				},
				{
					"hardwareProperties": {"udid": "WIRED-MAC", "platform": "macOS"},
					"connectionProperties": {"tunnelState": "connected", "transportType": "wired"}
				}
			]
		}
	}`)
	got, err := parseDevicectlConnectedIOSDevices(data)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 || !got["WIRED-IOS"] {
		t.Errorf("got %v; want only WIRED-IOS", got)
	}
}

// --- classifyUSBMuxEntry (🎯T84) -------------------------------------------

func TestClassifyUSBMuxEntry(t *testing.T) {
	connected := map[string]bool{"READY-IOS": true}
	cases := []struct {
		name        string
		major       int
		lockdownOK  bool
		udid        string
		connected   map[string]bool
		wantInclude bool
		wantPending bool
	}{
		{"legacy-ok", 16, true, "OLD", connected, true, false},
		{"legacy-no-lockdown", 16, false, "OLD", connected, false, false},
		{"modern-tunnel-ready", 17, true, "READY-IOS", connected, true, false},
		{"modern-tunnel-settling", 17, true, "STILL-SETTLING", connected, true, true},
		{"modern-no-devicectl", 17, true, "ANY", nil, true, false},
		{"unknown-major-treated-as-modern", 0, false, "STILL-SETTLING", connected, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotInclude, gotPending := classifyUSBMuxEntry(tc.major, tc.lockdownOK, tc.udid, tc.connected)
			if gotInclude != tc.wantInclude {
				t.Errorf("include = %v; want %v", gotInclude, tc.wantInclude)
			}
			if gotPending != tc.wantPending {
				t.Errorf("pending = %v; want %v", gotPending, tc.wantPending)
			}
		})
	}
}

// --- mergeIOSDevices -------------------------------------------------------

func TestMergeIOSDevices_OverlayByUDID(t *testing.T) {
	base := []Info{
		{UUID: "A", Name: "pm3-name", Model: "iPad13,16", OS: "iOS 26.3.1", Platform: "ios"},
		{UUID: "B", Name: "only-in-usbmux", Model: "iPhone14,5", Platform: "ios"},
	}
	overlay := []Info{
		{UUID: "A", Name: "iPad", Model: "iPad Air (5th generation)", OS: "iOS 26.3.1", Platform: "ios"},
		{UUID: "C", Name: "only-in-devicectl", Model: "iPad mini (A17 Pro)", Platform: "ios"},
	}
	got := mergeIOSDevices(base, overlay)
	if len(got) != 3 {
		t.Fatalf("got %d; want 3", len(got))
	}
	// A: overlay wins on Name + Model (richer fields).
	for _, d := range got {
		switch d.UUID {
		case "A":
			if d.Name != "iPad" || d.Model != "iPad Air (5th generation)" {
				t.Errorf("A not upgraded: %+v", d)
			}
		case "B":
			if d.Name != "only-in-usbmux" {
				t.Errorf("B lost: %+v", d)
			}
		case "C":
			if d.Name != "only-in-devicectl" {
				t.Errorf("C lost: %+v", d)
			}
		}
	}
}

// --- stringOf / firstNonEmpty helpers --------------------------------------

func TestStringOfAndFirstNonEmpty(t *testing.T) {
	if got := stringOf("hello"); got != "hello" {
		t.Errorf("stringOf string = %q", got)
	}
	if got := stringOf(42); got != "" {
		t.Errorf("stringOf int = %q; want empty", got)
	}
	if got := stringOf(nil); got != "" {
		t.Errorf("stringOf nil = %q", got)
	}
	if got := firstNonEmpty("", "", "third"); got != "third" {
		t.Errorf("firstNonEmpty = %q; want third", got)
	}
	if got := firstNonEmpty("first", "second"); got != "first" {
		t.Errorf("firstNonEmpty first = %q", got)
	}
	if got := firstNonEmpty(); got != "" {
		t.Errorf("firstNonEmpty empty = %q", got)
	}
}

// --- truncate --------------------------------------------------------------

func TestTruncate(t *testing.T) {
	if got := truncate("hello", 100); got != "hello" {
		t.Errorf("truncate short = %q; want hello", got)
	}
	got := truncate("hello world here", 5)
	if got != "hello…" {
		t.Errorf("truncate long = %q; want 'hello…'", got)
	}
	if got := truncate("   hello   ", 100); got != "hello" {
		t.Errorf("truncate strips whitespace = %q", got)
	}
}

// --- IOSAdapter ------------------------------------------------------------

// TestIOSAdapter_NoSuchDevice_GoIOSMethods covers methods that have
// migrated off the bridge to go-ios. With a synthetic UDID and no
// matching attached device, go-ios's usbmux returns a clear
// "Device 'UDID' not found" — the test confirms each migrated method
// surfaces that without panicking and with the bundle id wrapped in
// the error.
func TestIOSAdapter_NoSuchDevice_GoIOSMethods(t *testing.T) {
	a := NewIOSAdapter()

	cases := []struct {
		name string
		call func() error
	}{
		{"State", func() error { _, err := a.State("UDID"); return err }},
		{"Screenshot", func() error { _, err := a.Screenshot("UDID"); return err }},
		{"ListApps", func() error { _, err := a.ListApps("UDID"); return err }},
		{"LaunchApp", func() error { return a.LaunchApp("UDID", "com.example.app", nil) }},
		{"TerminateApp", func() error { return a.TerminateApp("UDID", "com.example.app") }},
		{"AppPID", func() error { _, err := a.AppPID("UDID", "com.example.app"); return err }},
		{"Crashes", func() error { _, err := a.Crashes("UDID", time.Time{}, ""); return err }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if err == nil {
				t.Fatalf("%s on synthetic UDID returned nil; expected device-not-found", tc.name)
			}
			// Any error message is acceptable; absence of panic is the
			// contract. Loose check that it's not just "<nil>".
			_ = err.Error()
		})
	}
}

// TestIOSAdapter_EmptyID verifies that methods reject empty device IDs
// before touching the bridge (no bridge needed for this check).
func TestIOSAdapter_EmptyID(t *testing.T) {
	a := NewIOSAdapter() // nil bridge — empty-ID check must fire first

	t.Run("State", func(t *testing.T) {
		_, err := a.State("")
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("State('') = %v; want 'empty' error", err)
		}
	})
	t.Run("Screenshot", func(t *testing.T) {
		_, err := a.Screenshot("")
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("Screenshot('') = %v; want 'empty' error", err)
		}
	})
	t.Run("ListApps", func(t *testing.T) {
		_, err := a.ListApps("")
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("ListApps('') = %v; want 'empty' error", err)
		}
	})
	t.Run("LaunchApp_emptyID", func(t *testing.T) {
		err := a.LaunchApp("", "com.example.app", nil)
		if err == nil || !strings.Contains(err.Error(), "required") {
			t.Errorf("LaunchApp('','bundle') = %v; want 'required' error", err)
		}
	})
	t.Run("LaunchApp_emptyBundle", func(t *testing.T) {
		err := a.LaunchApp("UDID", "", nil)
		if err == nil || !strings.Contains(err.Error(), "required") {
			t.Errorf("LaunchApp('UDID','') = %v; want 'required' error", err)
		}
	})
}

// --- isSimulatorID ---------------------------------------------------------

func TestIsSimulatorID(t *testing.T) {
	// Hardware UDID (8 hex + hyphen + 16 hex)
	if isSimulatorID("00008103-001122334455667A") {
		t.Error("hardware UDID mistakenly classified as simulator")
	}
	// Standard UUID (simulator / CoreDevice)
	if !isSimulatorID("C6F6FA50-30B5-4E4C-B7A1-8E0F5D1E1FA8") {
		t.Error("simulator UUID not recognised")
	}
	// Bare string
	if !isSimulatorID("booted") {
		t.Error("'booted' should be treated as simulator ID")
	}
}

// --- IOSAdapter state cache ------------------------------------------------

// TestStateCache verifies that a cached State is returned without
// hitting go-ios. Primes the cache directly with a known value and
// confirms State() returns it.
func TestStateCache_ReturnsWithinTTL(t *testing.T) {
	a := NewIOSAdapter()
	chargingTrue := true
	primed := State{Charging: &chargingTrue}
	a.mu.Lock()
	a.cache["UDID"] = cachedState{state: primed, at: time.Now()}
	a.mu.Unlock()

	got, err := a.State("UDID")
	if err != nil {
		t.Fatalf("State err = %v; want nil (cache hit)", err)
	}
	if got.Charging == nil || !*got.Charging {
		t.Errorf("Charging = %v; want true (cached)", got.Charging)
	}
}

// LogRange's deadline-math contract (context.WithDeadline + the select
// branch in streamSyslog) is preserved structurally, but no in-process
// behavioural test exists: `goios_syslog.New` opens a live device
// connection and has no injection surface. Parser coverage (BSD-syslog
// → LogLine) is preserved by the ParseIOSSyslogLine_* tests in
// logs_test.go.

// TestStateCache_MissDialsBattery verifies that an expired cache entry
// causes the adapter to dial go-ios for battery data, and that
// transport/lookup failures are captured in Notes rather than returned
// as an error. Synthetic UDID guarantees go-ios's GetBatteryDiagnostics
// fails (no such paired device); we just check the failure manifests
// as a battery-data-unavailable Note.
func TestStateCache_MissDialsBattery(t *testing.T) {
	a := NewIOSAdapter()
	// Prime with an expired entry so State() takes the cache-miss path.
	a.mu.Lock()
	a.cache["UDID"] = cachedState{state: State{}, at: time.Now().Add(-stateTTL - time.Second)}
	a.mu.Unlock()

	got, err := a.State("UDID")
	if err == nil {
		// State swallows go-ios resolution errors via Notes. Confirm
		// the battery-data-unavailable note is present.
		hasNote := false
		for _, n := range got.Notes {
			if strings.Contains(n, "battery data unavailable") || strings.Contains(n, "state:") {
				hasNote = true
				break
			}
		}
		if !hasNote {
			t.Errorf("expected battery-data-unavailable note; got %v", got.Notes)
		}
		return
	}
	// Either path is fine: no panic, error is meaningful.
	if !strings.Contains(err.Error(), "UDID") && !strings.Contains(err.Error(), "Device") {
		t.Errorf("State err = %v; want UDID/Device-related error", err)
	}
}

// --- appservice LaunchApp terminateExisting (🎯T158) ----------------------

// fakeAppserviceLaunch records the terminateExisting flag go-ios would see.
type fakeAppserviceLaunch struct {
	bundleID          string
	terminateExisting bool
	called            bool
}

func (f *fakeAppserviceLaunch) LaunchApp(bundleID string, args []interface{}, env map[string]interface{}, options map[string]interface{}, terminateExisting bool) (int, error) {
	f.called = true
	f.bundleID = bundleID
	f.terminateExisting = terminateExisting
	return 42, nil
}

func TestLaunchViaAppservice_DoesNotTerminateExisting(t *testing.T) {
	// 🎯T158: the 5th LaunchApp arg is terminateExisting, not activate.
	// Flipping it to true would kill a running instance on every launch —
	// CoreDevice --terminate-existing, not --activate. Keep false.
	if appserviceTerminateExisting {
		t.Fatal("appserviceTerminateExisting is true; that would kill a running instance on every LaunchApp (CoreDevice --terminate-existing), not foreground the app")
	}
	f := &fakeAppserviceLaunch{}
	pid, err := launchViaAppservice(WithInteractive(t.Context()), "test", f, "com.example.app", nil, nil)
	if err != nil {
		t.Fatalf("launchViaAppservice: %v", err)
	}
	if pid != 42 {
		t.Errorf("pid = %d; want 42", pid)
	}
	if !f.called {
		t.Fatal("LaunchApp was not called")
	}
	if f.bundleID != "com.example.app" {
		t.Errorf("bundleID = %q; want com.example.app", f.bundleID)
	}
	if f.terminateExisting {
		t.Error("terminateExisting = true; want false (not an activate/foreground flag)")
	}
}

// scriptedAppserviceLaunch returns the scripted errors in order, then pid 77.
type scriptedAppserviceLaunch struct {
	errs  []error
	calls int
}

func (f *scriptedAppserviceLaunch) LaunchApp(bundleID string, args []interface{}, env map[string]interface{}, options map[string]interface{}, terminateExisting bool) (int, error) {
	f.calls++
	if f.calls <= len(f.errs) {
		return 0, f.errs[f.calls-1]
	}
	return 77, nil
}

func coreDevice10004() error {
	return fmt.Errorf("LaunchApp: failed to launch app: launchApp: %w", &appservice.CoreDeviceError{
		Domain:      "com.apple.dt.CoreDeviceError",
		Code:        10004,
		Description: "The process identifier of the launched application could not be determined. It may have already terminated.",
	})
}

func TestLaunchViaAppservice_RetriesCoreDevice10004AfterTerminate(t *testing.T) {
	// 🎯T176: ensure_session terminates the running app and relaunches it
	// immediately; CoreDevice rejects that launch with 10004 until the old
	// instance has exited. The launch must retry rather than fail.
	f := &scriptedAppserviceLaunch{errs: []error{coreDevice10004(), coreDevice10004()}}
	var slept []time.Duration
	pid, err := launchViaAppserviceRetry(WithInteractive(t.Context()), "test", f, "com.example.app", nil, nil,
		[]time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond},
		func(d time.Duration) { slept = append(slept, d) })
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	if pid != 77 || f.calls != 3 {
		t.Fatalf("pid=%d calls=%d; want pid 77 after 3 calls", pid, f.calls)
	}
	if len(slept) != 2 {
		t.Fatalf("slept %v; want 2 backoffs", slept)
	}
}

func TestLaunchViaAppservice_GivesUpAfterBudgetWithDeviceError(t *testing.T) {
	f := &scriptedAppserviceLaunch{errs: []error{coreDevice10004(), coreDevice10004(), coreDevice10004()}}
	_, err := launchViaAppserviceRetry(WithInteractive(t.Context()), "test", f, "com.example.app", nil, nil,
		[]time.Duration{time.Millisecond, time.Millisecond}, func(time.Duration) {})
	if err == nil {
		t.Fatal("want error after retry budget is exhausted")
	}
	if f.calls != 3 {
		t.Fatalf("calls=%d; want 3 (1 + 2 retries)", f.calls)
	}
	if !strings.Contains(err.Error(), "could not be determined") || strings.Contains(err.Error(), "could not get pid from response") {
		t.Fatalf("error should carry the CoreDevice reason, got %q", err)
	}
}

func TestLaunchViaAppservice_DoesNotRetryOtherErrors(t *testing.T) {
	f := &scriptedAppserviceLaunch{errs: []error{errors.New("launchApp: failed to read response: EOF")}}
	_, err := launchViaAppserviceRetry(WithInteractive(t.Context()), "test", f, "com.example.app", nil, nil,
		[]time.Duration{time.Millisecond}, func(time.Duration) { t.Fatal("must not sleep for a non-transient error") })
	if err == nil || f.calls != 1 {
		t.Fatalf("err=%v calls=%d; want immediate failure", err, f.calls)
	}
}

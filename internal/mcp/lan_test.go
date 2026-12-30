// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/lanprobe"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/testhome"
)

// lanSerial is the Android device the test inventory calls Raspberry.
const lanSerial = "R5CR112X76K"

// lanFakeDevice answers the adb commands the LAN probe and
// wifi_reconnect issue, delivering beacons over loopback. bssid is the
// access point it reports.
type lanFakeDevice struct {
	mu    sync.Mutex
	bssid string
	calls []string
	// bounce is the phone's side of wifi_reconnect's toggle.
	bounce lanprobe.BounceFake
	// transport, when set, is the only adb transport that reaches the
	// phone now, as a phone on wireless debugging alone has.
	transport func() []string
}

var lanBeaconCmd = regexp.MustCompile(`echo (spyder-lan [0-9a-f]+);.*nc -u \S+ (\d+)`)

func (f *lanFakeDevice) adb(_ context.Context, args ...string) ([]byte, error) {
	cmd := args[len(args)-1]
	f.mu.Lock()
	f.calls = append(f.calls, cmd)
	bssid := f.bssid
	f.mu.Unlock()
	if f.transport != nil {
		if want := f.transport(); len(args) < 2 || args[0] != want[0] || args[1] != want[1] {
			return nil, fmt.Errorf("exit status 1: adb: device '%s' not found", args[1])
		}
	}
	if out, ok := f.bounce.Launch(cmd); ok {
		return out, nil
	}
	switch {
	case len(args) > 2 && args[2] == "logcat":
		return nil, nil
	case strings.Contains(cmd, "cmd wifi status"):
		return fmt.Appendf([]byte(f.bounce.Journal(cmd)), `WifiInfo: SSID: "ORBI95", BSSID: %s, IP: /192.168.1.130, Supplicant state: COMPLETED, RSSI: -44, Frequency: 5180MHz`, bssid), nil
	case strings.Contains(cmd, "nc -u"):
		m := lanBeaconCmd.FindStringSubmatch(cmd)
		if m == nil {
			return nil, fmt.Errorf("unexpected beacon command %q", cmd)
		}
		c, err := net.Dial("udp4", "127.0.0.1:"+m[2])
		if err != nil {
			return nil, err
		}
		defer c.Close()
		_, _ = c.Write([]byte(m[1] + "\n"))
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected adb %v", args)
}

func (f *lanFakeDevice) ran(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func newLANHandler(t *testing.T, f *lanFakeDevice, pingOK *atomic.Bool) *Handler {
	t.Helper()
	android := &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: lanSerial, Platform: "android", Model: "SM-G9980"}}, nil
	}}
	h, _ := newHandlerWithReservations(t, nil, android)
	b, err := lanprobe.ListenBeacon()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	h.SetLANProberForTest(&lanprobe.Prober{
		Adb:       f.adb,
		Beacon:    b,
		Ping:      func(context.Context, string) bool { return pingOK.Load() },
		HostIPFor: func(net.IP) (net.IP, bool) { return net.ParseIP("192.168.1.217").To4(), true },
	})
	return h
}

func TestWiFiReconnectRefusesADeviceAnotherOwnerHolds(t *testing.T) {
	f := &lanFakeDevice{bssid: "28:94:01:38:74:7e"}
	var ping atomic.Bool
	ping.Store(true)
	h := newLANHandler(t, f, &ping)
	if _, err := h.reservations.Acquire("Raspberry", "someone-else", time.Minute, "running a suite"); err != nil {
		t.Fatal(err)
	}

	for _, owner := range []string{"me", ""} {
		r := dispatchJSON(t, h, "wifi_reconnect", map[string]any{"device": "Raspberry", "owner": owner})
		if !r.IsError {
			t.Fatalf("owner %q: wifi_reconnect on a device someone else holds succeeded: %s", owner, resultText(t, &r))
		}
		if body := resultText(t, &r); !strings.Contains(body, "someone-else") {
			t.Errorf("owner %q: refusal does not name the holder: %s", owner, body)
		}
		// Nothing was sent to the device, and the answer says so in the
		// one way a caller may take as "not touched".
		var said struct{ Outcome, Error string }
		if err := json.Unmarshal([]byte(resultText(t, &r)), &said); err != nil || said.Outcome != "refused" || !strings.Contains(said.Error, "someone-else") {
			t.Errorf("owner %q: refusal is not wifi_reconnect's own answer with outcome refused (%v): %s", owner, err, resultText(t, &r))
		}
	}
	if f.bounce.Launches() != 0 {
		t.Fatal("Wi-Fi was toggled on a device another owner holds")
	}

	r := dispatchJSON(t, h, "wifi_reconnect", map[string]any{"device": "Raspberry", "owner": "someone-else"})
	if r.IsError {
		t.Fatalf("the holder's wifi_reconnect failed: %s", resultText(t, &r))
	}
	if f.bounce.Launches() != 1 {
		t.Errorf("the holder's reconnect did not toggle Wi-Fi: %q", f.calls)
	}
	var out struct {
		After lanprobe.Status `json:"after"`
	}
	if err := json.Unmarshal([]byte(resultText(t, &r)), &out); err != nil {
		t.Fatal(err)
	}
	if out.After.State != lanprobe.StateOK {
		t.Errorf("after reconnect: state %q, want ok", out.After.State)
	}
}

// A phone on wireless debugging alone comes back from the bounce under
// another adb transport. The probe after it goes that way, and not by the
// USB serial, which reaches nothing (review finding 5).
func TestWiFiReconnectProbesThroughTheRecoveredTransport(t *testing.T) {
	f := &lanFakeDevice{bssid: "28:94:01:38:74:7e"}
	f.transport = func() []string {
		if f.bounce.Launches() == 0 {
			return []string{"-t", "7"}
		}
		return []string{"-t", "9"}
	}
	old := selectAttachment
	t.Cleanup(func() { selectAttachment = old })
	selectAttachment = func(context.Context, string) []string { return f.transport() }
	var ping atomic.Bool
	ping.Store(true)
	h := newLANHandler(t, f, &ping)

	r := dispatchJSON(t, h, "wifi_reconnect", map[string]any{"device": "Raspberry", "owner": "me"})
	body := resultText(t, &r)
	var out struct {
		Outcome string           `json:"outcome"`
		After   *lanprobe.Status `json:"after"`
		Error   string           `json:"error"`
		OnS     int64            `json:"device_on_s"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if out.Outcome != "completed" || out.Error != "" || out.OnS == 0 {
		t.Fatalf("the bounce: %s", body)
	}
	if out.After == nil || out.After.State != lanprobe.StateOK {
		t.Fatalf("the probe after the bounce did not reach the phone on its new transport: %s", body)
	}
}

func TestLANProbeShowsOnDevicesAndPublishesOneWay(t *testing.T) {
	testhome.Set(t, t.TempDir())
	received := make(chan notify.Event, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e notify.Event
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			t.Error(err)
		}
		received <- e
		w.WriteHeader(204)
	}))
	defer server.Close()

	f := &lanFakeDevice{bssid: "aa:aa:aa:aa:aa:aa"}
	var ping atomic.Bool
	ping.Store(true)
	h := newLANHandler(t, f, &ping)

	m, err := notify.Open(filepath.Join(t.TempDir(), "notifications.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Subscribe(notify.SubscribeRequest{Events: []string{"lan.reachability"}, Recurring: true, WebhookURL: server.URL}); err != nil {
		t.Fatal(err)
	}
	h.SetNotifications(m)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	check := func() []map[string]any {
		t.Helper()
		r := dispatchJSON(t, h, "lan_check", map[string]any{"device": "Raspberry"})
		if r.IsError {
			t.Fatalf("lan_check: %s", resultText(t, &r))
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(resultText(t, &r)), &rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}

	rows := check()
	if len(rows) != 1 || rows[0]["state"] != lanprobe.StateOK || rows[0]["alias"] != "Raspberry" {
		t.Fatalf("healthy: %+v", rows)
	}

	// The device roams to another node, which then drops the Mac's frames.
	f.mu.Lock()
	f.bssid = "bb:bb:bb:bb:bb:bb"
	f.mu.Unlock()
	ping.Store(false)
	if rows := check(); rows[0]["state"] != lanprobe.StateOK {
		t.Fatalf("one failed probe changed the state: %+v", rows[0])
	}
	if rows := check(); rows[0]["state"] != lanprobe.StateOneWay || rows[0]["to_device"] != lanprobe.DirLost || rows[0]["from_device"] != lanprobe.DirOK {
		t.Fatalf("two failed probes: %+v", rows[0])
	}

	select {
	case e := <-received:
		if e.Event != "lan.reachability" || e.DeviceID != lanSerial {
			t.Fatalf("event: %+v", e)
		}
		want := map[string]string{"from": "ok", "state": "one_way", "bssid": "bb:bb:bb:bb:bb:bb", "prev_bssid": "aa:aa:aa:aa:aa:aa", "band": "5GHz", "prev_band": "5GHz"}
		for k, v := range want {
			if e.Data[k] != v {
				t.Errorf("event %s = %q, want %q (%+v)", k, e.Data[k], v, e.Data)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no lan.reachability event")
	}

	// devices rows and device_state carry the settled status.
	r := dispatchJSON(t, h, "devices", map[string]any{"platform": "android"})
	var devs []device.Info
	if err := json.Unmarshal([]byte(resultText(t, &r)), &devs); err != nil {
		t.Fatal(err)
	}
	if len(devs) != 1 || devs[0].LAN == nil || devs[0].LAN.State != lanprobe.StateOneWay || devs[0].LAN.WiFi.BSSID != "bb:bb:bb:bb:bb:bb" {
		t.Fatalf("devices row: %+v", devs)
	}

	// iOS is out of scope here (🎯T260.1) and says so.
	r = dispatchJSON(t, h, "lan_check", map[string]any{"device": "iPad"})
	if !r.IsError || !strings.Contains(resultText(t, &r), "T260.1") {
		t.Errorf("iOS lan_check: %s", resultText(t, &r))
	}
}

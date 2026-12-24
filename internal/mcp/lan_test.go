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
}

var lanBeaconCmd = regexp.MustCompile(`echo (spyder-lan [0-9a-f]+);.*nc -u \S+ (\d+)`)

func (f *lanFakeDevice) adb(_ context.Context, args ...string) ([]byte, error) {
	cmd := args[len(args)-1]
	f.mu.Lock()
	f.calls = append(f.calls, cmd)
	bssid := f.bssid
	f.mu.Unlock()
	switch {
	case len(args) > 2 && args[2] == "logcat":
		return nil, nil
	case strings.Contains(cmd, "cmd wifi status"):
		return fmt.Appendf(nil, `WifiInfo: SSID: "ORBI95", BSSID: %s, IP: /192.168.1.130, Supplicant state: COMPLETED, RSSI: -44, Frequency: 5180MHz`, bssid), nil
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
	case strings.HasPrefix(cmd, "svc wifi"):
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
	}
	if f.ran("svc wifi") {
		t.Fatal("Wi-Fi was toggled on a device another owner holds")
	}

	r := dispatchJSON(t, h, "wifi_reconnect", map[string]any{"device": "Raspberry", "owner": "someone-else"})
	if r.IsError {
		t.Fatalf("the holder's wifi_reconnect failed: %s", resultText(t, &r))
	}
	if !f.ran("svc wifi disable") || !f.ran("svc wifi enable") {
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

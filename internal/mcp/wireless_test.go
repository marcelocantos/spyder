// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/device"
)

func TestWirelessAliasAndSubmission(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SPYDER_DATA_DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("inventory.json", `[{"alias":"Fold","platform":"android","android_serial":"PHONE"}]`)
	write("adb", `#!/bin/sh
echo "$*" >> "$SPYDER_DATA_DIR/log"
case "$*" in
 'devices -l') cat "$SPYDER_DATA_DIR/devices";;
 '-t 7 shell getprop ro.serialno') cat "$SPYDER_DATA_DIR/serial";;
 '-t 7 shell pm list packages -3') echo package:com.example.wifi;;
 '-s PHONE shell pm list packages -3') grep -q '^PHONE device' "$SPYDER_DATA_DIR/devices" || exit 1; echo package:com.example.usb;;
 '-t 7 shell am force-stop com.example.app') exit 0;;
 *' shell getprop ro.product.model') echo Model;;
 *' shell getprop ro.build.version.release') echo 16;;
 *) exit 1;;
esac
`)
	const wifi = "192.168.1.2:3333 device transport_id:7\n"
	const mdns = "adb-PHONE-abc._adb-tls-connect._tcp device transport_id:7\n"
	const usb = "PHONE device usb:1 transport_id:2\n"
	write("serial", "PHONE")
	h := NewHandler()
	h.readUSBCensus = func() ([]byte, error) { return nil, nil }
	check := func(rows, want string, wireless bool) {
		t.Helper()
		write("devices", rows)
		snap := h.listDevicesUncached("android")
		if len(snap.devices) != 1 || snap.devices[0].UUID != "PHONE" || snap.devices[0].Alias != "Fold" || snap.devices[0].WirelessADB != wireless {
			t.Fatalf("rows %q listed %+v", rows, snap)
		}
		r := dispatchJSON(t, h, "list_apps", map[string]any{"device": "Fold"})
		if r.IsError || !strings.Contains(resultText(t, &r), want) {
			t.Fatalf("list_apps %q: %v", rows, resultText(t, &r))
		}
	}
	check(usb+wifi, "com.example.usb", false)
	check(wifi+usb, "com.example.usb", false)
	check("PHONE offline transport_id:2\n"+wifi, "com.example.wifi", true)
	check(mdns, "com.example.wifi", true)
	check(wifi+mdns, "com.example.wifi", true)
	check(wifi, "com.example.wifi", true)
	r := dispatchJSON(t, h, "list_apps", map[string]any{"device": "192.168.1.2:3333"})
	if r.IsError || !strings.Contains(resultText(t, &r), "com.example.wifi") {
		t.Fatalf("raw endpoint did not resolve through the hardware id: %v", resultText(t, &r))
	}
	if got := h.lanTargets(""); len(got) != 0 {
		t.Fatalf("wireless device admitted to USB probes: %+v", got)
	}
	// Interactive writes use the same selector as reads. An unattended
	// submission must never use the network even with a valid stage guard.
	terminate := func(ctx context.Context) error {
		return device.Mutate(ctx, "PHONE", "terminate", func(context.Context) error { return nil }, func(ctx context.Context) (device.Staged, error) {
			return device.Staged{}, device.TerminateAppContext(ctx, h.android, "PHONE", "com.example.app")
		})
	}
	if err := terminate(device.WithInteractive(t.Context())); err != nil {
		t.Fatal(err)
	}
	write("log", "")
	if err := terminate(device.WithUnattended(t.Context())); err == nil {
		t.Fatal("unattended force-stop reached Wi-Fi")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "log"))
	if err != nil || string(raw) != "-s PHONE shell am force-stop com.example.app\n" {
		t.Fatalf("unattended command %q %v", raw, err)
	}
	// Same endpoint and even the same transport number on another server.
	// Never reuse the result of listing or a previous verified command.
	for _, row := range []string{wifi, mdns} {
		write("devices", row)
		write("serial", "WRONG")
		write("log", "")
		r := dispatchJSON(t, h, "list_apps", map[string]any{"device": "Fold"})
		if !r.IsError {
			t.Fatal("wrong serial accepted")
		}
		if err := terminate(device.WithInteractive(t.Context())); err == nil {
			t.Fatal("wrong device received mutation")
		}
		raw, err := os.ReadFile(filepath.Join(dir, "log"))
		if err != nil || strings.Contains(string(raw), "-t 7 shell am") || strings.Contains(string(raw), "-t 7 shell pm") {
			t.Fatalf("wrong endpoint used: %s %v", raw, err)
		}
		listed := dispatchJSON(t, NewHandler(), "devices", map[string]any{"platform": "android"})
		var devices []device.Info
		if err := json.Unmarshal([]byte(resultText(t, &listed)), &devices); err != nil || len(devices) != 1 || devices[0].Alias != "" || devices[0].UUID == "PHONE" {
			t.Fatalf("unverified endpoint: %+v %v", devices, err)
		}
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/standing"
	"github.com/marcelocantos/spyder/internal/testhome"
)

func TestWirelessAliasAndSubmission(t *testing.T) {
	dir := t.TempDir()
	testhome.Data(t, dir)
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
 '-s PHONE shell getprop ro.serialno'|'-t 7 shell getprop ro.serialno') cat "$SPYDER_DATA_DIR/serial";;
 '-s PHONE shell umask '*) cat > "$SPYDER_DATA_DIR/key";;
 *' shell { printf '*) set -- $4; { printf %s "$4" | tr -d ';'; cat "$SPYDER_DATA_DIR/key"; } | shasum -a 256;;
 '-s PHONE shell echo '*boot_completed*) grep -q '^PHONE device' "$SPYDER_DATA_DIR/devices" || exit 1; echo boot_completed=1;;
 '-t 7 shell echo '*boot_completed*) echo boot_completed=1;;
 '-t 7 shell pm list packages -3') echo package:com.example.wifi;;
 '-s PHONE shell pm list packages -3') grep -q '^PHONE device' "$SPYDER_DATA_DIR/devices" || exit 1; echo package:com.example.usb;;
 '-t 7 shell am force-stop com.example.app') exit 0;;
 *' shell pidof com.example.app >/dev/null && echo RUNNING || echo NOT_RUNNING') echo NOT_RUNNING;;
 '-t 7 shell case '*spyder-wireless-identity-mismatch*'getprop ro.build.id') echo TESTBUILD;;
 '-t 7 shell case '*spyder-wireless-identity-mismatch*'getprop ro.build.version.release') echo 16;;
 '-t 7 shell case '*spyder-wireless-identity-mismatch*'dumpsys package com.example.wifi') echo 'Package [com.example.wifi]'; echo ' versionName=2.0';;
 *' shell getprop ro.product.model') echo Model;;
 *' shell getprop ro.build.version.release') echo 16;;
 *) exit 1;;
esac
`)
	const wifi = "192.168.1.2:3333 device transport_id:7\n"
	const mdns = "adb-PHONE-abc._adb-tls-connect._tcp device transport_id:7\n"
	const usb = "PHONE device usb:1 transport_id:2\n"
	write("serial", "PHONE")
	if _, err := adbserver.EnrollUSB(t.Context(), "adb", inventory.New(), adbserver.ParseTransports(usb)[0]); err != nil {
		t.Fatal(err)
	}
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
	check(usb+strings.Replace(wifi, "device", "offline", 1), "com.example.usb", false)
	check(usb+wifi, "com.example.usb", false)
	check(wifi+usb, "com.example.usb", false)
	check("PHONE offline transport_id:2\n"+wifi, "com.example.wifi", true)
	check(mdns, "com.example.wifi", true)
	check(wifi+mdns, "com.example.wifi", true)
	check(wifi, "com.example.wifi", true)
	t.Run("reserve records version probes over Wi-Fi", func(t *testing.T) {
		write("log", "")
		args := map[string]any{"app_bundle_id": "com.example.wifi"}
		ctx := device.WithInteractive(t.Context())
		params := h.runOpenParams(ctx, "Fold", "PHONE", "test", "", args, true)
		if params.DeviceOS.Version != "16" || params.DeviceOS.Build != "TESTBUILD" || params.App.Version != "2.0" {
			t.Fatalf("provenance: %+v", params)
		}
		log, err := os.ReadFile(filepath.Join(dir, "log"))
		if err != nil || strings.Count(string(log), adbserver.IdentityMismatch) != 3 {
			t.Fatalf("want guarded OS, build and app reads: %s, %v", log, err)
		}
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		params = h.runOpenParams(ctx, "Fold", "PHONE", "test", "", args, true)
		if params.DeviceOS.Version != "" || params.DeviceOS.Build != "" || params.App.Version != "" {
			t.Fatalf("read provenance after cancellation: %+v", params)
		}
	})
	r := dispatchJSON(t, h, "list_apps", map[string]any{"device": "192.168.1.2:3333"})
	if r.IsError || !strings.Contains(resultText(t, &r), "com.example.wifi") {
		t.Fatalf("raw endpoint did not resolve through the hardware id: %v", resultText(t, &r))
	}
	if got := h.lanTargets(""); len(got) != 0 {
		t.Fatalf("wireless device admitted to USB probes: %+v", got)
	}
	for name, ready := range map[string]func(context.Context, string, string) (bool, string, error){
		"pending when usable":               device.Usable,
		"standing orders and idle installs": device.Reachable,
	} {
		t.Run(name, func(t *testing.T) {
			if ok, _, err := ready(device.WithInteractive(t.Context()), "android", "PHONE"); err != nil || !ok {
				t.Fatalf("fixture not usable on wifi: %v", err)
			}
			if ok, _, err := ready(t.Context(), "android", "PHONE"); err == nil || ok {
				t.Fatalf("USB absent but ready: %v", err)
			}
		})
	}
	t.Run("standing watcher returns to waiting after unplug", func(t *testing.T) {
		write("devices", usb+wifi)
		args := h.StandingArgs()
		args.Path = filepath.Join(dir, "orders.json")
		args.Interval = time.Millisecond
		args.Ready = device.Reachable
		waiting := make(chan struct{})
		first := true
		args.Wait = func(ctx context.Context, platform, id string) error {
			if first {
				first = false
				return nil
			}
			close(waiting)
			<-ctx.Done()
			return ctx.Err()
		}
		args.Resolve = func(context.Context, standing.Order) (standing.Build, error) {
			if err := os.WriteFile(filepath.Join(dir, "devices"), []byte(wifi), 0600); err != nil {
				t.Error(err)
			}
			return standing.Build{}, errors.New("no build")
		}
		m, err := standing.Open(&args)
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Add(standing.Request{BundleID: "com.example.app", Devices: []standing.DeviceRef{{ID: "PHONE", Platform: "android", Alias: "Fold"}}, Source: standing.Source{Glob: "/b/*.apk"}, T3Thread: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		done := make(chan struct{})
		go func() { defer close(done); m.Run(ctx) }()
		defer func() { cancel(); <-done }()
		select {
		case <-waiting:
			if st := m.List()[0].Status["Fold"]; st.State != standing.StateWaiting {
				t.Fatalf("after unplug: %+v", st)
			}
		case <-ctx.Done():
			t.Fatal("standing watcher never returned to USB wait")
		}
	})
	t.Run("automatic power policy", func(t *testing.T) {
		write("log", "")
		h.stopApps("PHONE", nil, "critical", true)
		_, _ = h.stateForBattery("PHONE")
		log, _ := os.ReadFile(filepath.Join(dir, "log"))
		if !strings.Contains(string(log), "-s PHONE shell dumpsys activity") || !strings.Contains(string(log), "-s PHONE shell dumpsys battery") || strings.Contains(string(log), "-t 7") {
			t.Fatalf("routes: %s", log)
		}
	})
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
		if raw := dispatchJSON(t, h, "list_apps", map[string]any{"device": strings.Fields(row)[0]}); !raw.IsError || !strings.Contains(resultText(t, &raw), "unverified wireless") {
			t.Fatal("unverified direct endpoint not refused")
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
		if err := json.Unmarshal([]byte(resultText(t, &listed)), &devices); err != nil || len(devices) != 0 {
			t.Fatalf("unverified endpoint: %+v %v", devices, err)
		}
	}
}

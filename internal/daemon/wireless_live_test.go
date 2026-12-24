// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"image/png"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/logcapture"
	"github.com/marcelocantos/spyder/internal/requester"
	"github.com/marcelocantos/spyder/internal/testhome"
	"github.com/marcelocantos/spyder/internal/usbmuxstub"
)

// Environment alone must never start a live journey, even outside make.
var liveWiFi = flag.Bool("spyder-live-wifi", false, "use a reserved Wi-Fi lab phone")

// TestWirelessAlias_Live proves the same alias works before and after
// losing every transport. Run make test-wireless in the lab pool with
// wireless debugging on. Reserve the paired ASUS on the isolated daemon.
func TestWirelessAlias_Live(t *testing.T) {
	serial := os.Getenv("SPYDER_LIVE_WIFI_SERIAL")
	if !*liveWiFi || serial == "" {
		t.Skip("set SPYDER_LIVE_WIFI_SERIAL to the paired ASUS serial")
	}
	const alias = "ASUS"
	entry, ok := inventory.New().Lookup(alias)
	if !ok || entry.AndroidSerial != serial || entry.Platform != "android" || entry.Personal() {
		t.Fatal("unverified lab fixture")
	}
	mux, err := usbmuxstub.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mux.Close)
	t.Setenv(usbmuxstub.EnvSocket, mux.Path())
	dir := t.TempDir()
	data, err := json.Marshal([]inventory.Entry{entry})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "inventory.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	port := func() string {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	}
	adbPort, spyderPort := port(), port()
	if adbPort == "5037" || spyderPort == "3030" || adbPort == spyderPort {
		t.Fatal("need two private ports")
	}
	addr := "127.0.0.1:" + spyderPort
	t.Setenv("SPYDER_DAEMON_URL", "http://"+addr)
	testhome.Data(t, dir)
	t.Setenv("SPYDER_IDLE_HALT", "off")
	t.Setenv("SPYDER_IOS_TUNNEL_BINARY", filepath.Join(dir, "no-ios"))
	t.Setenv("SPYDER_PIGEON_RELAY", "")
	t.Setenv(requester.ThreadEnv, "")
	realADB, err := exec.LookPath("adb")
	if err != nil {
		t.Fatal(err)
	}
	usbRows, err := adbserver.Census(t.Context(), realADB)
	if err != nil {
		t.Fatal(err)
	}
	var usb adbserver.Transport
	for _, row := range usbRows {
		if row.Name == serial && row.USB && row.Online {
			usb = row
		}
	}
	devicePath, err := adbserver.EnrollUSB(t.Context(), realADB, inventory.New(), usb)
	if devicePath != "" {
		remove := exec.Command(realADB, "-s", serial, "shell", "rm", "-f", devicePath)
		remove.Env = os.Environ()
		defer func() {
			if err := remove.Run(); err != nil {
				t.Errorf("remove test marker: %v", err)
			}
		}()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Log("USB enrollment verified on reserved ASUS")
	// Every command the daemon sends sees the private server, which has
	// no access to USB devices. (Pending actions reaching the phone over
	// Wi-Fi are 🎯T322's live journey, TestWirelessStandingOrder_Live.)
	if os.Getenv("ADB_SERVER_SOCKET") != "" || os.Getenv("ANDROID_ADB_SERVER_PORT") != "" {
		t.Fatal("need default USB server")
	}
	t.Setenv("TEST_REAL_ADB", realADB)
	const shim = "#!/bin/sh\nexec \"$TEST_REAL_ADB\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ADB_MDNS_AUTO_CONNECT", "0")
	t.Setenv("ADB_SERVER_SOCKET", "tcp:127.0.0.1:"+adbPort)
	t.Setenv("ANDROID_ADB_SERVER_PORT", adbPort)
	start := func(cmd *exec.Cmd, port string) func() {
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		t.Cleanup(stop)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			c, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, time.Second)
			if err == nil {
				c.Close()
				return stop
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("listener did not start on " + port)
		return nil
	}
	server := func() func() {
		cmd := exec.Command("adb", "-L", "tcp:"+adbPort, "--one-device", "spyder-no-usb", "server", "nodaemon")
		cmd.Env = append(os.Environ(), "ADB_SERVER_SOCKET=tcp:"+adbPort)
		stop := start(cmd, adbPort)
		t.Logf("private adb pid=%d port=%s, USB and adb auto-connect disabled", cmd.Process.Pid, adbPort)
		return stop
	}
	stop := server()
	const bin = "../../bin/spyder"
	start(exec.Command(bin, "serve", "--addr", addr), spyderPort)
	cli := func(args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %.250s", args[0], err, out)
		}
		return out
	}
	const owner = "spyder-t196"
	cli("reserve", alias, "--as", owner, "--ttl", "300")
	defer cli("release", alias, "--as", owner)
	t.Logf("reserved %s on %s", alias, addr)
	// Read one fresh, tagged line through both CLI paths. A single line
	// must reach --follow before logcat exits. Capture must keep working
	// after the short-lived start request has returned.
	checkLogs := func() {
		t.Helper()
		const tag = "SpyderT196"
		marker := rand.Text()
		var capture struct {
			ID string `json:"session_id"`
		}
		if err := json.Unmarshal(cli("log", alias, "--capture", "--tag", tag, "--regex", marker, "--json"), &capture); err != nil || capture.ID == "" {
			t.Fatalf("capture start: %v", err)
		}
		defer cli("log", "--capture-stop", capture.ID, "--json")
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		follow := exec.CommandContext(ctx, bin, "log", alias, "--follow", "--tag", tag, "--regex", marker, "--json")
		stdout, err := follow.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := follow.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { cancel(); _ = follow.Wait() }()
		sel := adbserver.Select(ctx, serial)
		if sel[0] != "-t" {
			t.Fatal("no verified wireless route for test log")
		}
		if err := exec.CommandContext(ctx, "adb", append(sel, "shell", "log", "-t", tag, marker)...).Run(); err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(stdout)
		for {
			var line device.LogLine
			if err := dec.Decode(&line); err != nil {
				t.Fatalf("follow did not deliver the test line: %v", err)
			}
			if line.Tag == tag && line.Message == marker {
				break
			}
		}
		for ctx.Err() == nil {
			var result logcapture.GetResult
			if err := json.Unmarshal(cli("log", "--capture-get", capture.ID, "--json"), &result); err != nil {
				t.Fatal(err)
			}
			for _, line := range result.Lines {
				if line.Tag == tag && line.Message == marker {
					t.Log("ASUS CLI follow and managed capture both delivered the fresh Wi-Fi log line")
					return
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("managed capture did not deliver the test line")
	}
	check := func() {
		t.Helper()
		deadline := time.Now().Add(45 * time.Second)
		for {
			raw, err := exec.Command("adb", "devices", "-l").Output()
			if err != nil {
				t.Fatal(err)
			}
			rows := adbserver.ParseTransports(string(raw))
			// A dual-band phone may advertise two addresses. Every live
			// attachment must be wireless and belong to our reserved hardware.
			ready := false
			for _, row := range rows {
				if !row.Wireless() {
					t.Fatalf("unexpected USB attachment: %s", row.Name)
				}
				if row.Online {
					if row.Serial(t.Context(), inventory.New()) != serial {
						t.Fatalf("unexpected wireless hardware: %s", row.Name)
					}
					ready = true
				}
			}
			if ready {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("wireless attachment missing: %s", raw)
			}
			time.Sleep(250 * time.Millisecond)
		}
		var devices []device.Info
		if err := json.Unmarshal(cli("devices", "--platform", "android", "--json"), &devices); err != nil || len(devices) != 1 || devices[0].Alias != alias || devices[0].UUID != serial || !devices[0].WirelessADB || devices[0].USBSpeed != "" {
			t.Fatalf("devices: %+v %v", devices, err)
		}
		var state device.State
		if err := json.Unmarshal(cli("device-state", alias, "--json"), &state); err != nil || state.BatteryLevel == nil {
			t.Fatalf("missing battery: %v", err)
		}
		var apps []device.AppInfo
		if err := json.Unmarshal(cli("list-apps", alias, "--json"), &apps); err != nil || len(apps) == 0 {
			t.Fatalf("list-apps: %v", err)
		}
		checkLogs()
		path := filepath.Join(t.TempDir(), "shot.png")
		cli("screenshot", alias, "--output", path)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: one wireless row, battery=%d%% apps=%d screenshot=%v", alias, *state.BatteryLevel, len(apps), img.Bounds().Size())
	}
	check()
	stop()
	server()
	check()
}

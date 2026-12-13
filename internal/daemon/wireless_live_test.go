// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"bytes"
	"encoding/json"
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
	"github.com/marcelocantos/spyder/internal/usbmuxstub"
)

// TestWirelessAlias_Live proves the same alias works before and after
// losing every transport. Run make test-wireless in the lab pool with
// wireless debugging on. Reserve the paired ASUS on the isolated daemon.
func TestWirelessAlias_Live(t *testing.T) {
	serial := os.Getenv("SPYDER_LIVE_WIFI_SERIAL")
	if serial == "" {
		t.Skip("set SPYDER_LIVE_WIFI_SERIAL to the paired ASUS serial")
	}
	const alias = "ASUS"
	entry, ok := inventory.New().Lookup(alias)
	if !ok || entry.AndroidSerial != serial || entry.Platform != "android" || entry.Attrs["availability"] == "personal-daily" {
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
	t.Setenv("SPYDER_DATA_DIR", dir)
	t.Setenv("SPYDER_IDLE_HALT", "off")
	t.Setenv("SPYDER_IOS_TUNNEL_BINARY", filepath.Join(dir, "no-ios"))
	t.Setenv("SPYDER_PIGEON_RELAY", "")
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

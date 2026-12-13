// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/requester"
	"github.com/marcelocantos/spyder/internal/usbmuxstub"
)

// TestWirelessStandingOrder_Live proves a standing order installs,
// warns and relaunches over Wi-Fi alone (🎯T322). The dev daemon sees
// only a private adb server that cannot open USB, so the phone is
// reachable solely over its Wi-Fi attachment; the host server is used
// only to enroll it over USB and to check the result.
//
// Reserve the lab phone on the production daemon first. The phone must
// have wireless debugging on (and the host's adb key authorised), be on
// the Mac's Wi-Fi, and be plugged in by USB for enrolment. Never the
// owner's personal devices.
//
//	SPYDER_LIVE_WIFI_SERIAL=<serial> SPYDER_LIVE_WIFI_APK=<abs apk> \
//	  make test-wireless-standing
func TestWirelessStandingOrder_Live(t *testing.T) {
	serial, apkSrc := os.Getenv("SPYDER_LIVE_WIFI_SERIAL"), os.Getenv("SPYDER_LIVE_WIFI_APK")
	if serial == "" || apkSrc == "" {
		t.Skip("set SPYDER_LIVE_WIFI_SERIAL (a lab phone) and SPYDER_LIVE_WIFI_APK")
	}
	entry, ok := inventory.New().Lookup(serial)
	if !ok || entry.AndroidSerial != serial || entry.Platform != "android" || entry.Attrs["availability"] == "personal-daily" || slices.Contains(entry.Tags, "personal") {
		t.Fatal("not a lab Android phone in the inventory")
	}
	alias := entry.Alias
	ident, err := device.ReadAPKIdentity(apkSrc)
	if err != nil || ident.Package == "" {
		t.Fatalf("read %s: %v", apkSrc, err)
	}
	pkg := ident.Package
	realADB, err := exec.LookPath("adb")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("ADB_SERVER_SOCKET") != "" || os.Getenv("ANDROID_ADB_SERVER_PORT") != "" {
		t.Fatal("need the default host adb server for enrolment")
	}
	hostADB := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(realADB, append([]string{"-s", serial}, args...)...)
		cmd.Env = slices.DeleteFunc(os.Environ(), func(s string) bool {
			return strings.HasPrefix(s, "ADB_SERVER_SOCKET=") || strings.HasPrefix(s, "ANDROID_ADB_SERVER_PORT=")
		})
		out, _ := cmd.CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	if !strings.Contains(hostADB("shell", "settings", "get", "global", "adb_wifi_enabled"), "1") {
		t.Fatal("turn wireless debugging on for the phone first")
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
	apkDir := filepath.Join(dir, "builds")
	if err := os.MkdirAll(apkDir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(apkSrc)
	if err != nil {
		t.Fatal(err)
	}
	apk := filepath.Join(apkDir, "app-live.apk")
	if err := os.WriteFile(apk, raw, 0600); err != nil {
		t.Fatal(err)
	}
	// Built an hour ago, so a copy written later is the newer build.
	earlier := time.Now().Add(-time.Hour)
	if err := os.Chtimes(apk, earlier, earlier); err != nil {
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
	addr := "127.0.0.1:" + spyderPort
	t.Setenv("SPYDER_DAEMON_URL", "http://"+addr)
	t.Setenv("SPYDER_DATA_DIR", dir)
	t.Setenv("SPYDER_IDLE_HALT", "off")
	t.Setenv("SPYDER_IOS_TUNNEL_BINARY", filepath.Join(dir, "no-ios"))
	t.Setenv("SPYDER_PIGEON_RELAY", "")
	t.Setenv(requester.ThreadEnv, "")

	// Enrol over USB on the host server, into this test's data directory.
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
		t.Cleanup(func() { hostADB("shell", "rm", "-f", devicePath) })
	}
	if err != nil {
		t.Fatal(err)
	}
	// The order must find the app absent, so it installs.
	hostADB("uninstall", pkg)
	t.Cleanup(func() { hostADB("uninstall", pkg) })

	// Everything from here sees only the private server, which has no
	// USB access. The shim logs every command the daemon sends.
	t.Setenv("TEST_REAL_ADB", realADB)
	shim := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SPYDER_DATA_DIR/adb.log\"\nexec \"$TEST_REAL_ADB\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ADB_MDNS_AUTO_CONNECT", "0")
	t.Setenv("ADB_SERVER_SOCKET", "tcp:127.0.0.1:"+adbPort)
	t.Setenv("ANDROID_ADB_SERVER_PORT", adbPort)
	start := func(cmd *exec.Cmd, port string) {
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sync.OnceFunc(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }))
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if c, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, time.Second); err == nil {
				c.Close()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("listener did not start on " + port)
	}
	server := exec.Command(realADB, "-L", "tcp:"+adbPort, "--one-device", "spyder-no-usb", "server", "nodaemon")
	server.Env = append(os.Environ(), "ADB_SERVER_SOCKET=tcp:"+adbPort)
	start(server, adbPort)
	t.Logf("private adb pid=%d port=%s: no USB, no adb auto-connect", server.Process.Pid, adbPort)
	const bin = "../../bin/spyder"
	start(exec.Command(bin, "serve", "--addr", addr), spyderPort)
	cli := func(args ...string) []byte {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %.400s", args[0], err, out)
		}
		return out
	}

	// Spyder's own discovery attaches the phone over Wi-Fi.
	deadline := time.Now().Add(60 * time.Second)
	for {
		out, _ := exec.Command("adb", "devices", "-l").Output()
		rows := adbserver.ParseTransports(string(out))
		attached := false
		for _, row := range rows {
			if !row.Wireless() {
				t.Fatalf("USB attachment on the private server: %s", row.Name)
			}
			attached = attached || (row.Online && row.Serial(t.Context(), inventory.New()) == serial)
		}
		if attached {
			t.Logf("Wi-Fi attachment verified: %s", strings.TrimSpace(string(out)))
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no verified Wi-Fi attachment: %s", out)
		}
		time.Sleep(time.Second)
	}

	reports := make(chan map[string]any, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rep map[string]any
		_ = json.Unmarshal(body, &rep)
		t.Logf("order report: %.600s", body)
		reports <- rep
	}))
	defer hook.Close()
	var added struct {
		ID string `json:"id"`
	}
	out := cli("order", "add", "--bundle-id", pkg, "--device", alias, "--glob", filepath.Join(apkDir, "*.apk"),
		"--when", "usable", "--launch", "true", "--relaunch", "true", "--warn-action", pkg+".SPYDER_T322_NOOP", "--warn-seconds", "0.5",
		"--name", "T322 live", "--webhook-url", hook.URL)
	_ = json.Unmarshal(out, &added)
	t.Logf("order added: %.300s", out)
	if added.ID != "" {
		defer cli("order", "remove", added.ID)
	}
	select {
	case rep := <-reports:
		if rep["event"] != "order.installed" {
			t.Fatalf("order report: %+v\norders: %s", rep, cli("order", "list"))
		}
	case <-time.After(4 * time.Minute):
		t.Fatalf("no report; orders: %s", cli("order", "list"))
	}

	// The launch returns once Android has the intent; the process follows.
	running := func(not string) string {
		for range 30 {
			if pid := hostADB("shell", "pidof", pkg); pid != "" && pid != not {
				return pid
			}
			time.Sleep(500 * time.Millisecond)
		}
		return ""
	}
	pid := running("")
	if pid == "" {
		t.Fatal("installed but not running: the launch did not happen")
	}
	// A newer build over the running app: warned, replaced, relaunched
	// (the Fold's everyday case).
	newer := filepath.Join(apkDir, "app-live2.apk")
	if err := os.WriteFile(newer, raw, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case rep := <-reports:
		out, _ := rep["output"].(string)
		if rep["event"] != "order.installed" || !strings.Contains(out, "installed app-live2.apk") || strings.Contains(out, "not sent") {
			t.Fatalf("second report: %+v\norders: %s", rep, cli("order", "list"))
		}
	case <-time.After(4 * time.Minute):
		t.Fatalf("no second report; orders: %s", cli("order", "list"))
	}
	if again := running(pid); again == "" {
		t.Fatalf("not relaunched: pid %q before, none new after", pid)
	}
	// The phone has the app and runs it: checked on the host server.
	if got := hostADB("shell", "pm", "list", "packages", pkg); !strings.Contains(got, "package:"+pkg) {
		t.Fatalf("not installed on the phone: %q", got)
	}
	// Every unattended device command over Wi-Fi carried the guard; the
	// only unguarded -t commands are identity reads and proofs.
	log, _ := os.ReadFile(filepath.Join(dir, "adb.log"))
	guarded, installs := 0, 0
	for line := range strings.SplitSeq(string(log), "\n") {
		f := strings.SplitN(line, " ", 4)
		if len(f) < 4 || f[0] != "-t" || f[2] != "shell" {
			continue // USB-free private server: only -t reaches the phone
		}
		switch cmd := f[3]; {
		case strings.HasPrefix(cmd, "case \"$(sha256sum < /data/local/tmp/.spyder-") && strings.Contains(cmd, adbserver.IdentityMismatch):
			guarded++
			if strings.Contains(cmd, "pm install -r ") {
				installs++
			}
		case strings.HasPrefix(cmd, "getprop ro.serialno"), strings.HasPrefix(cmd, "{ printf "):
			// identity reads and proofs
		default:
			t.Errorf("unguarded command over Wi-Fi: %s", line)
		}
	}
	if installs == 0 || guarded == 0 {
		t.Fatalf("no guarded install over Wi-Fi in the adb log (guarded=%d)", guarded)
	}
	t.Logf("%s: standing order installed and relaunched %s over Wi-Fi only; %d guarded commands, %d guarded installs", alias, pkg, guarded, installs)
}

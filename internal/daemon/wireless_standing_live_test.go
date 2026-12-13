// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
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
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/requester"
	"github.com/marcelocantos/spyder/internal/usbmuxstub"
)

// Build a no-code APK with a unique package and an Android framework
// activity. No caller-supplied APK or installed app can be the fixture.
func wirelessFixture(t *testing.T) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	pkg := "com.marcelocantos.spyder.fixture.w" + strings.ToLower(rand.Text())
	manifest := filepath.Join(dir, "AndroidManifest.xml")
	xml := fmt.Sprintf(`<manifest xmlns:android="http://schemas.android.com/apk/res/android" package="%s" android:versionCode="1" android:versionName="1">
    <uses-sdk android:minSdkVersion="26" android:targetSdkVersion="35"/>
    <application android:hasCode="false" android:label="Spyder Wi-Fi test">
      <activity android:name="android.app.Activity" android:exported="true">
        <intent-filter><action android:name="android.intent.action.MAIN"/><category android:name="android.intent.category.LAUNCHER"/></intent-filter>
      </activity>
    </application>
</manifest>`, pkg)
	if err := os.WriteFile(manifest, []byte(xml), 0600); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	sdk := os.Getenv("ANDROID_HOME")
	if sdk == "" {
		sdk = filepath.Join(home, "Library/Android/sdk")
	}
	build := filepath.Join(sdk, "build-tools/35.0.0")
	run := func(tool string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), tool, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", tool, err, out)
		}
	}
	run(filepath.Join(build, "aapt2"), "link", "-o", "fixture.apk", "--manifest", manifest, "-I", filepath.Join(sdk, "platforms/android-35/android.jar"))
	run("keytool", "-genkeypair", "-keystore", "fixture.jks", "-alias", "fixture", "-keyalg", "RSA", "-storepass", "fixture", "-keypass", "fixture", "-dname", "CN=Spyder Test")
	run(filepath.Join(build, "apksigner"), "sign", "--ks", "fixture.jks", "--ks-pass", "pass:fixture", "fixture.apk")
	apk := filepath.Join(dir, "fixture.apk")
	ident, err := device.ReadAPKIdentity(apk)
	if err != nil || ident.Package != pkg {
		t.Fatalf("unexpected fixture identity: %+v, %v", ident, err)
	}
	// A second, genuinely different APK at the same versionCode. A
	// byte-for-byte copy with a later mtime must no longer reinstall.
	if err := os.WriteFile(manifest, []byte(strings.Replace(xml, `android:versionName="1"`, `android:versionName="2"`, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	run(filepath.Join(build, "aapt2"), "link", "-o", "second.apk", "--manifest", manifest, "-I", filepath.Join(sdk, "platforms/android-35/android.jar"))
	run(filepath.Join(build, "apksigner"), "sign", "--ks", "fixture.jks", "--ks-pass", "pass:fixture", "second.apk")
	return apk, filepath.Join(dir, "second.apk"), pkg
}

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
//	SPYDER_LIVE_WIFI_SERIAL=<serial> \
//	  make test-wireless-standing
func TestWirelessStandingOrder_Live(t *testing.T) {
	if !*liveWiFi {
		t.Skip("run make test-wireless-standing in the lab pool")
	}
	serial := os.Getenv("SPYDER_LIVE_WIFI_SERIAL")
	entry, ok := inventory.New().Lookup(serial)
	if !ok || serial == "" || entry.AndroidSerial != serial || entry.Platform != "android" ||
		(entry.Alias != "S24" && entry.Alias != "ASUS") || entry.Attrs["availability"] == "personal-daily" || slices.Contains(entry.Tags, "personal") {
		t.Fatal("need the reserved S24 or ASUS")
	}
	alias := entry.Alias
	apkSrc, second, pkg := wirelessFixture(t)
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
		out, err := cmd.CombinedOutput()
		if err != nil {
			if args[0] == "shell" && args[1] == "pidof" && len(out) == 0 {
				return ""
			}
			t.Fatalf("host adb %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if hostADB("shell", "settings", "get", "global", "adb_wifi_enabled") != "1" {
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
	if adbPort == "5037" || spyderPort == "3030" || adbPort == spyderPort {
		t.Fatal("need two private ports")
	}
	addr := "127.0.0.1:" + spyderPort
	t.Setenv("SPYDER_DAEMON_URL", "http://"+addr)
	t.Setenv("SPYDER_DATA_DIR", dir)
	t.Setenv("SPYDER_IDLE_HALT", "off")
	t.Setenv("SPYDER_APP_CHANNEL_ANDROID_LAN_SERIALS", "")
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
	if out := hostADB("shell", "pm", "list", "packages", "-u", pkg); out != "" {
		t.Fatalf("fixture package already exists: %s", out)
	}
	t.Cleanup(func() {
		if hostADB("shell", "pm", "list", "packages", pkg) == "package:"+pkg {
			if got := hostADB("uninstall", pkg); got != "Success" {
				t.Errorf("fixture cleanup: %s", got)
			}
		}
	})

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
		t.Logf("webhook: %v", rep["event"])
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
	if added.ID == "" {
		t.Fatal("order id missing")
	}
	removeOrder := sync.OnceFunc(func() { cli("order", "remove", added.ID) })
	defer removeOrder()
	select {
	case rep := <-reports:
		output, _ := rep["output"].(string)
		if rep["event"] != "order.installed" || !strings.Contains(output, "launched "+pkg) {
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
	raw, err = os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newer, raw, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case rep := <-reports:
		out, _ := rep["output"].(string)
		if rep["event"] != "order.installed" || !strings.Contains(out, "installed app-live2.apk") || !strings.Contains(out, "warned "+pkg) || !strings.Contains(out, "launched "+pkg) {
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
	removeOrder()

	// Block an install on a real reservation, then cancel it. It must
	// neither run nor take a late grant when the holder releases.
	const holder = "wireless-fixture"
	cli("reserve", alias, "--as", holder, "--ttl", "180")
	release := sync.OnceFunc(func() { cli("release", alias, "--as", holder) })
	defer release()
	addPending := func() pending.Action {
		t.Helper()
		var a pending.Action
		raw := cli("pending", "add", alias, "--when", "usable", "--install", apk, "--launch", pkg, "--check", "is_running", "--check", "crashes", "--check", "logs", "--webhook-url", hook.URL, "--ttl", "2m")
		if err := json.Unmarshal(raw, &a); err != nil || a.ID == "" || a.DeviceID != serial || a.T3Thread != "" {
			t.Fatalf("pending add: %v: %s", err, raw)
		}
		return a
	}
	state := func(id string) pending.Action {
		t.Helper()
		var actions []pending.Action
		if err := json.Unmarshal(cli("pending", "list"), &actions); err != nil {
			t.Fatal(err)
		}
		for _, a := range actions {
			if a.ID == id {
				return a
			}
		}
		t.Fatalf("pending action %s not listed", id)
		return pending.Action{}
	}
	held := addPending()
	deadline = time.Now().Add(40 * time.Second)
	for held.State != pending.StateRunning {
		if time.Now().After(deadline) || !held.Active() {
			t.Fatalf("pending action never reached lease wait: %+v", held)
		}
		time.Sleep(200 * time.Millisecond)
		held = state(held.ID)
	}
	cli("pending", "cancel", held.ID)
	release()
	if a := state(held.ID); a.State != pending.StateCancelled || len(a.Steps) != 0 {
		t.Fatalf("cancelled action: %+v", a)
	}
	before := running("")
	next := addPending()
	select {
	case report := <-reports:
		a := state(next.ID)
		if report["event"] != "pending.done" || a.State != pending.StateDone || a.Attempts != 1 ||
			!strings.Contains(a.Output, "installed app-live.apk") || !strings.Contains(a.Output, "running: yes (pid ") ||
			!strings.Contains(a.Output, "crashes since ") || !strings.Contains(a.Output, "log, last ") ||
			strings.Contains(a.Output, "could not be read") || running(before) == "" {
			t.Fatalf("pending action: %+v", a)
		}
		t.Logf("pending %s cancelled without submission; %s ran once, installed, launched and read PID, crashes and logs", held.ID, a.ID)
	case <-time.After(2 * time.Minute):
		t.Fatalf("no pending result: %+v", state(next.ID))
	}
	if a := state(held.ID); a.State != pending.StateCancelled || len(a.Steps) != 0 {
		t.Fatalf("late grant after cancellation: %+v", a)
	}
	// Every unattended device command over Wi-Fi carried the guard; the
	// only unguarded -t commands are identity reads and proofs.
	log, _ := os.ReadFile(filepath.Join(dir, "adb.log"))
	guarded, installs := 0, 0
	for line := range strings.SplitSeq(string(log), "\n") {
		f := strings.SplitN(line, " ", 4)
		if f[0] != "-t" {
			continue
		}
		if len(f) < 4 || f[2] != "shell" {
			t.Errorf("unexpected unguarded adb transport command: %s", line)
			continue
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
	if installs != 3 || guarded == 0 {
		t.Fatalf("want exactly three guarded installs over Wi-Fi (guarded=%d installs=%d)", guarded, installs)
	}
	t.Logf("%s: standing order installed and relaunched %s over Wi-Fi only; %d guarded commands, %d guarded installs", alias, pkg, guarded, installs)
}

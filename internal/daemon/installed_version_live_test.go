// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbstub"
	"github.com/marcelocantos/spyder/internal/requester"
	"github.com/marcelocantos/spyder/internal/standing"
	"github.com/marcelocantos/spyder/internal/testhome"
	"github.com/marcelocantos/spyder/internal/usbmuxstub"
)

var liveInstalled = flag.Bool("spyder-live-installed", false, "create a private Android emulator for installed-version")

// The CLI must see an external replacement before the ledger does. A
// standing order then recognises those bytes even if the file was touched
// afterwards. The running process must survive and no install is reported.
func TestInstalledVersion_Live(t *testing.T) {
	if !*liveInstalled {
		t.Skip("make test-installed-version in the lab pool")
	}
	if adbstub.LiveRequested() || usbmuxstub.Verify() != nil {
		t.Fatal("requires the hermetic usbmux stub")
	}
	dir := t.TempDir()
	sdk := os.Getenv("ANDROID_HOME")
	if sdk == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		sdk = filepath.Join(home, "Library/Android/sdk")
	}
	t.Setenv("ANDROID_HOME", sdk)
	t.Setenv("ANDROID_AVD_HOME", dir)
	t.Setenv("PATH", filepath.Join(sdk, "platform-tools")+string(os.PathListSeparator)+os.Getenv("PATH"))
	testhome.Data(t, dir)
	t.Setenv("SPYDER_IDLE_HALT", "off")
	t.Setenv("SPYDER_IOS_TUNNEL_BINARY", filepath.Join(dir, "no-ios"))
	t.Setenv("SPYDER_PIGEON_RELAY", "")
	t.Setenv(requester.ThreadEnv, "")
	const alias = "Fixture"
	const serial = "emulator-5638"
	for _, port := range []string{"5638", "5639"} {
		l, err := net.Listen("tcp4", "127.0.0.1:"+port)
		if err != nil {
			t.Fatal(err)
		}
		l.Close()
	}
	if err := os.WriteFile(filepath.Join(dir, "inventory.json"), []byte(`[{"alias":"Fixture","platform":"android","android_serial":"emulator-5638"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	port := func() string {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	}
	adbPort, spyPort := port(), port()
	if adbPort == spyPort || adbPort == "5037" || spyPort == "3030" {
		t.Fatal("need private ports")
	}
	t.Setenv("ADB_MDNS_AUTO_CONNECT", "0")
	t.Setenv("ADB_SERVER_SOCKET", "tcp:127.0.0.1:"+adbPort)
	t.Setenv("ANDROID_ADB_SERVER_PORT", adbPort)
	addr := "127.0.0.1:" + spyPort
	t.Setenv("SPYDER_DAEMON_URL", "http://"+addr)
	run := func(exe string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), exe, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", exe, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	start := func(cmd *exec.Cmd, port string) {
		t.Helper()
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		for range 150 {
			if c, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, time.Second); err == nil {
				c.Close()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("listener not ready on " + port)
	}
	first, latest, pkg := wirelessFixture(t)
	image := os.Getenv("SPYDER_TEST_AVD_IMAGE")
	if image == "" {
		image = "system-images;android-37.1;google_apis_ps16k;arm64-v8a"
	}
	avd := exec.CommandContext(t.Context(), filepath.Join(sdk, "cmdline-tools/latest/bin/avdmanager"), "create", "avd", "-n", "spyder_t326", "-k", image)
	avd.Stdin = strings.NewReader("no\n")
	if out, err := avd.CombinedOutput(); err != nil {
		t.Fatalf("create AVD: %v: %s", err, out)
	}
	server := exec.Command("adb", "-L", "tcp:"+adbPort, "--one-device", "spyder-no-usb", "server", "nodaemon")
	server.Env = append(os.Environ(), "ADB_SERVER_SOCKET=tcp:"+adbPort)
	start(server, adbPort)
	start(exec.Command(filepath.Join(sdk, "emulator/emulator"), "-avd", "spyder_t326", "-port", "5638", "-no-window", "-no-snapshot", "-no-audio", "-no-boot-anim", "-gpu", "swiftshader"), "5638")
	deadline := time.Now().Add(3 * time.Minute)
	for {
		out, _ := exec.CommandContext(t.Context(), "adb", "-s", serial, "shell", "getprop", "sys.boot_completed").Output()
		if strings.TrimSpace(string(out)) == "1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("AVD not ready: %s", run("adb", "devices", "-l"))
		}
		time.Sleep(time.Second)
	}
	const bin = "../../bin/spyder"
	// usbmuxstub isolates the iOS protocol. Also exclude xcrun and
	// ioreg so the daemon's background census cannot list host devices.
	daemon := exec.Command(bin, "serve", "--addr", addr)
	daemon.Env = append(os.Environ(), "PATH="+filepath.Join(sdk, "platform-tools"))
	start(daemon, spyPort)
	query := func() string { return run(bin, "installed-version", alias, pkg, "--json") }
	run(bin, "install", alias, first)
	run("adb", "-s", serial, "install", "-r", latest)
	run("adb", "-s", serial, "shell", "am", "start", "-W", "-n", pkg+"/android.app.Activity")
	pid := func() string { return run("adb", "-s", serial, "shell", "pidof", pkg) }
	before := pid()
	raw, err := os.ReadFile(latest)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(raw))
	var got struct {
		standing.Installed
		Recorded struct {
			Path   string
			Digest string `json:"verified_sha256"`
		}
	}
	if out := query(); json.Unmarshal([]byte(out), &got) != nil || got.VersionName != "2" || got.VersionCode != "1" || got.APKSHA256 != want || got.Recorded.Path != first || got.UpdatedAt.IsZero() {
		t.Fatal(out)
	}
	t.Log("live query saw the replacement with stale ledger", want)
	later := time.Now()
	if !later.After(got.UpdatedAt) {
		t.Fatal("fixture must appear newer than the installation")
	}
	if err := os.Chtimes(latest, later, later); err != nil {
		t.Fatal(err)
	}
	var reports atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reports.Add(1) }))
	defer hook.Close()
	run(bin, "order", "add", "--device", alias, "--bundle-id", pkg, "--glob", latest, "--when", "usable", "--webhook-url", hook.URL)
	deadline = time.Now().Add(time.Minute)
	for {
		var orders []standing.Order
		out := run(bin, "order", "list")
		if err := json.Unmarshal([]byte(out), &orders); err != nil || len(orders) != 1 {
			t.Fatal(out)
		}
		status := orders[0].Status[alias]
		if status.State == standing.StateUpToDate && status.Installs == 0 && status.Observed != nil && status.Observed.APKSHA256 == want {
			break
		}
		if time.Now().After(deadline) || status.Installs != 0 || reports.Load() != 0 {
			t.Fatal(out)
		}
		time.Sleep(250 * time.Millisecond)
	}
	got.Recorded.Path = ""
	if out := query(); json.Unmarshal([]byte(out), &got) != nil || got.Recorded.Path != latest || got.Recorded.Digest != want || before == "" || pid() != before || reports.Load() != 0 {
		t.Fatalf("replacement or stale ledger: %s", out)
	}
	t.Logf("reconciled SHA-256, PID %s survived, zero order installs or reports", before)
}

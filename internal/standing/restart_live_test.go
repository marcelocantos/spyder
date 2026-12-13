// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package standing

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/labtest"
)

// Run in the lab pool with a disposable spyder_t315 AVD and the demo
// APK. Start a private adb server with USB disabled and stop only the
// child process we own. The shared lab server must survive this test.
func TestServerRestartRetriesInstall_Live(t *testing.T) {
	apk := os.Getenv("SPYDER_LIVE_T315_APK")
	if apk == "" {
		t.Skip("set SPYDER_LIVE_T315_APK to BouncingBall")
	}
	const id = "emulator-5582"
	const pkg = "com.marcelocantos.spyder.bouncingball"
	ident, err := device.ReadAPKIdentity(apk)
	if err != nil || ident.Package != pkg {
		t.Fatalf("expected the demo APK: %v %v", ident, err)
	}
	if os.Getenv("ANDROID_AVD_HOME") == "" || os.Getenv("ANDROID_HOME") == "" {
		t.Fatal("need a private AVD home and SDK")
	}
	for _, port := range []string{"5582", "5583"} {
		ln, err := net.Listen("tcp4", "127.0.0.1:"+port)
		if err != nil {
			t.Fatal(err)
		}
		ln.Close()
	}
	labtest.ReserveName(t, id)
	start := func(cmd *exec.Cmd) func() {
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		t.Cleanup(stop)
		return stop
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	if port == "5037" {
		t.Fatal("refusing the shared server port")
	}
	socket := "tcp:127.0.0.1:" + port
	t.Setenv("ADB_MDNS_AUTO_CONNECT", "0")
	t.Setenv("ADB_SERVER_SOCKET", socket)
	t.Setenv("ANDROID_ADB_SERVER_PORT", port)
	server := func() (func(), int) {
		cmd := exec.Command("adb", "-L", "tcp:"+port, "--one-device", "spyder-no-usb", "server", "nodaemon")
		// adb accepts a host on client sockets only. A tcp:port
		// listener defaults to loopback unless -a is given.
		cmd.Env = append(os.Environ(), "ADB_SERVER_SOCKET=tcp:"+port)
		stop := start(cmd)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			c, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, time.Second)
			if err == nil {
				c.Close()
				return stop, cmd.Process.Pid
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("private adb did not listen")
		return nil, 0
	}
	stop, firstPID := server()
	start(exec.Command(filepath.Join(os.Getenv("ANDROID_HOME"), "emulator", "emulator"), "-avd", "spyder_t315", "-port", "5582", "-read-only", "-no-window", "-no-snapshot", "-no-audio", "-no-boot-anim", "-gpu", "swiftshader"))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	ready := func(pid int) string {
		for ctx.Err() == nil {
			gen := device.ConnectionID(ctx, "android", id)
			if gen != "" {
				if !strings.HasPrefix(gen, fmt.Sprintf("android:%d:transport_id:", pid)) {
					t.Fatalf("unexpected server %q", gen)
				}
				if ok, _, _ := device.Reachable(ctx, "android", id); ok {
					return gen
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s on private server %d", id, pid)
		return ""
	}
	first := ready(firstPID)
	a := device.NewAndroidAdapter()
	// One manual setup on the disposable AVD, then test the actual
	// unattended installer. The fixture always offers the same build.
	if err := a.InstallAppContext(device.WithInteractive(ctx), id, apk); err != nil {
		t.Fatal(err)
	}
	d := DeviceRef{Alias: id, ID: id, Platform: "android"}
	w := newWorld()
	w.build.Path, w.build.BundleID, w.build.VersionCode = apk, pkg, ident.VersionCode
	args := w.args(filepath.Join(t.TempDir(), "orders.json"))
	args.Connection = device.ConnectionID
	attempts := 0
	args.Install = func(ctx context.Context, o Order, ref DeviceRef, b Build, confirm Confirm) (string, error) {
		attempts++
		if ref != d || b.Path != apk || o.BundleID != pkg {
			return "", errors.New("fixture changed")
		}
		if attempts == 1 {
			return "", errors.New("injected hard failure")
		}
		return "", device.InstallGuarded(device.WithUnattended(ctx), ctx, a, id, apk, confirm)
	}
	m, err := Open(args)
	if err != nil {
		t.Fatal(err)
	}
	req := order(d)
	req.BundleID, req.Launch, req.Source.Glob = pkg, false, apk
	o, err := m.Add(req)
	if err != nil {
		t.Fatal(err)
	}
	m.checkOrder(ctx, o, d, 1)
	f := m.records[o.ID].Failures[id]
	if f.Connection != first {
		t.Fatalf("failure not bound to initial server: %+v", f)
	}
	f.At = time.Now().Add(-2 * retryGap)
	m.records[o.ID].Failures[id] = f
	m.checkOrder(ctx, o, d, 1)
	if attempts != 1 {
		t.Fatal("same attachment retried")
	}
	stop()
	_, secondPID := server()
	second := ready(secondPID)
	t.Logf("before=%s after=%s unchanged epoch=1", first, second)
	if firstPID == secondPID || strings.Split(first, ":")[3] != strings.Split(second, ":")[3] {
		t.Fatal("did not exercise transport ID reuse")
	}
	m.checkOrder(ctx, o, d, 1)
	st := m.List()[0].Status[id]
	installed, err := a.AppVersion(ctx, id, pkg)
	t.Logf("attempts=%d order=%+v installed=%+v", attempts, st, installed)
	if err != nil || attempts != 2 || st.State != StateInstalled || installed.Build != ident.VersionCode {
		t.Fatalf("retry did not install demo: %v", err)
	}
}

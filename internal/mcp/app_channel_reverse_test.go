// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
package mcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
)

func TestUSBAndroidAppChannelReverseHandshake(t *testing.T) {
	oldReverse := reverseAppChannel
	t.Cleanup(func() { reverseAppChannel = oldReverse })
	var mapped, removed int
	reverseAppChannel = func(_ context.Context, id string, port int) (func() error, error) {
		if id != "SERIAL" {
			t.Fatalf("id=%s", id)
		}
		mapped = port
		return func() error { removed = port; return nil }, nil
	}
	h := newHandlerWithStubs(t, nil, nil)
	h.appChannel = appchannel.NewManager()
	t.Cleanup(h.appChannel.Close)
	env, err := h.ensureAppChannelEnv(context.Background(), nil, "android", "SERIAL", "com.example.app")
	if err != nil {
		t.Fatal(err)
	}
	l, ok := h.appChannel.LookupKeyed(appchannel.AppKey{DeviceID: "SERIAL", BundleID: "com.example.app"})
	if !ok || mapped != l.Port {
		t.Fatalf("missing mapping: listener=%v mapped=%d", ok, mapped)
	}
	if want := fmt.Sprintf("127.0.0.1:%d", mapped); env["SPYDER_APP_CHANNEL"] != want {
		t.Fatalf("injection=%s want %s", env["SPYDER_APP_CHANNEL"], want)
	}
	assertNotLANReachable(t, mapped)
	c := dialSmoke(t, l.Port, []string{appchannel.MethodPing})
	defer c.close()
	_ = waitForAppSession(t, h)
	_, err = h.ensureAppChannelEnv(context.Background(), nil, "android", "SERIAL", "com.example.app")
	if err != nil {
		t.Fatal(err)
	}
	l.Stop()
	if removed != mapped {
		t.Fatalf("reverse mapping not removed: got %d want %d", removed, mapped)
	}
}

func assertNotLANReachable(t *testing.T, port int) {
	t.Helper()
	// The listener's bound address is exposed by dialing: checking a private
	// interface IP must fail even on a host where no firewall is configured.
	hosts, err := appchannelLANHosts()
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range hosts {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 100000000)
		if err == nil {
			conn.Close()
			t.Fatalf("LAN host %s can dial loopback-only port %d", host, port)
		}
	}
}

func TestUSBAndroidReverseFailureNeverFallsBackToLAN(t *testing.T) {
	old := reverseAppChannel
	t.Cleanup(func() { reverseAppChannel = old })
	reverseAppChannel = func(context.Context, string, int) (func() error, error) { return nil, errors.New("USB unavailable") }
	h := newHandlerWithStubs(t, nil, nil)
	h.appChannel = appchannel.NewManager()
	t.Cleanup(h.appChannel.Close)
	_, err := h.ensureAppChannelEnv(context.Background(), nil, "android", "SERIAL", "com.example.app")
	if err == nil || !strings.Contains(err.Error(), "USB unavailable") {
		t.Fatalf("err=%v", err)
	}
}

func TestUSBAndroidLaunchInstallsReverseBeforeApp(t *testing.T) {
	old := reverseAppChannel
	t.Cleanup(func() { reverseAppChannel = old })
	mapped := 0
	reverseAppChannel = func(_ context.Context, id string, port int) (func() error, error) {
		mapped = port
		return func() error { return nil }, nil
	}
	var injected string
	android := &stubAdapter{launchApp: func(id, bundle string, env map[string]string) error {
		injected = env["SPYDER_APP_CHANNEL"]
		if mapped == 0 {
			t.Fatal("launch preceded reverse")
		}
		if injected != fmt.Sprintf("127.0.0.1:%d", mapped) {
			t.Fatalf("env=%s", injected)
		}
		return nil
	}}
	h := newHandlerWithStubs(t, nil, android)
	h.appChannel = appchannel.NewManager()
	t.Cleanup(h.appChannel.Close)
	r := dispatchJSON(t, h, "launch_app", map[string]any{"device": "Raspberry", "bundle_id": "com.example.app"})
	if r.IsError {
		t.Fatalf("launch: %s", resultText(t, &r))
	}
	assertNotLANReachable(t, mapped)
	c := dialSmoke(t, mapped, []string{appchannel.MethodPing})
	defer c.close()
	_ = waitForAppSession(t, h)
}

func TestPhysicalIOSAppChannelIsLANBound(t *testing.T) {
	t.Setenv("SPYDER_APP_CHANNEL_HOST", "192.168.1.217")
	h := newHandlerWithStubs(t, nil, nil)
	h.appChannel = appchannel.NewManager()
	t.Cleanup(h.appChannel.Close)
	env, err := h.ensureAppChannelEnv(context.Background(), nil, "ios", "00008103-001122334455667A", "com.example.app")
	if err != nil {
		t.Fatal(err)
	}
	l, ok := h.appChannel.LookupKeyed(appchannel.AppKey{DeviceID: "00008103-001122334455667A", BundleID: "com.example.app"})
	if !ok || env["SPYDER_APP_CHANNEL"] != fmt.Sprintf("192.168.1.217:%d", l.Port) {
		t.Fatalf("env=%v listener=%v", env, ok)
	}
	hosts, err := appchannelLANHosts()
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) == 0 {
		t.Skip("no LAN interface available")
	}
	if l.BindHost() == "" {
		// 192.168.1.217 is not an address of this machine, so the listener
		// fell back to every interface: any LAN address reaches it.
		conn, err := net.Dial("tcp", net.JoinHostPort(hosts[0], strconv.Itoa(l.Port)))
		if err != nil {
			t.Fatalf("iOS listener not reachable on LAN interface: %v", err)
		}
		conn.Close()
		return
	}
	// The address is this machine's: the listener answers on it and on no
	// other interface.
	conn, err := net.Dial("tcp", env["SPYDER_APP_CHANNEL"])
	if err != nil {
		t.Fatalf("iOS listener not reachable on its injected address: %v", err)
	}
	conn.Close()
	for _, other := range append(hosts, "127.0.0.1") {
		if other == l.BindHost() {
			continue
		}
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(other, strconv.Itoa(l.Port)), time.Second); err == nil {
			c.Close()
			t.Fatalf("iOS listener bound to %s also answers on %s", l.BindHost(), other)
		}
	}
}

func TestAndroidLANExceptionIsPerSerial(t *testing.T) {
	t.Setenv("SPYDER_APP_CHANNEL_ANDROID_LAN_SERIALS", " A23, OTHER ")
	t.Setenv("SPYDER_APP_CHANNEL_HOST", "192.168.1.217")
	old := reverseAppChannel
	t.Cleanup(func() { reverseAppChannel = old })
	mapped := 0
	reverseAppChannel = func(context.Context, string, int) (func() error, error) {
		mapped++
		return func() error { return nil }, nil
	}
	h := newHandlerWithStubs(t, nil, nil)
	h.appChannel = appchannel.NewManager()
	t.Cleanup(h.appChannel.Close)
	lan, err := h.ensureAppChannelEnv(context.Background(), nil, "android", "A23", "com.example.app")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(lan["SPYDER_APP_CHANNEL"], "192.168.1.217:") || mapped != 0 {
		t.Fatalf("LAN exception=%v reverse=%d", lan, mapped)
	}
	usb, err := h.ensureAppChannelEnv(context.Background(), nil, "android", "USB_GOOD", "com.example.app")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(usb["SPYDER_APP_CHANNEL"], "127.0.0.1:") || mapped != 1 {
		t.Fatalf("USB unaffected=%v reverse=%d", usb, mapped)
	}
}

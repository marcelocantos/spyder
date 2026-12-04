// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
)

type fakeIOSForwarder struct {
	localPort           int
	gotLocal, gotDevice int
	unfwdCalls          int
}

func (f *fakeIOSForwarder) ForwardTCP(id string, localPort, devicePort int) (device.PortForward, error) {
	f.gotLocal, f.gotDevice = localPort, devicePort
	return device.PortForward{
		Serial:     id,
		LocalPort:  f.localPort,
		DevicePort: devicePort,
	}, nil
}

func (f *fakeIOSForwarder) UnforwardTCP(id string, localPort int) error {
	f.unfwdCalls++
	return nil
}

func TestSetupPlayerRelayForward_AndroidReverseAndCleanup(t *testing.T) {
	origRev := reverseStreamRelay
	origUnrev := unreverseStreamRelay
	t.Cleanup(func() {
		reverseStreamRelay = origRev
		unreverseStreamRelay = origUnrev
	})

	var revID string
	var revPort int
	var unrevCalled bool
	reverseStreamRelay = func(id string, port int) error {
		revID, revPort = id, port
		return nil
	}
	unreverseStreamRelay = func(id string, port int) error {
		if id == "SERIAL123" && port == 3030 {
			unrevCalled = true
		}
		return nil
	}

	addr, cleanup, err := setupPlayerRelayForward(nil, "android", "SERIAL123", 3030)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if addr != "127.0.0.1:3030" {
		t.Fatalf("addr = %q, want 127.0.0.1:3030", addr)
	}
	if revID != "SERIAL123" || revPort != 3030 {
		t.Fatalf("reverse called with (%q, %d)", revID, revPort)
	}
	if cleanup == nil {
		t.Fatal("expected non-nil cleanup for Android reverse")
	}
	cleanup()
	if !unrevCalled {
		t.Fatal("cleanup did not call unreverseStreamRelay")
	}
}

func TestSetupPlayerRelayForward_IOSUsbmuxSpliceAndCleanup(t *testing.T) {
	// Loopback backend standing in for spyder's loopback relay.
	relayLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen relay: %v", err)
	}
	defer relayLn.Close()
	go func() {
		for {
			c, err := relayLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	relayPort := relayLn.Addr().(*net.TCPAddr).Port

	// Fake usbmux listener standing in for iOS player's 127.0.0.1:3039 listener.
	devLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen dev: %v", err)
	}
	defer devLn.Close()
	devPort := devLn.Addr().(*net.TCPAddr).Port

	fwd := &fakeIOSForwarder{localPort: devPort}
	addr, cleanup, err := setupPlayerRelayForward(fwd, "ios", "00008110-0014182E0AC2801E", relayPort)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if addr != "usbmux:3039" {
		t.Fatalf("addr = %q, want usbmux:3039", addr)
	}
	if fwd.gotLocal != 0 || fwd.gotDevice != 3039 {
		t.Fatalf("ForwardTCP(local, device) = (%d, %d), want (0, 3039)", fwd.gotLocal, fwd.gotDevice)
	}
	if cleanup == nil {
		t.Fatal("expected non-nil cleanup for iOS usbmux splice")
	}

	_ = devLn.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
	devConn, err := devLn.Accept()
	if err != nil {
		t.Fatalf("dev accept: %v", err)
	}
	defer devConn.Close()
	if _, err := devConn.Write([]byte("GET /ws/wire HTTP/1.1\r\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len("GET /ws/wire HTTP/1.1\r\n"))
	if _, err := io.ReadFull(devConn, buf); err != nil {
		t.Fatalf("read echo through splice: %v", err)
	}
	if string(buf) != "GET /ws/wire HTTP/1.1\r\n" {
		t.Fatalf("echo = %q", string(buf))
	}

	cleanup()
	if fwd.unfwdCalls != 1 {
		t.Fatalf("UnforwardTCP calls = %d, want 1", fwd.unfwdCalls)
	}
}

func TestPlayerBundleIDForVariant(t *testing.T) {
	if got := playerBundleIDForVariant("ios", "landscape"); got != "com.spyder.player.land" {
		t.Fatalf("got %q", got)
	}
	if got := playerBundleIDForVariant("ios", "portrait"); got != "com.spyder.player.port" {
		t.Fatalf("got %q", got)
	}
	if got := playerBundleIDForVariant("ios", "any"); got != "com.spyder.player" {
		t.Fatalf("got %q", got)
	}
	if got := playerBundleIDForVariant("android", "landscape"); got != "com.spyder.player" {
		t.Fatalf("got %q", got)
	}
}

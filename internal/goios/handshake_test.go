// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package goios

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios"
)

// hungTunnel accepts connections and never says anything: a wedged
// tunnel, as Pippa's was on 2026-12-13.
func hungTunnel(t *testing.T) (port int, accepted *atomic.Int32) {
	return hungListener(t, "tcp4", "127.0.0.1:0")
}

func hungListener(t *testing.T, network, addr string) (port int, accepted *atomic.Int32) {
	t.Helper()
	l, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	accepted = &atomic.Int32{}
	var held []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			held = append(held, c) // read nothing, answer nothing
		}
	}()
	t.Cleanup(func() {
		l.Close()
		for _, c := range held {
			c.Close()
		}
	})
	return l.Addr().(*net.TCPAddr).Port, accepted
}

// The RSD handshake against a tunnel that accepts and then hangs must
// return by its deadline, and give the device's initializer lock back,
// so the next resolve of the device is not queued behind it for ever.
func TestHungHandshakeReturnsAndReleasesTheInitializerLock(t *testing.T) {
	old := handshakeTimeout
	handshakeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = old })
	port, accepted := hungTunnel(t)
	dev := ios.DeviceEntry{UserspaceTUN: true, UserspaceTUNHost: "127.0.0.1", UserspaceTUNPort: port}
	r := New("", 0)
	const udid = "00008103-000D39301A6A201E"

	start := time.Now()
	err := r.WithDeviceInitializer(udid, func() error {
		_, err := rsdHandshake(context.Background(), "fd00::1", 58783, dev)
		return err
	})
	if !errors.Is(err, ErrHandshakeTimeout) {
		t.Fatalf("err = %v, want ErrHandshakeTimeout", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the hung handshake took %v to give up", took)
	}
	if accepted.Load() == 0 {
		t.Fatal("the test tunnel never saw the connection; the test does not exercise the hang")
	}
	release, ok := r.TryDeviceInitializer(udid)
	if !ok {
		t.Fatal("the initializer lock is still held after the handshake gave up")
	}
	release()
}

// The same, through a kernel TUN interface (no userspace tunnel): the
// connection to the device's address itself hangs.
func TestHungHandshakeOverADirectTUNReturns(t *testing.T) {
	old := handshakeTimeout
	handshakeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = old })
	port, accepted := hungListener(t, "tcp6", "[::1]:0")
	start := time.Now()
	_, err := rsdHandshake(context.Background(), "::1", port, ios.DeviceEntry{})
	if !errors.Is(err, ErrHandshakeTimeout) {
		t.Fatalf("err = %v, want ErrHandshakeTimeout", err)
	}
	if took := time.Since(start); took > 3*time.Second || accepted.Load() == 0 {
		t.Fatalf("took %v, accepted %d", took, accepted.Load())
	}
}

// Cancelling the caller ends the handshake at once.
func TestHandshakeEndsWithItsContext(t *testing.T) {
	port, _ := hungTunnel(t)
	dev := ios.DeviceEntry{UserspaceTUN: true, UserspaceTUNHost: "127.0.0.1", UserspaceTUNPort: port}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := rsdHandshake(ctx, "fd00::1", 58783, dev); done <- err }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a cancelled handshake kept going")
	}
}

// The handshake message is read as go-ios reads it, and a malformed one
// is an error, not a panic.
func TestParseRSDHandshake(t *testing.T) {
	ok := map[string]any{
		"MessageType": "Handshake",
		"Properties":  map[string]any{"UniqueDeviceID": "UDID"},
		"Services":    map[string]any{"com.apple.instruments": map[string]any{"Port": "50123"}},
	}
	r, err := parseRSDHandshake(ok)
	if err != nil || r.Udid != "UDID" || r.Services["com.apple.instruments"].Port != 50123 {
		t.Fatalf("r=%+v err=%v", r, err)
	}
	for name, m := range map[string]map[string]any{
		"no udid":       {"MessageType": "Handshake"},
		"wrong message": {"MessageType": "Other", "Properties": map[string]any{"UniqueDeviceID": "U"}},
		"bad port":      {"MessageType": "Handshake", "Properties": map[string]any{"UniqueDeviceID": "U"}, "Services": map[string]any{"s": map[string]any{"Port": 7}}},
	} {
		if _, err := parseRSDHandshake(m); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

// After resolveTimeoutsBeforeRecovery timeouts in a row on one device,
// the resolver recovers it: a fresh initializer lock (so a holder stuck
// for good no longer queues anyone), and a re-established tunnel. Not
// while the whole host is wedged, and a success resets the count.
func TestRepeatedResolveTimeoutsRecoverTheDevice(t *testing.T) {
	r := New("", 0)
	var reestablished atomic.Int32
	r.reestablishFn = func(string) error { reestablished.Add(1); return nil }
	const udid = "UDID-A"
	// Something holds the device's lock for good.
	stuck := r.deviceInit(udid)
	stuck.Lock()

	r.noteResolve(udid, true)
	r.noteResolve(udid, false) // a success in between resets the count
	r.noteResolve(udid, true)
	r.noteResolve(udid, true)
	time.Sleep(50 * time.Millisecond)
	if reestablished.Load() != 0 {
		t.Fatal("recovered before resolveTimeoutsBeforeRecovery timeouts in a row")
	}
	r.noteResolve(udid, true)
	deadline := time.Now().Add(2 * time.Second)
	for reestablished.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reestablished.Load() != 1 {
		t.Fatalf("re-established %d times, want once", reestablished.Load())
	}
	release, ok := r.TryDeviceInitializer(udid)
	if !ok {
		t.Fatal("the device's initializer is still the stuck one")
	}
	release()

	// While the host is wedged, per-device recovery is left alone.
	r2 := New("", 0)
	r2.hostWedged = func() bool { return true }
	var re2 atomic.Int32
	r2.reestablishFn = func(string) error { re2.Add(1); return nil }
	for range resolveTimeoutsBeforeRecovery {
		r2.noteResolve("UDID-B", true)
	}
	time.Sleep(100 * time.Millisecond)
	if re2.Load() != 0 {
		t.Fatal("recovered one device while the whole host was wedged")
	}
}

// A resolve that times out says so in a way callers can recognise, and
// counts towards the device's recovery.
func TestResolveTimeoutIsRecognisable(t *testing.T) {
	old := resolveTimeoutsBeforeRecovery
	resolveTimeoutsBeforeRecovery = 1
	t.Cleanup(func() { resolveTimeoutsBeforeRecovery = old })
	var reestablished atomic.Int32
	r := New("", 0)
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	r.resolveFn = func(string) (ios.DeviceEntry, int, error) { <-block; return ios.DeviceEntry{}, 0, nil }
	r.hostWedged = func() bool { return false }
	r.reestablishFn = func(string) error { reestablished.Add(1); return nil }
	done := make(chan error, 1)
	go func() { _, _, err := r.resolveWithTimeoutContext(context.Background(), "UDID-C"); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrResolveTimeout) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(resolveTimeout + 5*time.Second):
		t.Fatal("no timeout")
	}
	deadline := time.Now().Add(2 * time.Second)
	for reestablished.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reestablished.Load() != 1 {
		t.Fatal("the timeout did not count towards the device's recovery")
	}
}

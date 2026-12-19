// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package goios

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/tunnel"
)

func TestMain(m *testing.M) {
	// Resolve failures snapshot the USB stack through devicectl. That
	// probe is the diagnostic, not what these tests decide, and a slow
	// probe on an attached device blows the timeout budget.
	captureWedge = func(string, string) {}
	os.Exit(m.Run())
}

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
	done := make(chan struct{})
	go func() {
		defer close(done)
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
		<-done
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

// fakeResolveDeps makes r.resolve run without a device: usbmux says the
// device is there (iOS 17+), the tunnel registry gives an address, and
// handshake answers as the device at that address.
func fakeResolveDeps(t *testing.T, r *Resolver, handshake func() (ios.RsdHandshakeResponse, error)) (enriched *atomic.Int32) {
	t.Helper()
	enriched = &atomic.Int32{}
	oldGet, oldValues, oldEnrich, oldHS := getDeviceFn, getValuesFn, enrichFn, rsdHandshakeFn
	t.Cleanup(func() { getDeviceFn, getValuesFn, enrichFn, rsdHandshakeFn = oldGet, oldValues, oldEnrich, oldHS })
	getDeviceFn = func(udid string) (ios.DeviceEntry, error) { return ios.DeviceEntry{}, nil }
	getValuesFn = func(ios.DeviceEntry) (ios.GetAllValuesResponse, error) {
		var v ios.GetAllValuesResponse
		v.Value.ProductVersion = "27.2"
		return v, nil
	}
	r.tunnelInfoFn = func(string) (tunnel.Tunnel, error) {
		return tunnel.Tunnel{Address: "fd00::1", RsdPort: 58783}, nil
	}
	rsdHandshakeFn = func(context.Context, string, int, ios.DeviceEntry) (ios.RsdHandshakeResponse, error) {
		return handshake()
	}
	enrichFn = func(udid, address string, p ios.RsdHandshakeResponse) (ios.DeviceEntry, error) {
		enriched.Add(1)
		return ios.DeviceEntry{}, nil
	}
	return enriched
}

// Round 4, finding 1: the device at the far end of the tunnel must prove
// it is the one asked for. Another device answering is refused before
// enrichment, nothing is cached, and the error says which device answered.
func TestAnotherDeviceAnsweringTheHandshakeIsRefused(t *testing.T) {
	r := New("", 0)
	const pippa, jevons = "00008103-000D39301A6A201E", "00008130-0009702E1110001C"
	enriched := fakeResolveDeps(t, r, func() (ios.RsdHandshakeResponse, error) {
		return ios.RsdHandshakeResponse{Udid: jevons}, nil
	})
	_, _, err := r.SessionWithVersion(pippa)
	if !errors.Is(err, ErrIdentityMismatch) || !strings.Contains(err.Error(), jevons) {
		t.Fatalf("err = %v, want an identity mismatch naming the device that answered", err)
	}
	if enriched.Load() != 0 {
		t.Fatal("the wrong device's services were enriched under the requested UDID")
	}
	r.mu.Lock()
	_, cached := r.cache[pippa]
	r.mu.Unlock()
	if cached {
		t.Fatal("the wrong device was cached")
	}
	// The same device, written without the dash, is the same device.
	fakeResolveDeps(t, r, func() (ios.RsdHandshakeResponse, error) {
		return ios.RsdHandshakeResponse{Udid: strings.ReplaceAll(strings.ToLower(pippa), "-", "")}, nil
	})
	if _, _, err := r.SessionWithVersion(pippa); err != nil {
		t.Fatalf("the right device was refused: %v", err)
	}
}

// Round 4, finding 4: a handshake that gives up on its own (before the
// outer resolve timeout) counts towards recovery, through the resolver.
func TestHandshakeTimeoutsCountTowardsRecoveryThroughTheResolver(t *testing.T) {
	r := New("", 0)
	r.hostWedged = func() bool { return false }
	var reestablished atomic.Int32
	r.reestablishFn = func(string) error { reestablished.Add(1); return nil }
	fakeResolveDeps(t, r, func() (ios.RsdHandshakeResponse, error) {
		return ios.RsdHandshakeResponse{}, fmt.Errorf("%w after 13s: read: i/o timeout", ErrHandshakeTimeout)
	})
	for i := range resolveTimeoutsBeforeRecovery {
		if _, _, err := r.SessionWithVersion("UDID-H"); !errors.Is(err, ErrHandshakeTimeout) {
			t.Fatalf("resolve %d: err = %v", i, err)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for reestablished.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reestablished.Load() != 1 {
		t.Fatalf("re-established %d times after %d handshake timeouts", reestablished.Load(), resolveTimeoutsBeforeRecovery)
	}
}

// Round 4, finding 5: a recovery decided on old timeouts does not tear
// down a session that has succeeded since, and does not replace an
// initializer lock nobody is stuck in.
func TestRecoveryLeavesANewerHealthySessionAlone(t *testing.T) {
	r := New("", 0)
	r.hostWedged = func() bool { return false }
	var reestablished, invalidated atomic.Int32
	r.reestablishFn = func(string) error { reestablished.Add(1); return nil }
	r.SetOnInvalidate(func(string) { invalidated.Add(1) })
	healthy := false
	fakeResolveDeps(t, r, func() (ios.RsdHandshakeResponse, error) {
		if healthy {
			return ios.RsdHandshakeResponse{Udid: "UDID-G"}, nil
		}
		return ios.RsdHandshakeResponse{}, ErrHandshakeTimeout
	})
	// Hold the resolution slot so the recovery, once decided, has to wait.
	release := r.claim("UDID-G")
	for range resolveTimeoutsBeforeRecovery - 1 {
		r.noteResolve("UDID-G", true)
	}
	r.mu.Lock()
	gen := r.gen["UDID-G"]
	r.mu.Unlock()
	r.noteResolve("UDID-G", true) // decided now, at gen
	// Meanwhile a resolve succeeds.
	r.mu.Lock()
	r.gen["UDID-G"] = gen + 1
	r.mu.Unlock()
	release()
	time.Sleep(200 * time.Millisecond)
	if reestablished.Load() != 0 || invalidated.Load() != 0 {
		t.Fatalf("a newer session was torn down: reestablished=%d invalidated=%d", reestablished.Load(), invalidated.Load())
	}
	// Without a newer success it recovers, and an initializer nobody
	// holds is kept.
	before := r.deviceInit("UDID-G")
	for range resolveTimeoutsBeforeRecovery {
		r.noteResolve("UDID-G", true)
	}
	deadline := time.Now().Add(3 * time.Second)
	for reestablished.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reestablished.Load() != 1 {
		t.Fatal("did not recover")
	}
	if r.deviceInit("UDID-G") != before {
		t.Fatal("replaced an initializer lock that nobody held")
	}
}

// diagnosticsInLock counts diagnostics run while the initializer lock
// was held (a mutation test of the round-4 fix increments it).
var diagnosticsInLock atomic.Int32

// Round 4, finding 3: after a failed handshake the device's initializer
// lock is released before diagnostics run (they query usbmux, which may
// be the thing that is wedged).
func TestHandshakeDiagnosticsRunOutsideTheLock(t *testing.T) {
	r := New("", 0)
	r.hostWedged = func() bool { return false }
	r.reestablishFn = func(string) error { return nil }
	fakeResolveDeps(t, r, func() (ios.RsdHandshakeResponse, error) {
		return ios.RsdHandshakeResponse{}, errors.New("RSD handshake: read: connection reset")
	})
	if _, _, err := r.resolve("UDID-D"); err == nil {
		t.Fatal("no error")
	}
	if diagnosticsInLock.Load() != 0 {
		t.Fatal("diagnostics ran inside the initializer lock")
	}
	release, ok := r.TryDeviceInitializer("UDID-D")
	if !ok {
		t.Fatal("the lock is still held after the failed handshake")
	}
	release()
}

func TestBadTunnelPreludeNeverDials(t *testing.T) {
	port, n := hungTunnel(t)
	dev := ios.DeviceEntry{UserspaceTUN: true, UserspaceTUNHost: "127.0.0.1", UserspaceTUNPort: port}
	for _, a := range []string{"", "not-an-IP", "127.0.0.1", "::1%zone"} {
		if _, err := dialRSD(t.Context(), a, 123, dev, time.Now().Add(time.Second)); err == nil || !strings.Contains(err.Error(), "invalid userspace") {
			t.Fatalf("%q: %v", a, err)
		}
	}
	if n.Load() != 0 {
		t.Fatal("opened a tunnel for an invalid target")
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func startDialInForTest(t *testing.T, authorize func(context.Context, net.Addr) (string, error)) (*Manager, string) {
	t.Helper()
	m := NewManager()
	t.Cleanup(m.Close)
	d, err := m.StartDialIn([]string{"127.0.0.1:0"}, DialInConfig{
		Authorize: authorize,
		Resolve:   func(net.Addr, string, *Hello) string { return "dev-1" },
	})
	if err != nil {
		t.Fatalf("StartDialIn: %v", err)
	}
	t.Cleanup(d.Close)
	return m, d.Addrs()[0]
}

func allowAll(context.Context, net.Addr) (string, error) { return "loopback", nil }

func waitKeyedSession(t *testing.T, m *Manager, key AppKey) *Session {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if l, ok := m.LookupKeyed(key); ok {
			if ss := l.Sessions(); len(ss) > 0 {
				return ss[0]
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no session under %+v", key)
	return nil
}

// A dial-in session lands under the same (device, bundle) key a spyder
// launch would use, so every keyed lookup and Call works unchanged.
func TestDialInSessionIsKeyedAndCallable(t *testing.T) {
	m, addr := startDialInForTest(t, allowAll)
	app := newFakeAppHello(t, addr, Hello{AppName: "game", AppVersion: "1", BundleID: "com.example.game",
		Methods: MethodDescriptors("echo")})
	defer app.close()
	app.on("echo", func(p []byte) (any, error) { return map[string]string{"ok": "yes"}, nil })

	s := waitKeyedSession(t, m, AppKey{DeviceID: "dev-1", BundleID: "com.example.game"})
	if !s.DialIn || s.Peer != "loopback" {
		t.Fatalf("session DialIn=%v Peer=%q", s.DialIn, s.Peer)
	}
	if got, ok := m.GetSession(s.ID); !ok || got != s {
		t.Fatalf("GetSession(%s) missing", s.ID)
	}
	raw, err := s.Call(context.Background(), "echo", nil, time.Second)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	var out map[string]string
	if err := UnpackParams(raw, &out); err != nil || out["ok"] != "yes" {
		t.Fatalf("result %v %v", out, err)
	}
}

func TestDialInRefusedPeerNeverHandshakes(t *testing.T) {
	_, addr := startDialInForTest(t, func(context.Context, net.Addr) (string, error) {
		return "", errors.New("not ours")
	})
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	hello, _ := PackParams(Hello{AppName: "x", BundleID: "b"})
	_ = WriteFrame(conn, &Envelope{ID: 1, Method: MethodHello, Params: hello})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if env, err := ReadFrame(conn); err == nil {
		t.Fatalf("refused peer got a reply: %+v", env)
	}
}

func TestDialInWithoutBundleIDIsDropped(t *testing.T) {
	m, addr := startDialInForTest(t, allowAll)
	app := newFakeAppHello(t, addr, Hello{AppName: "nobundle"})
	defer app.close()
	time.Sleep(100 * time.Millisecond)
	if n := len(m.Sessions()); n != 0 {
		t.Fatalf("sessions = %d, want 0", n)
	}
}

// A spyder launch for an app that already dialled in gets a real port on
// the same keyed listener; the dial-in session stays.
func TestLaunchAfterDialInBindsSocket(t *testing.T) {
	m, addr := startDialInForTest(t, allowAll)
	app := newFakeAppHello(t, addr, Hello{AppName: "g", BundleID: "com.example.g"})
	defer app.close()
	key := AppKey{DeviceID: "dev-1", BundleID: "com.example.g"}
	waitKeyedSession(t, m, key)
	l, created, err := m.AcquireListener(key, false)
	if err != nil || created {
		t.Fatalf("AcquireListener: created=%v err=%v", created, err)
	}
	if l.Port == 0 {
		t.Fatal("launch got no port")
	}
	if len(l.Sessions()) != 1 {
		t.Fatalf("dial-in session lost: %d", len(l.Sessions()))
	}
	l.Stop()
}

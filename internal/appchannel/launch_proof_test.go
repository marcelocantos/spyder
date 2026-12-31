// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"fmt"
	"net"
	"testing"
	"time"
)

// nonLoopbackIPv4 is an address of this machine that is not loopback, or
// "" when it has none (then the tests that need one are skipped).
func nonLoopbackIPv4(t *testing.T) string {
	t.Helper()
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
			return ipn.IP.To4().String()
		}
	}
	return ""
}

// helloOn dials addr, sends a hello signed with token, and reports whether
// spyder acknowledged it.
func helloOn(t *testing.T, addr, token string) (acked bool, conn net.Conn) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	params, _ := PackParams(&Hello{AppName: "t", AppVersion: "1", Nonce: testNonce, LaunchProof: LaunchProof(token, testNonce, "")})
	if err := WriteFrame(conn, &Envelope{ID: 1, Method: MethodHello, Params: params}); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	env, err := ReadFrame(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read hello response: %v", err)
	}
	if env.Error != nil {
		_ = conn.Close()
		if env.Error.Code != ErrCodeInvalidParams {
			t.Fatalf("unexpected hello error: %v", env.Error)
		}
		return false, nil
	}
	return true, conn
}

// A listener for a physical device is bound to the one address chosen for
// it: it answers there and nowhere else, not even on loopback.
func TestLaunchListenerBindsOnlyTheChosenAddress(t *testing.T) {
	host := nonLoopbackIPv4(t)
	if host == "" {
		t.Skip("no non-loopback IPv4 address on this machine")
	}
	m := NewManager()
	t.Cleanup(m.Close)
	l, created, err := m.AcquireListenerOn(AppKey{DeviceID: "ipad", BundleID: "com.example.g"}, host)
	if err != nil || !created {
		t.Fatalf("AcquireListenerOn: created=%v err=%v", created, err)
	}
	if l.BindHost() != host {
		t.Fatalf("BindHost = %q, want %q", l.BindHost(), host)
	}
	if got := l.Connectivity().ListenAddress; got != fmt.Sprintf("%s:%d", host, l.Port) {
		t.Fatalf("listening on %s, want %s:%d", got, host, l.Port)
	}
	if c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", l.Port), time.Second); err == nil {
		_ = c.Close()
		t.Fatal("the listener also answers on loopback: it is bound to more than the chosen address")
	}
	addr := fmt.Sprintf("%s:%d", host, l.Port)
	if acked, _ := helloOn(t, addr, ""); acked {
		t.Error("keyed LAN listener accepted a hello without a token")
	}
	if acked, c := helloOn(t, addr, l.LaunchToken()); !acked {
		t.Fatal("the launched app's hello was refused on the chosen address")
	} else {
		defer c.Close()
	}
	// A second launch with the same address keeps the listener.
	again, created, err := m.AcquireListenerOn(AppKey{DeviceID: "ipad", BundleID: "com.example.g"}, host)
	if err != nil || created || again != l {
		t.Fatalf("second acquire: same=%v created=%v err=%v", again == l, created, err)
	}
	// Loopback and the emulator's host alias stay loopback listeners.
	for _, bind := range []string{"127.0.0.1", "10.0.2.2", ""} {
		lo, _, err := m.AcquireListenerOn(AppKey{DeviceID: "sim" + bind, BundleID: "com.example.g"}, bind)
		if err != nil || lo.BindHost() != "" || lo.lan {
			t.Fatalf("bind %q: lan=%v bind=%q err=%v, want a loopback listener", bind, lo.lan, lo.BindHost(), err)
		}
	}
	if _, _, err := m.AcquireListenerOn(AppKey{DeviceID: "x", BundleID: "com.example.g"}, "0.0.0.0"); err == nil {
		t.Fatal("AcquireListenerOn accepted the every-interface address")
	}
}

func TestLaunchTokenProvesTheApp(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	l, err := m.Start(StartParams{Owner: "t", LAN: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Stop)
	addr := fmt.Sprintf("127.0.0.1:%d", l.Port)
	proofOf := func(conn net.Conn) string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			for _, s := range l.Sessions() {
				if s.conn.RemoteAddr().String() == conn.LocalAddr().String() {
					if s.HelloInfo().LaunchProof != "" {
						t.Fatal("session metadata retained the launch proof")
					}
					return s.Proof
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("session not listed")
		return ""
	}

	if len(l.LaunchToken()) != 32 {
		t.Fatal("launch token is not 16 random bytes as hex")
	}
	if acked, _ := helloOn(t, addr, "0123456789abcdef0123456789abcdef"); acked {
		t.Fatal("a hello with a wrong launch token was accepted")
	}
	acked, good := helloOn(t, addr, l.LaunchToken())
	if !acked {
		t.Fatal("a hello with the launch token was refused")
	}
	if got := proofOf(good); got != ProofLaunchToken {
		t.Fatalf("proof = %q, want %q", got, ProofLaunchToken)
	}
	_ = good.Close()
	if acked, _ := helloOn(t, addr, l.LaunchToken()); acked {
		t.Fatal("accepted reused hello nonce")
	}

	// A subsequent connection must authenticate even after a good hello.
	if acked, _ := helloOn(t, addr, ""); acked {
		t.Fatal("LAN listener accepted a hello without a token")
	}

	lo, err := m.Start(StartParams{Owner: "t"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lo.Stop)
	if acked, c := helloOn(t, fmt.Sprintf("127.0.0.1:%d", lo.Port), ""); !acked {
		t.Fatal("a loopback listener refused a hello without a token")
	} else {
		_ = c.Close()
	}
}

// Connections that never say hello are bounded: past the cap a new one is
// closed at once, and the app can still get in when one gives up.
func TestLaunchListenerCapsPendingConnections(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	l, err := m.Start(StartParams{Owner: "t"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Stop)
	addr := fmt.Sprintf("127.0.0.1:%d", l.Port)
	var idle []net.Conn
	for range maxLaunchPending {
		c, err := net.DialTimeout("tcp4", addr, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		idle = append(idle, c)
		defer c.Close()
	}
	// Wait until every idle connection holds a slot.
	deadline := time.Now().Add(2 * time.Second)
	for len(l.pendingHello) < maxLaunchPending && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(l.pendingHello) != maxLaunchPending {
		t.Fatalf("pending = %d, want %d", len(l.pendingHello), maxLaunchPending)
	}
	extra, err := net.DialTimeout("tcp4", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	_ = extra.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := extra.Read(make([]byte, 1)); err == nil {
		t.Fatal("a connection past the cap was not closed")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("a connection past the cap was left open")
	}
	// One idle peer goes away; the app gets in.
	_ = idle[0].Close()
	deadline = time.Now().Add(2 * time.Second)
	for len(l.pendingHello) >= maxLaunchPending && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if acked, c := helloOn(t, addr, ""); !acked {
		t.Fatal("the app could not join after a slot was freed")
	} else {
		_ = c.Close()
	}
}

func TestHandshakeRequiresGate(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	_ = server.SetWriteDeadline(time.Now().Add(time.Second))
	s := &Session{conn: server}
	params, _ := PackParams(&Hello{AppName: "game"})
	go func() { _ = WriteFrame(client, &Envelope{ID: 1, Method: MethodHello, Params: params}) }()
	if err := s.handshakeChecked(nil); err == nil || err.Error() != "appchannel: missing hello gate" {
		t.Fatalf("nil gate: %v", err)
	}
}

func TestLaunchMACVector(t *testing.T) {
	// OpenSSL reference shared with ge's peer proof test.
	const token = "0123456789abcdef0123456789abcdef"
	const want = "18a2a0295573543209c8c14dab20e104494f8cf9fc43367904d40ee0325fd2e3"
	if LaunchProof(token, testNonce, "com.example.g") != want {
		t.Fatal("wrong launch MAC encoding")
	}
	l := &Listener{token: token, lan: true}
	check := l.checkLaunchToken(&Session{})
	if check(&Hello{Nonce: testNonce, BundleID: "other", LaunchProof: want}) == nil {
		t.Fatal("proof accepted for another bundle")
	}
	if check(&Hello{Nonce: "short", LaunchProof: LaunchProof(token, "short", "")}) == nil {
		t.Fatal("invalid nonce accepted")
	}
	if err := check(&Hello{Nonce: testNonce, BundleID: "com.example.g", LaunchProof: want}); err != nil {
		t.Fatal(err)
	}
}

func TestLaunchReplayWindow(t *testing.T) {
	l := &Listener{lan: true, token: "0123456789abcdef0123456789abcdef"}
	check := l.checkLaunchToken(&Session{})
	submit := func(i int) error {
		n := fmt.Sprintf("%064x", i)
		return check(&Hello{Nonce: n, LaunchProof: LaunchProof(l.token, n, "")})
	}
	const window = 256
	for i := 0; i <= window; i++ {
		if err := submit(i); err != nil {
			t.Fatal(err)
		}
	}
	if len(l.usedNonces) != window {
		t.Errorf("retained %d nonces", len(l.usedNonces))
	}
	for i := 1; i <= window; i++ {
		if submit(i) == nil {
			t.Fatalf("accepted replay %d", i)
		}
	}
	if err := submit(0); err != nil {
		t.Fatalf("oldest not evicted: %v", err)
	}
}

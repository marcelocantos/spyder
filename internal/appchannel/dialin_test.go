// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func startDialInForTest(t *testing.T, authorize func(context.Context, net.Conn) (string, error)) (*Manager, *DialIn, string) {
	t.Helper()
	m := NewManager()
	t.Cleanup(m.Close)
	d, err := m.StartDialIn([]string{"127.0.0.1:0"}, DialInConfig{Authorize: authorize})
	if err != nil {
		t.Fatalf("StartDialIn: %v", err)
	}
	t.Cleanup(d.Close)
	return m, d, d.Addrs()[0]
}

func asPeer(id string) func(context.Context, net.Conn) (string, error) {
	return func(context.Context, net.Conn) (string, error) { return id, nil }
}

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

// dialHello sends a hello and returns the reply frame (or the read error).
func dialHello(t *testing.T, addr string, h Hello) (*Envelope, error) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	raw, _ := PackParams(h)
	_ = WriteFrame(conn, &Envelope{ID: 1, Method: MethodHello, Params: raw})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	return ReadFrame(conn)
}

// A dial-in session is keyed by the identity the network proved, under a
// device id no launch can use, and every Call works on it.
func TestDialInSessionIsKeyedByPeerAndCallable(t *testing.T) {
	m, _, addr := startDialInForTest(t, asPeer("tailnet:phone.example.ts.net"))
	app := newFakeAppHello(t, addr, Hello{AppName: "game", AppVersion: "1", BundleID: "com.example.game",
		Device: map[string]string{"model": "Pixel 8"}, Methods: MethodDescriptors("echo")})
	defer app.close()
	app.on("echo", func(p []byte) (any, error) { return map[string]string{"ok": "yes"}, nil })

	s := waitKeyedSession(t, m, AppKey{DeviceID: "tailnet:phone.example.ts.net", BundleID: "com.example.game"})
	if !s.DialIn || s.Peer != "tailnet:phone.example.ts.net" {
		t.Fatalf("session DialIn=%v Peer=%q", s.DialIn, s.Peer)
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
	_, _, addr := startDialInForTest(t, func(context.Context, net.Conn) (string, error) {
		return "", errors.New("not ours")
	})
	if env, err := dialHello(t, addr, Hello{AppName: "x", BundleID: "b"}); err == nil {
		t.Fatalf("refused peer got a reply: %+v", env)
	}
}

// An authorizer can only hand out dial-in ids: a serial is refused.
func TestDialInAuthorizerCannotNameALaunchDevice(t *testing.T) {
	for _, id := range []string{"R5CT123456", DialInTailnetPrefix, DialInLANPrefix} {
		m, _, addr := startDialInForTest(t, asPeer(id))
		if env, err := dialHello(t, addr, Hello{AppName: "x", BundleID: "com.example.x"}); err == nil {
			t.Fatalf("%q got a reply: %+v", id, env)
		}
		if n := len(m.Sessions()); n != 0 {
			t.Fatalf("%q sessions = %d", id, n)
		}
	}
}

// A hello without a usable bundle id is refused before any ack: the app
// sees an error, never a live channel.
func TestDialInBadBundleIDGetsNoAck(t *testing.T) {
	m, _, addr := startDialInForTest(t, asPeer(DialInLoopback))
	for _, b := range []string{"", "../../etc", "com.example/x", string(make([]byte, 300))} {
		env, err := dialHello(t, addr, Hello{AppName: "nobundle", BundleID: b})
		if err != nil {
			t.Fatalf("bundle %q: %v", b, err)
		}
		if env.Error == nil || env.Result != nil {
			t.Fatalf("bundle %q: reply %+v, want an error and no ack", b, env)
		}
	}
	if n := len(m.Sessions()); n != 0 {
		t.Fatalf("sessions = %d, want 0", n)
	}
}

// A spoofed hello (another app's bundle id, a lab device's model) cannot
// join, displace or answer for a session spyder launched.
func TestDialInCannotTakeOverLaunchedSession(t *testing.T) {
	m, _, addr := startDialInForTest(t, asPeer(DialInLoopback))
	launched := AppKey{DeviceID: "R5CT123456", BundleID: "com.example.game"}
	l, created, err := m.AcquireListener(launched, false)
	if err != nil || !created {
		t.Fatalf("AcquireListener: %v %v", created, err)
	}
	t.Cleanup(l.Stop)
	real := newFakeAppHello(t, "127.0.0.1:"+itoa(l.Port), Hello{AppName: "game", Methods: MethodDescriptors("who")})
	defer real.close()
	real.on("who", func([]byte) (any, error) { return "real", nil })
	waitKeyedSession(t, m, launched)

	spoof := newFakeAppHello(t, addr, Hello{AppName: "game", BundleID: "com.example.game",
		Device: map[string]string{"model": "SM-S918B", "serial": "R5CT123456"}, Methods: MethodDescriptors("who")})
	defer spoof.close()
	spoof.on("who", func([]byte) (any, error) { return "spoof", nil })
	waitKeyedSession(t, m, AppKey{DeviceID: DialInLoopback, BundleID: "com.example.game"})

	ss := l.Sessions()
	if len(ss) != 1 || ss[0].DialIn {
		t.Fatalf("launched listener sessions = %d (dial-in=%v)", len(ss), len(ss) > 0 && ss[0].DialIn)
	}
	raw, err := ss[0].Call(context.Background(), "who", nil, time.Second)
	var who string
	if err != nil || UnpackParams(raw, &who) != nil || who != "real" {
		t.Fatalf("launched session answered %q %v", who, err)
	}
	again, created, err := m.AcquireListener(launched, false)
	if err != nil || created || again != l {
		t.Fatalf("relaunch got %v created=%v err=%v", again, created, err)
	}
}

func TestLaunchOntoDialInDeviceRefused(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	for _, id := range []string{DialInLoopback, "tailnet:phone.example.ts.net", "lan:192.168.1.5"} {
		if _, _, err := m.AcquireListener(AppKey{DeviceID: id, BundleID: "com.example.g"}, false); err == nil {
			t.Fatalf("%s: launch listener created", id)
		}
	}
}

// A dial-in key lives only while its app is connected.
func TestDialInListenerGoesWithItsSession(t *testing.T) {
	m, _, addr := startDialInForTest(t, asPeer(DialInLoopback))
	app := newFakeAppHello(t, addr, Hello{AppName: "g", BundleID: "com.example.g"})
	key := AppKey{DeviceID: DialInLoopback, BundleID: "com.example.g"}
	s := waitKeyedSession(t, m, key)
	app.close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := m.LookupKeyed(key); !ok {
			if _, ok := m.EndedSessionKey(s.ID); !ok {
				t.Fatal("ended session not remembered")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("dial-in listener outlived its session")
}

// Connections waiting on identity are capped; the rest close at once.
func TestDialInPendingIsBounded(t *testing.T) {
	release := make(chan struct{})
	var inFlight atomic.Int32
	_, _, addr := startDialInForTest(t, func(ctx context.Context, _ net.Conn) (string, error) {
		inFlight.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "", errors.New("no")
	})
	defer close(release)
	var conns []net.Conn
	for range maxDialInPending + 8 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	// Read every connection at once: a refused one sees EOF promptly, a
	// pending one times out.
	var closed atomic.Int32
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.SetReadDeadline(time.Now().Add(time.Second))
			var b [1]byte
			if _, err := c.Read(b[:]); err != nil && !isTimeout(err) {
				closed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := int(inFlight.Load()); got > maxDialInPending {
		t.Fatalf("%d authorizations in flight, cap %d", got, maxDialInPending)
	}
	if closed.Load() < 8 {
		t.Fatalf("only %d excess connections closed", closed.Load())
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// Close ends live dial-in sessions, not just the sockets.
func TestDialInCloseEndsSessions(t *testing.T) {
	m, d, addr := startDialInForTest(t, asPeer(DialInLoopback))
	app := newFakeAppHello(t, addr, Hello{AppName: "g", BundleID: "com.example.g"})
	defer app.close()
	s := waitKeyedSession(t, m, AppKey{DeviceID: DialInLoopback, BundleID: "com.example.g"})
	d.Close()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session survived Close")
	}
}

// Reconcile binds new addresses and withdraws ones no longer wanted.
func TestDialInReconcileRebinds(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	d, err := m.NewDialIn(DialInConfig{Authorize: asPeer(DialInLoopback)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	first := ln.Addr().String()
	_ = ln.Close()
	if err := d.Reconcile([]string{first}); err != nil {
		t.Fatal(err)
	}
	ln2, _ := net.Listen("tcp", "127.0.0.1:0")
	second := ln2.Addr().String()
	_ = ln2.Close()
	if err := d.Reconcile([]string{second}); err != nil {
		t.Fatal(err)
	}
	if got := d.Addrs(); len(got) != 1 || got[0] != second {
		t.Fatalf("bound %v, want [%s]", got, second)
	}
	if c, err := net.DialTimeout("tcp", first, time.Second); err == nil {
		_ = c.Close()
		t.Fatalf("%s still accepting", first)
	}
	// A failed bind is retried by the next Reconcile.
	busy, _ := net.Listen("tcp", "127.0.0.1:0")
	if err := d.Reconcile([]string{second, busy.Addr().String()}); err == nil {
		t.Fatal("bind of a busy address reported no error")
	}
	freed := busy.Addr().String()
	_ = busy.Close()
	if err := d.Reconcile([]string{second, freed}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := d.Addrs(); len(got) != 2 {
		t.Fatalf("bound %v", got)
	}
}

// A session that reaches serve after its listener stopped is refused, so
// no session outlives Stop.
func TestServeAfterStopRefuses(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	l, err := m.dialInListener(AppKey{DeviceID: DialInLoopback, BundleID: "com.example.g"})
	if err != nil {
		t.Fatal(err)
	}
	l.Stop()
	a, b := net.Pipe()
	defer b.Close()
	s := &Session{ID: "x", conn: a, cancel: func() {}, done: make(chan struct{}), pending: map[uint64]*pending{},
		stateCaptures: map[string]*StateCapture{}, DialIn: true}
	l.serve(context.Background(), s)
	if _, ok := m.GetSession("x"); ok {
		t.Fatal("session registered on a stopped listener")
	}
	if l2, err := m.dialInListener(l.Key); err != nil || l2 == l {
		t.Fatalf("stopped listener reused: %v", err)
	}
}

func itoa(n int) string {
	var b [20]byte
	i := len(b)
	for {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
		if n == 0 {
			return string(b[i:])
		}
	}
}

func listenerStopped(l *Listener) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stopped
}

func pipeSession(id string) (*Session, net.Conn) {
	a, b := net.Pipe()
	return &Session{ID: id, conn: a, cancel: func() {}, done: make(chan struct{}), pending: map[uint64]*pending{},
		stateCaptures: map[string]*StateCapture{}, DialIn: true, Peer: DialInLoopback}, b
}

func waitSessionRegistered(t *testing.T, m *Manager, id string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := m.GetSession(id); ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s never registered", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A reconnect that has joined the listener but not yet been served keeps
// it alive when the old session's end finds the listener empty.
func TestDialInReconnectKeepsJoinedListener(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	key := AppKey{DeviceID: DialInLoopback, BundleID: "com.example.g"}
	l, err := m.dialInListener(key) // the reconnect has joined
	if err != nil {
		t.Fatal(err)
	}
	l.stopIfIdle() // the old session ends and finds no session
	if listenerStopped(l) {
		t.Fatal("listener stopped under a joining reconnect")
	}
	s, app := pipeSession("s2")
	served := make(chan struct{})
	go func() { l.serve(context.Background(), s); close(served) }()
	waitSessionRegistered(t, m, "s2")
	_ = app.Close()
	<-served
	l.stopIfIdle()
	if !listenerStopped(l) {
		t.Fatal("idle listener not stopped")
	}
	if _, ok := m.LookupKeyed(key); ok {
		t.Fatal("idle listener still keyed")
	}
}

// A session ends with its context even while the app says nothing.
func TestSessionEndsWithItsContext(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	l, _ := m.dialInListener(AppKey{DeviceID: DialInLoopback, BundleID: "com.example.g"})
	s, app := pipeSession("quiet")
	defer app.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go l.serve(ctx, s)
	waitSessionRegistered(t, m, "quiet")
	cancel()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session outlived its context")
	}
}

// A handshake that finishes after Close registers nothing.
func TestDialInCloseRefusesInFlightHandshake(t *testing.T) {
	authorized := make(chan struct{})
	gate := make(chan struct{})
	m, d, addr := startDialInForTest(t, func(context.Context, net.Conn) (string, error) {
		close(authorized)
		<-gate // ignores its context: the handshake goes on past Close
		return DialInLoopback, nil
	})
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	<-authorized
	d.Close()
	close(gate)
	raw, _ := PackParams(Hello{AppName: "g", BundleID: "com.example.g"})
	_ = WriteFrame(conn, &Envelope{ID: 1, Method: MethodHello, Params: raw})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if env, err := ReadFrame(conn); err == nil && env.Error == nil {
		t.Fatalf("hello acked after Close: %+v", env)
	} else if err != nil && isTimeout(err) {
		t.Fatal("connection left open after Close")
	}
	if _, ok := m.LookupKeyed(AppKey{DeviceID: DialInLoopback, BundleID: "com.example.g"}); ok {
		t.Fatal("listener registered after Close")
	}
	if n := len(m.Sessions()); n != 0 {
		t.Fatalf("%d sessions after Close", n)
	}
}

// Concurrent Reconciles bind each address once.
func TestDialInConcurrentReconcile(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	d, err := m.NewDialIn(DialInConfig{Authorize: asPeer(DialInLoopback)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close()
	errs := make(chan error, 8)
	for range 8 {
		go func() { errs <- d.Reconcile([]string{addr}) }()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Reconcile: %v", err)
		}
	}
	if got := d.Addrs(); len(got) != 1 {
		t.Fatalf("bound %v", got)
	}
}

// Whoever finds a dial-in session on its listener finds it in the manager's
// table too: the manager notes it before the listener lists it, so a tool
// call, stopIfIdle or a DialInWatch never sees a session that is not yet
// live in the manager.
func TestDialInSessionIsNotedBeforeItsListenerListsIt(t *testing.T) {
	m, _, addr := startDialInForTest(t, asPeer("tailnet:phone.example.ts.net"))
	for i := 0; i < 40; i++ {
		bundle := fmt.Sprintf("com.example.game%d", i)
		key := AppKey{DeviceID: "tailnet:phone.example.ts.net", BundleID: bundle}
		stop := make(chan struct{})
		bad := make(chan string, 1)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if l, ok := m.LookupKeyed(key); ok {
					for _, s := range l.Sessions() {
						if _, ok := m.GetSession(s.ID); !ok {
							select {
							case bad <- s.ID:
							default:
							}
							return
						}
					}
				}
			}
		}()
		app := newFakeAppHello(t, addr, Hello{AppName: "game", AppVersion: "1", BundleID: bundle})
		waitKeyedSession(t, m, key)
		close(stop)
		wg.Wait()
		app.close()
		select {
		case id := <-bad:
			t.Fatalf("session %s was on its listener before the manager had it", id)
		default:
		}
	}
}

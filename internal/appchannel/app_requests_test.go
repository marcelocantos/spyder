// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmihailenco/msgpack/v5"
)

func rawHello(t *testing.T, addr string, h Hello) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	p, _ := PackParams(h)
	if err := WriteFrame(conn, &Envelope{ID: 1, Method: MethodHello, Params: p}); err != nil {
		t.Fatal(err)
	}
	if ack, err := ReadFrame(conn); err != nil || ack.Error != nil {
		t.Fatalf("hello: %v %+v", err, ack)
	}
	return conn
}

func testHandler(calls *atomic.Int32) RequestHandler {
	return func(ctx context.Context, s *Session, method string, params msgpack.RawMessage) (any, error) {
		calls.Add(1)
		switch method {
		case "echo_bundle":
			return map[string]any{"bundle": s.BundleID()}, nil
		case "nothing":
			return nil, nil
		case "block":
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, &RPCError{Code: ErrCodeMethodNotFound, Message: "no " + method}
	}
}

func roundTrip(t *testing.T, conn net.Conn, id uint64, method string) *Envelope {
	t.Helper()
	if err := WriteFrame(conn, &Envelope{ID: id, Method: method}); err != nil {
		t.Fatal(err)
	}
	resp, err := ReadFrame(conn)
	if err != nil || resp.ID != id {
		t.Fatalf("%s: %v %+v", method, err, resp)
	}
	return resp
}

// A dial-in app's request reaches the installed handler with its session, and
// the reply carries the handler's result or error code.
func TestAppRequestsReachTheHandler(t *testing.T) {
	var calls atomic.Int32
	m, _, addr := startDialInForTest(t, asPeer(DialInLoopback))
	m.SetRequestHandler(testHandler(&calls))
	conn := rawHello(t, addr, Hello{AppName: "a", BundleID: "com.example.app"})
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	resp := roundTrip(t, conn, 7, "echo_bundle")
	var got map[string]string
	if resp.Error != nil || UnpackParams(resp.Result, &got) != nil || got["bundle"] != "com.example.app" {
		t.Fatalf("echo: %+v %v", resp, got)
	}
	if resp := roundTrip(t, conn, 8, "nothing"); resp.Error != nil || !resp.IsResponse() {
		t.Fatalf("nil result must still be a response: %+v", resp)
	}
	if resp := roundTrip(t, conn, 9, "missing"); resp.Error == nil || resp.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("missing: %+v", resp)
	}
}

// A launched app's session never reaches the handler, whatever listener it
// came in on: only an authorized dial-in session is serviced (B1).
func TestLaunchSessionsAreNeverServiced(t *testing.T) {
	var calls atomic.Int32
	m := NewManager()
	t.Cleanup(m.Close)
	m.SetRequestHandler(testHandler(&calls))
	l, err := m.Start(StartParams{Owner: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Stop)
	conn := rawHello(t, "127.0.0.1:"+strconv.Itoa(l.Port), Hello{AppName: "a", BundleID: "com.example.app"})
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	for i, method := range []string{"echo_bundle", MethodBuildOffer, MethodBuildChunk} {
		resp := roundTrip(t, conn, uint64(10+i), method)
		if resp.Error == nil || resp.Error.Code != ErrCodeMethodNotFound {
			t.Fatalf("%s on a launch session: %+v", method, resp)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("handler ran %d times for a launch session", n)
	}
}

// Without a handler spyder answers method-not-found, as before.
func TestAppRequestsWithoutHandler(t *testing.T) {
	_, _, addr := startDialInForTest(t, asPeer(DialInLoopback))
	conn := rawHello(t, addr, Hello{AppName: "a", BundleID: "com.example.app"})
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if resp := roundTrip(t, conn, 3, MethodBuildOffer); resp.Error == nil || resp.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("%+v", resp)
	}
}

// An app past its in-flight bound loses the session; the read loop never
// blocks writing it a refusal. A handler's context ends with the session.
func TestAppRequestsOverTheBoundCloseTheSession(t *testing.T) {
	var calls atomic.Int32
	m, _, addr := startDialInForTest(t, asPeer(DialInLoopback))
	m.SetRequestHandler(testHandler(&calls))
	conn := rawHello(t, addr, Hello{AppName: "a", BundleID: "com.example.app"})
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	for i := 0; i <= maxAppRequests; i++ {
		if err := WriteFrame(conn, &Envelope{ID: uint64(20 + i), Method: "block"}); err != nil {
			t.Fatal(err)
		}
	}
	// The blocked handlers end when the session does and their replies are
	// dropped with it; the connection reads EOF, not a reply.
	for {
		env, err := ReadFrame(conn)
		if err != nil {
			break
		}
		if env.IsResponse() && env.Error == nil {
			t.Fatalf("unexpected success %+v", env)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(m.Sessions()) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(m.Sessions()); n != 0 {
		t.Fatalf("%d sessions live after the bound was exceeded", n)
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"net"
	"strconv"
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

// An app's request reaches the installed handler with its session, and the
// reply carries the handler's result or error code.
func TestAppRequestsReachTheHandler(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	m.SetRequestHandler(func(_ context.Context, s *Session, method string, params msgpack.RawMessage) (any, error) {
		switch method {
		case "echo_bundle":
			return map[string]any{"bundle": s.BundleID()}, nil
		case "nothing":
			return nil, nil
		}
		return nil, &RPCError{Code: ErrCodeMethodNotFound, Message: "no " + method}
	})
	l, err := m.Start(StartParams{Owner: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Stop)
	conn := rawHello(t, "127.0.0.1:"+strconv.Itoa(l.Port), Hello{AppName: "a", BundleID: "com.example.app"})
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	if err := WriteFrame(conn, &Envelope{ID: 7, Method: "echo_bundle"}); err != nil {
		t.Fatal(err)
	}
	resp, err := ReadFrame(conn)
	if err != nil || resp.ID != 7 || resp.Error != nil {
		t.Fatalf("echo: %v %+v", err, resp)
	}
	var got map[string]string
	if err := UnpackParams(resp.Result, &got); err != nil || got["bundle"] != "com.example.app" {
		t.Fatalf("result %v %v", got, err)
	}

	if err := WriteFrame(conn, &Envelope{ID: 8, Method: "nothing"}); err != nil {
		t.Fatal(err)
	}
	resp, err = ReadFrame(conn)
	if err != nil || resp.ID != 8 || resp.Error != nil || !resp.IsResponse() {
		t.Fatalf("nil result must still be a response: %v %+v", err, resp)
	}

	if err := WriteFrame(conn, &Envelope{ID: 9, Method: "missing"}); err != nil {
		t.Fatal(err)
	}
	resp, err = ReadFrame(conn)
	if err != nil || resp.Error == nil || resp.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("missing: %v %+v", err, resp)
	}
}

// Without a handler spyder answers method-not-found, as before.
func TestAppRequestsWithoutHandler(t *testing.T) {
	_, l := startManagerAndListener(t)
	conn := rawHello(t, "127.0.0.1:"+strconv.Itoa(l.Port), Hello{AppName: "a"})
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := WriteFrame(conn, &Envelope{ID: 3, Method: MethodBuildOffer}); err != nil {
		t.Fatal(err)
	}
	resp, err := ReadFrame(conn)
	if err != nil || resp.Error == nil || resp.Error.Code != ErrCodeMethodNotFound {
		t.Fatalf("%v %+v", err, resp)
	}
}

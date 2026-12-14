// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package goios

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
)

// A daemon that does not own the tunnel never force-drops a device's
// tunnel in it: that tunnel carries the owner's resident runners
// (🎯T334).
func TestTunnelClient_NeverDropsTunnels(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	host, portStr, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)

	SetTunnelClient(true)
	defer SetTunnelClient(false)
	r := New(host, port)
	if err := r.ReestablishTunnel("UDID"); !errors.Is(err, ErrTunnelNotOwned) {
		t.Fatalf("ReestablishTunnel = %v, want ErrTunnelNotOwned", err)
	}
	if err := r.DropTunnel("UDID"); err != nil {
		t.Fatalf("DropTunnel = %v", err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("client sent %d requests to the owner's registry", n)
	}
}

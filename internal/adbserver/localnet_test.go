// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func resetLocalNet(t *testing.T) {
	t.Helper()
	t.Setenv("SPYDER_DATA_DIR", t.TempDir())
	localNet.Lock()
	localNet.st = LocalNetwork{}
	localNet.saved = time.Time{}
	localNet.Unlock()
	select {
	case <-localNet.heal:
	default:
	}
}

// Spyder reaches the phone but the adb server does not: the server is
// the fault, doctor can read it, and a restart is requested.
func TestNoRouteSpyderReachesIsServerFault(t *testing.T) {
	resetLocalNet(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	why := noteNoRoute(context.Background(), "127.0.0.1:1", "PHONE1", ln.Addr().String())
	if !strings.Contains(why, "no Local Network access") || strings.Contains(why, "reconnect USB") {
		t.Fatalf("reason = %q", why)
	}
	select {
	case <-localNet.heal:
	default:
		t.Fatal("no restart requested")
	}
	st, err := LoadLocalNetwork()
	if err != nil || st.State != LocalNetServerDenied || st.Device != "PHONE1" {
		t.Fatalf("recorded %+v, %v", st, err)
	}
	noteReachable("PHONE1", ln.Addr().String())
	if st, _ := LoadLocalNetwork(); st.State != LocalNetOK {
		t.Fatalf("after a verified attachment the state is %q", st.State)
	}
}

// Nobody reaches it: say so, point at the setting, and do not restart
// the server, which would not help.
func TestNoRouteNobodyReachesIsHostFault(t *testing.T) {
	resetLocalNet(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	why := noteNoRoute(context.Background(), "127.0.0.1:1", "PHONE1", addr)
	if !strings.Contains(why, "neither Spyder nor") || !strings.Contains(why, "Local Network") {
		t.Fatalf("reason = %q", why)
	}
	select {
	case <-localNet.heal:
		t.Fatal("restart requested although Spyder cannot reach the phone either")
	default:
	}
}

// The restart waits while anything would be disturbed, then stops the
// server exactly once.
func TestHealWaitsForIdle(t *testing.T) {
	resetLocalNet(t)
	old := idlePoll
	idlePoll = 20 * time.Millisecond
	defer func() { idlePoll = old }()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	adb := filepath.Join(dir, "adb")
	if err := os.WriteFile(adb, []byte("#!/bin/sh\necho \"$@\" >> "+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var busy atomic.Int32
	busy.Store(3)
	s := New(Args{Adb: adb, Addr: "127.0.0.1:1", Idle: func() string {
		if busy.Add(-1) >= 0 {
			return "1 reservation(s)"
		}
		return ""
	}})
	updateLocalNet(func(st *LocalNetwork) { st.State = LocalNetServerDenied })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.heal(ctx)
	localNet.heal <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(log); len(b) > 0 {
			if string(b) != "kill-server\n" {
				t.Fatalf("adb calls %q", b)
			}
			if busy.Load() >= 0 {
				t.Fatal("restarted while busy")
			}
			if !s.healing.Load() {
				t.Fatal("restart not marked as Spyder's own")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server never restarted after going idle")
}

// A start that loses the race to another client still counts as up
// when a server answers.
func TestStartLosingTheRaceIsNotAFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 16)
			_, _ = c.Read(buf)
			_, _ = c.Write([]byte("OKAY"))
			c.Close()
		}
	}()
	dir := t.TempDir()
	adb := filepath.Join(dir, "adb")
	if err := os.WriteFile(adb, []byte("#!/bin/sh\necho 'ADB server didn'\\''t ACK' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := New(Args{Adb: adb, Addr: ln.Addr().String()})
	if err := s.start(context.Background()); err != nil {
		t.Fatalf("start = %v, want nil while a server answers", err)
	}
	ln.Close()
	if err := s.start(context.Background()); err == nil {
		t.Fatal("start = nil with no server answering")
	}
}

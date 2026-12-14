// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package iostunnel

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/paths"
)

// recordFor writes s's ownership record as daemonPID would have.
func recordFor(t *testing.T, s *Supervisor, tunnelPID, daemonPID int) {
	t.Helper()
	old := selfPID
	selfPID = func() int { return daemonPID }
	s.writeRecord(tunnelPID, "/opt/homebrew/Cellar/spyder/0.113.0/libexec/spyder/ios")
	selfPID = old
}

func spyderProc(pid int) proc {
	return proc{PID: pid, PPID: 1, Args: []string{"/Users/x/.local/libexec/pinned/spyder/bin/spyder", "serve"}}
}

// fakeRegistry serves the tunnel registry's /tunnels on a loopback port.
func fakeRegistry(t *testing.T) int {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/tunnels", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// fakeProcs stubs the process table, the registry port's listener and
// signals for adopted pids. listener 0 means the listener is whichever
// single orphaned tunnel is in procs (the common shape of these tests).
type fakeProcs struct {
	mu       sync.Mutex
	procs    []proc
	alive    map[int]bool
	signals  []syscall.Signal
	listener int
}

// testDaemonPID is this test process as the supervisor sees itself.
const testDaemonPID = 99999

// deadDaemonPID wrote a record and has since exited.
const deadDaemonPID = 4242

func installFakeProcs(t *testing.T, f *fakeProcs) {
	t.Helper()
	t.Setenv(paths.DataDirEnv, t.TempDir())
	oldList, oldAlive, oldSignal, oldGrace, oldListener, oldSelf := listProcs, pidAlive, signalPID, stopGrace, portListener, selfPID
	selfPID = func() int { return testDaemonPID }
	portListener = func(int) (int, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.listener != 0 {
			return f.listener, nil
		}
		found := 0
		for _, p := range f.procs {
			if isOrphanTunnel(p) && f.alive[p.PID] {
				if found != 0 {
					return 0, errors.New("two listeners")
				}
				found = p.PID
			}
		}
		if found == 0 {
			return 0, errors.New("no listener")
		}
		return found, nil
	}
	t.Cleanup(func() { portListener, selfPID = oldListener, oldSelf })
	listProcs = func() ([]proc, error) { f.mu.Lock(); defer f.mu.Unlock(); return f.procs, nil }
	pidAlive = func(pid int) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.alive[pid] }
	signalPID = func(pid int, sig syscall.Signal) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.signals = append(f.signals, sig)
		if sig == syscall.SIGTERM || sig == syscall.SIGKILL {
			f.alive[pid] = false
		}
		return nil
	}
	stopGrace = 200 * time.Millisecond
	t.Cleanup(func() { listProcs, pidAlive, signalPID, stopGrace = oldList, oldAlive, oldSignal, oldGrace })
}

func tunnelProc(pid, ppid int) proc {
	return proc{PID: pid, PPID: ppid, Args: []string{"/opt/homebrew/Cellar/spyder/0.113.0/libexec/spyder/ios", "tunnel", "start", "--userspace"}}
}

// Only the tunnel a now-exited daemon recorded is taken over (🎯T334).
// A launchd parent alone proves nothing: a running daemon's adopted
// tunnel has one too, and on 2026-12-14 a dev daemon took the release
// daemon's tunnel that way.
func TestAdoptOrphan_TakesOnlyAPreviousDaemonsRecordedTunnel(t *testing.T) {
	port := fakeRegistry(t)
	cases := []struct {
		name     string
		procs    []proc
		record   [2]int // tunnel pid, daemon pid; zero means no record
		listener int
		want     int
	}{
		{"recorded orphan, daemon gone", []proc{tunnelProc(500, 1), {PID: 700, PPID: 1, Args: []string{"/x/ios", "runwda", "--udid=u"}}}, [2]int{500, deadDaemonPID}, 0, 500},
		{"orphan without a record", []proc{tunnelProc(500, 1)}, [2]int{}, 0, 0},
		{"adopted by a running daemon", []proc{tunnelProc(500, 1), spyderProc(88)}, [2]int{500, 88}, 0, 0},
		{"record names another tunnel", []proc{tunnelProc(500, 1), tunnelProc(501, 1)}, [2]int{501, deadDaemonPID}, 500, 0},
		{"live parent", []proc{tunnelProc(600, 42)}, [2]int{600, deadDaemonPID}, 600, 0},
		{"none", nil, [2]int{}, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			alive := map[int]bool{}
			for _, p := range c.procs {
				alive[p.PID] = true
			}
			installFakeProcs(t, &fakeProcs{procs: c.procs, alive: alive, listener: c.listener})
			s := New("/x/ios", "127.0.0.1", port)
			if c.record[0] != 0 {
				recordFor(t, s, c.record[0], c.record[1])
			}
			pid, ok := s.AdoptOrphan()
			if ok != (c.want != 0) || pid != c.want {
				t.Fatalf("AdoptOrphan() = %d, %v; want %d", pid, ok, c.want)
			}
			if ok {
				rec, err := s.readRecord()
				if err != nil || rec.TunnelPID != c.want || rec.DaemonPID != testDaemonPID {
					t.Fatalf("record after adoption = %+v, %v; want tunnel %d owned by %d", rec, err, c.want, testDaemonPID)
				}
			}
		})
	}
}

// Start never competes for the port with something it cannot claim:
// an unrecorded orphaned tunnel is stopped and replaced, and any other
// holder is named in Start's error, with no tunnel spawned (🎯T334).
func TestStart_ClaimsThePortOrNamesItsHolder(t *testing.T) {
	t.Run("unowned orphan replaced", func(t *testing.T) {
		port := fakeRegistry(t)
		f := &fakeProcs{procs: []proc{tunnelProc(500, 1)}, alive: map[int]bool{500: true}}
		installFakeProcs(t, f)
		s := New("/nonexistent/ios", "127.0.0.1", port)
		err := s.Start(context.Background())
		if len(f.signals) == 0 || f.signals[0] != syscall.SIGTERM || f.alive[500] {
			t.Fatalf("unowned tunnel not stopped: signals %v", f.signals)
		}
		// The fake registry still answers and nothing real is spawned:
		// the start of /nonexistent/ios fails after the claim.
		if err == nil || !strings.Contains(err.Error(), "/nonexistent/ios") {
			t.Fatalf("Start after the claim: %v", err)
		}
	})
	t.Run("running daemon's tunnel left alone", func(t *testing.T) {
		port := fakeRegistry(t)
		f := &fakeProcs{procs: []proc{tunnelProc(500, 1), spyderProc(88)}, alive: map[int]bool{500: true, 88: true}}
		installFakeProcs(t, f)
		s := New("/nonexistent/ios", "127.0.0.1", port)
		recordFor(t, s, 500, 88)
		err := s.Start(context.Background())
		if err == nil || !strings.Contains(err.Error(), "running daemon pid 88") || len(f.signals) != 0 {
			t.Fatalf("Start = %v, signals %v", err, f.signals)
		}
		if !s.PortBlocked() {
			t.Fatal("PortBlocked false while a running daemon owns the tunnel")
		}
	})
	t.Run("another daemon's child named", func(t *testing.T) {
		port := fakeRegistry(t)
		f := &fakeProcs{procs: []proc{tunnelProc(600, 42), {PID: 42, PPID: 1, Args: []string{"/wt/bin/spyder", "serve", "--addr", "127.0.0.1:3132"}}}, alive: map[int]bool{600: true, 42: true}, listener: 600}
		installFakeProcs(t, f)
		s := New("/nonexistent/ios", "127.0.0.1", port)
		err := s.Start(context.Background())
		if err == nil || !strings.Contains(err.Error(), "held by pid 600") || !strings.Contains(err.Error(), "--addr 127.0.0.1:3132") || len(f.signals) != 0 {
			t.Fatalf("Start = %v, signals %v", err, f.signals)
		}
	})
	t.Run("recorded orphan adopted, not replaced", func(t *testing.T) {
		port := fakeRegistry(t)
		f := &fakeProcs{procs: []proc{tunnelProc(500, 1)}, alive: map[int]bool{500: true}}
		installFakeProcs(t, f)
		s := New("/nonexistent/ios", "127.0.0.1", port)
		recordFor(t, s, 500, deadDaemonPID)
		if err := s.Start(context.Background()); err != nil || len(f.signals) != 0 || !s.Alive() {
			t.Fatalf("Start = %v, signals %v, alive %v", err, f.signals, s.Alive())
		}
	})
}

// The record follows ownership: Release keeps it for the next daemon,
// Stop removes it.
func TestOwnerRecord_FollowsReleaseAndStop(t *testing.T) {
	port := fakeRegistry(t)
	f := &fakeProcs{procs: []proc{tunnelProc(500, 1)}, alive: map[int]bool{500: true}}
	installFakeProcs(t, f)
	s := New("/nonexistent/ios", "127.0.0.1", port)
	recordFor(t, s, 500, deadDaemonPID)
	if _, ok := s.AdoptOrphan(); !ok {
		t.Fatal("did not adopt")
	}
	s.Release()
	_ = s.Stop(context.Background())
	if rec, err := s.readRecord(); err != nil || rec.TunnelPID != 500 {
		t.Fatalf("record after Release = %+v, %v", rec, err)
	}
	s2 := New("/nonexistent/ios", "127.0.0.1", port)
	if _, ok := s2.AdoptOrphan(); !ok {
		t.Fatal("next daemon did not adopt the released tunnel")
	}
	if err := s2.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.readRecord(); err == nil {
		t.Fatal("record survived Stop")
	}
}

// Without an answering registry there is nothing healthy to adopt.
func TestAdoptOrphan_NeedsTheRegistry(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	installFakeProcs(t, &fakeProcs{procs: []proc{tunnelProc(500, 1)}, alive: map[int]bool{500: true}})
	if _, ok := New("/x/ios", "127.0.0.1", port).AdoptOrphan(); ok {
		t.Fatal("adopted a tunnel whose registry does not answer")
	}
}

// A healthy adopted tunnel is kept by Start (the health supervisor's
// first call), kept by Stop after Release, and ended by Stop otherwise.
func TestAdoptedTunnel_Lifecycle(t *testing.T) {
	port := fakeRegistry(t)
	f := &fakeProcs{procs: []proc{tunnelProc(500, 1)}, alive: map[int]bool{500: true}}
	installFakeProcs(t, f)
	s := New("/nonexistent/ios", "127.0.0.1", port)
	recordFor(t, s, 500, deadDaemonPID)
	if _, ok := s.AdoptOrphan(); !ok {
		t.Fatal("did not adopt")
	}
	if !s.Alive() {
		t.Fatal("adopted tunnel not alive")
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start replaced a healthy adopted tunnel: %v", err)
	}
	if len(f.signals) != 0 {
		t.Fatalf("Start signalled the adopted tunnel: %v", f.signals)
	}

	s.Release()
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.signals) != 0 || !f.alive[500] {
		t.Fatalf("Stop after Release ended the tunnel: signals %v", f.signals)
	}

	s2 := New("/nonexistent/ios", "127.0.0.1", port)
	if _, ok := s2.AdoptOrphan(); !ok {
		t.Fatal("did not adopt")
	}
	if err := s2.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.signals) == 0 || f.signals[0] != syscall.SIGTERM || f.alive[500] {
		t.Fatalf("Stop did not end the adopted tunnel: signals %v", f.signals)
	}
}

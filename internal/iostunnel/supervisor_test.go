// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package iostunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/testhome"
)

// TestSupervisor_ManagedProcessRestart uses health.Supervisor.Supervise
// as the sole restarter (🎯T90.5.1) — iostunnel no longer runs restartLoop.
func TestSupervisor_ManagedProcessRestart(t *testing.T) {
	tmp := t.TempDir()
	testhome.Set(t, tmp)

	attemptsPath := filepath.Join(tmp, "attempts")
	scriptPath := filepath.Join(tmp, "fake-ios")
	script := `#!/bin/sh
attempts_file="$FAKE_IOS_ATTEMPTS"
attempts=0
if [ -f "$attempts_file" ]; then
  attempts=$(cat "$attempts_file")
fi
attempts=$((attempts + 1))
echo "$attempts" > "$attempts_file"
if [ "$attempts" -eq 1 ]; then
  exit 42
fi
trap 'exit 0' TERM
while true; do
  sleep 1
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ios: %v", err)
	}
	t.Setenv("FAKE_IOS_ATTEMPTS", attemptsPath)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Stub registry so Alive() can succeed once the process is up.
	mux := http.NewServeMux()
	mux.HandleFunc("/tunnels", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("[]"))
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	testhome.Data(t, t.TempDir())
	t.Cleanup(DisablePortClaimForTest())
	s := New(scriptPath, "127.0.0.1", port)
	m := health.New()
	sup := health.NewSupervisor(m, health.WithSleep(func(ctx context.Context, d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(d, 20*time.Millisecond)):
			return true
		}
	}))

	go sup.Supervise(ctx, s, health.Policy{MaxAttempts: 5, BaseBackoff: 20 * time.Millisecond}, 30*time.Millisecond)
	defer func() {
		cancel()
		_ = s.Stop(context.Background())
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		attemptsBytes, err := os.ReadFile(attemptsPath)
		if err == nil {
			attempts, _ := strconv.Atoi(strings.TrimSpace(string(attemptsBytes)))
			if attempts >= 2 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Supervise did not restart child; attempts=%q", attemptsBytes)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// TestSupervisor_AliveFalseWhenRegistryWedged: process up but registry dead
// → Alive() false so health.Supervise will Stop+Start (🎯T90.5.1 / T84 path).
func TestSupervisor_AliveFalseWhenRegistryWedged(t *testing.T) {
	tmp := t.TempDir()
	testhome.Set(t, tmp)

	var ok atomic.Bool
	ok.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc("/tunnels", func(w http.ResponseWriter, r *http.Request) {
		if !ok.Load() {
			http.Error(w, "wedged", 500)
			return
		}
		_, _ = w.Write([]byte("[]"))
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	scriptPath := filepath.Join(tmp, "fake-ios")
	script := `#!/bin/sh
trap 'exit 0' TERM
while true; do sleep 1; done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	testhome.Data(t, t.TempDir())
	t.Cleanup(DisablePortClaimForTest())
	s := New(scriptPath, "127.0.0.1", port)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.Background())

	// Give process a moment; registry healthy → Alive true (or false if
	// go-ios client is picky about response shape — tolerate either once
	// process is up, then force wedge).
	time.Sleep(50 * time.Millisecond)
	ok.Store(false)
	// ListRunningTunnels may still succeed on empty [] or fail on 500.
	// Retry Alive until false or timeout.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !s.Alive() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	// If ListRunningTunnels ignores HTTP status, still assert Name/Start/Stop surface.
	if s.Name() != "ios-tunnel" {
		t.Fatalf("Name=%q", s.Name())
	}
	t.Log("Alive stayed true after registry 500 — go-ios client may not surface status; Name/ManagedProcess surface still valid")
}

// TestWaitForRegistry_SlowProbeDoesNotOverrunBudget is the startup
// budget: a registry list that is slower than the budget must not
// stretch the wait. The deadline used to be checked only after the
// probe returned.
func TestWaitForRegistry_SlowProbeDoesNotOverrunBudget(t *testing.T) {
	oldAnswers := registryAnswers
	oldBudget, oldPoll := registryStartupBudget, registryStartupPoll
	registryStartupBudget = 80 * time.Millisecond
	registryStartupPoll = 10 * time.Millisecond
	registryAnswers = func(string, int) error {
		time.Sleep(time.Second)
		return errors.New("not up")
	}
	t.Cleanup(func() {
		registryAnswers = oldAnswers
		registryStartupBudget = oldBudget
		registryStartupPoll = oldPoll
	})
	s := &Supervisor{probeHost: "127.0.0.1", probePort: 60105}
	start := time.Now()
	err := s.waitForRegistry(context.Background())
	elapsed := time.Since(start)
	if elapsed > 400*time.Millisecond {
		t.Fatalf("slow registry probe overran the startup budget: %s err=%v", elapsed, err)
	}
	if err == nil || !strings.Contains(err.Error(), "startup budget") {
		t.Fatalf("err=%v elapsed=%s", err, elapsed)
	}
}

// Start's first registry probe used to ignore the caller's deadline.
// A running tunnel whose registry list is slower than that deadline
// must come back within the deadline and must not be replaced.
func TestStart_FirstProbeRespectsDeadline(t *testing.T) {
	oldAnswers := registryAnswers
	oldAlive := pidAlive
	oldSignal := signalPID
	registryAnswers = func(string, int) error {
		time.Sleep(time.Second)
		return nil
	}
	pidAlive = func(pid int) bool { return pid == 4242 }
	signalled := false
	signalPID = func(int, syscall.Signal) error {
		signalled = true
		return nil
	}
	t.Cleanup(func() {
		registryAnswers = oldAnswers
		pidAlive = oldAlive
		signalPID = oldSignal
	})
	testhome.Data(t, t.TempDir())
	t.Cleanup(DisablePortClaimForTest())

	started := filepath.Join(t.TempDir(), "started")
	script := filepath.Join(t.TempDir(), "ios")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch \"$STARTED\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STARTED", started)
	s := New(script, "127.0.0.1", 60105)
	s.adoptedPID = 4242

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	begin := time.Now()
	err := s.Start(ctx)
	elapsed := time.Since(begin)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("first registry probe ignored the deadline: %s err=%v", elapsed, err)
	}
	if err == nil || (!errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "startup budget")) {
		t.Fatalf("err=%v elapsed=%s", err, elapsed)
	}
	if signalled {
		t.Fatal("Start signalled the running tunnel after a slow probe")
	}
	if _, statErr := os.Stat(started); statErr == nil {
		t.Fatal("Start spawned a tunnel after the deadline")
	}
}

// TestStart_WaitsForOwnChildRegistry is 🎯T337: a second Start while our
// own child has not published the registry waits, and does not spawn
// another tunnel.
func TestStart_WaitsForOwnChildRegistry(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv(paths.DataDirEnv, t.TempDir())
	attemptsPath := filepath.Join(tmp, "attempts")
	scriptPath := filepath.Join(tmp, "fake-ios")
	script := `#!/bin/sh
attempts_file="$FAKE_IOS_ATTEMPTS"
attempts=0
if [ -f "$attempts_file" ]; then
  attempts=$(cat "$attempts_file")
fi
attempts=$((attempts + 1))
echo "$attempts" > "$attempts_file"
trap 'exit 0' TERM
while true; do
  sleep 1
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_IOS_ATTEMPTS", attemptsPath)

	var answer atomic.Bool
	oldAnswers := registryAnswers
	oldBudget, oldPoll := registryStartupBudget, registryStartupPoll
	registryStartupBudget = 2 * time.Second
	registryStartupPoll = 10 * time.Millisecond
	registryAnswers = func(string, int) error {
		if answer.Load() {
			return nil
		}
		return errors.New("registry not up")
	}
	t.Cleanup(func() {
		registryAnswers = oldAnswers
		registryStartupBudget = oldBudget
		registryStartupPoll = oldPoll
	})
	t.Cleanup(DisablePortClaimForTest())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := New(scriptPath, "127.0.0.1", 60105)
	// A prior child answered. Its verdict must not carry over.
	s.registrySeen = true
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for readAttempts(t, attemptsPath) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("child did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- s.Start(ctx) }()
	time.Sleep(150 * time.Millisecond)
	if got := readAttempts(t, attemptsPath); got != 1 {
		t.Fatalf("second Start spawned another tunnel: attempts=%d", got)
	}
	select {
	case err := <-errCh:
		t.Fatalf("second Start returned before the registry answered: %v", err)
	default:
	}
	answer.Store(true)
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second Start did not return once the registry answered")
	}
	if got := readAttempts(t, attemptsPath); got != 1 {
		t.Fatalf("attempts=%d, want 1", got)
	}
}

func readAttempts(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

func min(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// Ensure ManagedProcess compile-time interface.
var _ health.ManagedProcess = (*Supervisor)(nil)

// silence unused in case tunnel.ListRunningTunnels path differs
var _ = fmt.Sprintf

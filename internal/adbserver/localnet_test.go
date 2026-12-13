// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeHost stubs the server pid, its attribution and Spyder's own dial.
type fakeHost struct {
	pid     atomic.Int64
	charged atomic.Value // string
	dialErr atomic.Value // error wrapper
	known   atomic.Bool
}

type dialResult struct{ err error }

func setupLocalNet(t *testing.T) *fakeHost {
	t.Helper()
	t.Setenv("SPYDER_DATA_DIR", t.TempDir())
	resetLocalNetMemory()
	h := &fakeHost{}
	h.pid.Store(100)
	h.charged.Store("/opt/homebrew/bin/adb")
	h.dialErr.Store(dialResult{})
	h.known.Store(true)
	oldPID, oldCharge, oldKnown, oldDial, oldPoll := serverPIDOf, chargeOf, chargeKnown, dialer, idlePoll
	serverPIDOf = func(string) int { return int(h.pid.Load()) }
	chargeOf = func(pid int) (int, string) { return pid, h.charged.Load().(string) }
	chargeKnown = h.known.Load
	dialer = func(context.Context, string) error { return h.dialErr.Load().(dialResult).err }
	idlePoll = 10 * time.Millisecond
	t.Cleanup(func() {
		serverPIDOf, chargeOf, chargeKnown, dialer, idlePoll = oldPID, oldCharge, oldKnown, oldDial, oldPoll
		resetLocalNetMemory()
	})
	return h
}

func resetLocalNetMemory() {
	localNet.Lock()
	localNet.st = LocalNetwork{}
	localNet.loaded, localNet.saved = false, time.Time{}
	localNet.pid, localNet.pidAt = 0, time.Time{}
	localNet.Unlock()
	drainHeal()
}

func drainHeal() bool {
	select {
	case <-localNet.heal:
		return true
	default:
		return false
	}
}

// ageEvidence moves an endpoint's first failure into the past, as if
// the failures had spanned the confirmation window.
func ageEvidence(endpoint string, by time.Duration) {
	localNet.Lock()
	localNet.st.Endpoints[endpoint].FirstFailure = localNet.st.Endpoints[endpoint].FirstFailure.Add(-by)
	localNet.Unlock()
}

const (
	foldEP = "192.168.1.225:39353"
	tabEP  = "192.168.1.226:40000"
)

// One failure, or several in quick succession, is only suspected and
// never restarts the fleet's adb server.
func TestNoRouteIsSuspectedUntilConfirmed(t *testing.T) {
	setupLocalNet(t)
	for range confirmFailures + 2 {
		why := noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
		if !strings.HasPrefix(why, "suspected:") || strings.Contains(why, "reconnect USB") {
			t.Fatalf("reason = %q", why)
		}
	}
	if drainHeal() {
		t.Fatal("a restart was requested before the fault was confirmed over time")
	}
	if st, _ := LoadLocalNetwork(); st.State != LocalNetSuspected {
		t.Fatalf("state %q, want suspected", st.State)
	}
	ageEvidence(foldEP, confirmWindow)
	why := noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
	if !strings.Contains(why, "no Local Network access") {
		t.Fatalf("confirmed reason = %q", why)
	}
	if !drainHeal() {
		t.Fatal("a confirmed fault did not ask for a restart")
	}
	st, err := LoadLocalNetwork()
	if err != nil || st.State != LocalNetServerDenied || st.Endpoints[foldEP].State != EndpointConfirmed {
		t.Fatalf("recorded %+v, %v", st, err)
	}
}

// A server that reaches one phone over Wi-Fi has the permission: another
// phone's failures stay suspected, and its recovery does not clear the
// other's evidence.
func TestEvidenceIsPerEndpoint(t *testing.T) {
	setupLocalNet(t)
	for range confirmFailures {
		noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
		noteNoRoute(context.Background(), DefaultAddr, "TAB", tabEP)
	}
	noteReachable("TAB", tabEP)
	st, _ := LoadLocalNetwork()
	if _, ok := st.Endpoints[tabEP]; ok {
		t.Fatal("the tablet's own attachment did not clear its evidence")
	}
	if _, ok := st.Endpoints[foldEP]; !ok {
		t.Fatal("the tablet's attachment cleared the Fold's evidence")
	}
	ageEvidence(foldEP, confirmWindow)
	noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
	st, _ = LoadLocalNetwork()
	if st.State != LocalNetSuspected || !strings.Contains(st.Detail, "reaches other phones") {
		t.Fatalf("with the server reaching another phone: %q %q", st.State, st.Detail)
	}
	if drainHeal() {
		t.Fatal("restart requested although this server reaches the LAN")
	}
}

// Nobody reaches the phone: say so and point at the setting; restarting
// the server would not help.
func TestNoRouteNobodyReachesIsHostFault(t *testing.T) {
	h := setupLocalNet(t)
	h.dialErr.Store(dialResult{errors.New("connect: no route to host")})
	why := noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
	if !strings.Contains(why, "neither Spyder nor") {
		t.Fatalf("reason = %q", why)
	}
	st, _ := LoadLocalNetwork()
	if st.State != LocalNetHostDenied || !strings.Contains(st.Detail, "Local Network") {
		t.Fatalf("state %q detail %q", st.State, st.Detail)
	}
	if drainHeal() {
		t.Fatal("restart requested although Spyder cannot reach the phone either")
	}
}

// Without the responsibility call Spyder cannot tell who the server is
// charged to: no automatic restart, and the record says why.
func TestNoAttributionDisablesAutoRecovery(t *testing.T) {
	h := setupLocalNet(t)
	h.known.Store(false)
	for range confirmFailures {
		noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
	}
	ageEvidence(foldEP, confirmWindow)
	noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
	st, _ := LoadLocalNetwork()
	if st.State != LocalNetServerDenied || st.AutoRecovery == "" || !strings.Contains(st.Detail, ownerRecovery) {
		t.Fatalf("state %q auto %q detail %q", st.State, st.AutoRecovery, st.Detail)
	}
	if drainHeal() {
		t.Fatal("restart requested without attribution")
	}
}

func confirmFold(t *testing.T) {
	t.Helper()
	for range confirmFailures {
		noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
	}
	ageEvidence(foldEP, confirmWindow)
	noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
	if !drainHeal() {
		t.Fatal("fault not confirmed")
	}
}

// answering serves "OKAY" to every adb request, like a live server.
func answering(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 64)
			_, _ = c.Read(buf)
			_, _ = c.Write([]byte("OKAY"))
			c.Close()
		}
	}()
	return ln.Addr().String()
}

// fakeADB records its arguments; kill-server swaps the server pid.
func recordingADB(t *testing.T) (path, calls string) {
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	path = filepath.Join(dir, "adb")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, calls
}

func readCalls(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// The restart waits for the barriers, holds them through the restart,
// records itself so a daemon restart remembers, and happens once a day
// at most.
func TestHealHoldsBarriersAndRestartsOnce(t *testing.T) {
	h := setupLocalNet(t)
	adb, calls := recordingADB(t)
	var busy atomic.Int32
	busy.Store(2)
	var held, releases atomic.Int32
	s := New(Args{Adb: adb, Addr: answering(t), Quiesce: func() (func(), string) {
		if busy.Add(-1) >= 0 {
			return nil, "1 recording(s)"
		}
		held.Add(1)
		return func() {
			if readCalls(calls) == "" {
				t.Error("barriers released before the restart")
			}
			releases.Add(1)
		}, ""
	}})
	confirmFold(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.heal(ctx)
	go func() {
		// The supervisor's replacement: a new pid once the old is killed.
		for ctx.Err() == nil && readCalls(calls) == "" {
			time.Sleep(5 * time.Millisecond)
		}
		h.pid.Store(200)
	}()
	localNet.heal <- struct{}{}
	waitFor(t, func() bool { return releases.Load() == 1 })
	if got := readCalls(calls); got != "kill-server\n" {
		t.Fatalf("adb calls %q", got)
	}
	if busy.Load() >= 0 || held.Load() != 1 {
		t.Fatalf("restarted while busy (busy %d, held %d)", busy.Load(), held.Load())
	}
	if !s.healing.Load() {
		t.Fatal("restart not marked as Spyder's own")
	}
	st, _ := LoadLocalNetwork()
	if st.LastRestartPID != 100 || st.LastRestart.IsZero() {
		t.Fatalf("restart not recorded: %+v", st)
	}
	// The daemon restarts and forgets everything but the file.
	resetLocalNetMemory()
	h.charged.Store("/somewhere/else")
	confirmFoldNoHeal(t)
	st, _ = LoadLocalNetwork()
	if st.AutoRecovery == "" || !strings.Contains(st.AutoRecovery, "once a day") {
		t.Fatalf("second fault the same day: auto %q", st.AutoRecovery)
	}
}

func confirmFoldNoHeal(t *testing.T) {
	t.Helper()
	for range confirmFailures {
		noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
	}
	ageEvidence(foldEP, confirmWindow)
	noteNoRoute(context.Background(), DefaultAddr, "FOLD", foldEP)
	if drainHeal() {
		t.Fatal("restart requested again within a day")
	}
}

// A server Spyder started that is still denied is the owner's to fix.
func TestSpyderStartedServerStillDeniedNeedsTheOwner(t *testing.T) {
	h := setupLocalNet(t)
	exe, _ := os.Executable()
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	updateLocalNet(func(st *LocalNetwork) {
		st.LastRestart, st.LastRestartPID = time.Now().Add(-2*restartCap), 100
	})
	h.pid.Store(200)
	h.charged.Store(exe)
	confirmFoldNoHeal(t)
	st, _ := LoadLocalNetwork()
	if !strings.Contains(st.Detail, ownerRecovery) || st.AutoRecovery == "" {
		t.Fatalf("detail %q auto %q", st.Detail, st.AutoRecovery)
	}
}

// A queued restart never kills a server that replaced the one at fault.
func TestHealSparesAReplacedServer(t *testing.T) {
	h := setupLocalNet(t)
	adb, calls := recordingADB(t)
	var done atomic.Bool
	s := New(Args{Adb: adb, Addr: answering(t), Quiesce: func() (func(), string) {
		return func() { done.Store(true) }, ""
	}})
	confirmFold(t)
	h.pid.Store(300) // someone restarted it meanwhile
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.heal(ctx)
	localNet.heal <- struct{}{}
	waitFor(t, done.Load)
	if got := readCalls(calls); got != "" {
		t.Fatalf("killed a replaced server: %q", got)
	}
	if st, _ := LoadLocalNetwork(); st.LastRestartPID != 0 {
		t.Fatalf("recorded a restart that did not happen: %+v", st)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func TestForeignADBClients(t *testing.T) {
	ps := strings.Join([]string{
		"5999 1 adb -L tcp:5037 fork-server server --reply-fd 4",
		"700 42 adb -s R58T61ER0ZB shell getprop", // Spyder's own read
		"701 88 /opt/homebrew/bin/adb logcat",     // the owner's terminal
		"702 88 adbkit something",
		"703 88 /usr/bin/grep adb",
	}, "\n")
	if n := foreignADBClients(ps, 42); n != 1 {
		t.Fatalf("foreign clients = %d, want 1", n)
	}
}

// A start that loses the race to another client still counts as up
// when a server answers.
func TestStartLosingTheRaceIsNotAFailure(t *testing.T) {
	addr := answering(t)
	dir := t.TempDir()
	adb := filepath.Join(dir, "adb")
	if err := os.WriteFile(adb, []byte("#!/bin/sh\necho 'ADB server didn'\\''t ACK' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := New(Args{Adb: adb, Addr: addr}).start(context.Background()); err != nil {
		t.Fatalf("start = %v, want nil while a server answers", err)
	}
	if err := New(Args{Adb: adb, Addr: "127.0.0.1:1"}).start(context.Background()); err == nil {
		t.Fatal("start = nil with no server answering")
	}
}

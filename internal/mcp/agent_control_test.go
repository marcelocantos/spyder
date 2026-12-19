// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/device"
)

// The handler drives the shipped supervisor: a second authorized client
// sees the same runner, idle drops the app and the host lease, and a
// non-owner mutation is rejected.
func TestAgentHandlers_ReuseIdleAndOwnership(t *testing.T) {
	prev := postLaunchSessionWait
	postLaunchSessionWait = 20 * time.Millisecond
	t.Cleanup(func() { postLaunchSessionWait = prev })

	const dev = "00008110-AAAABBBBCCCCDDDD"
	var mu sync.Mutex
	var appLaunches, taps int
	obs := agent.Observation{
		Tethered: true, LockKnown: true, RunnerAlive: true, RunnerPID: 42, Authorized: true,
		Installed: true, InstallGen: "gen-1", AUTBundle: "com.example.game",
		AUTRunning: true, HostSession: true, LeaseHeld: true,
	}
	var launches, installs int
	ios := &stubAdapter{
		launchApp: func(string, string, map[string]string) error {
			appLaunches++
			return nil
		},
		terminateApp: func(string, string) error { return nil },
		appPID:       func(string, string) (int, error) { return 0, nil },
		injectTap: func(string, int, int) error {
			taps++
			return nil
		},
	}
	h, store := newHandlerWithReservations(t, ios, nil)
	h.agents = agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) {
			mu.Lock()
			defer mu.Unlock()
			return obs, nil
		},
		OwnerOf: func(id string) (string, bool) {
			r, ok := store.Get(id)
			if !ok || r.Owner == "" {
				return "", false
			}
			return r.Owner, true
		},
		Effects: agent.Effects{
			Launch: func(string) (int, error) {
				mu.Lock()
				launches++
				obs.RunnerAlive = true
				obs.RunnerPID = 42
				obs.Authorized = true
				mu.Unlock()
				return 42, nil
			},
			Install: func(string) (string, error) {
				mu.Lock()
				installs++
				obs.Installed = true
				obs.InstallGen = "gen-1"
				mu.Unlock()
				return "gen-1", nil
			},
			StopAUT: func(_, bundle string) error {
				mu.Lock()
				obs.AUTRunning = false
				mu.Unlock()
				if bundle != "com.example.game" {
					t.Errorf("stopped %s", bundle)
				}
				return nil
			},
			DropHostSession: func(string) error {
				mu.Lock()
				obs.HostSession = false
				mu.Unlock()
				return nil
			},
			DropLease: func(string) error {
				mu.Lock()
				obs.LeaseHeld = false
				mu.Unlock()
				return nil
			},
		},
	})

	// No client has ensured yet: a free device still launches.
	free := dispatchJSON(t, h, "launch_app", map[string]any{
		"device": dev, "bundle_id": "com.example.game", "owner": "alice",
	})
	if free.IsError {
		t.Fatalf("unsupervised launch: %s", resultText(t, &free))
	}

	if _, err := store.Acquire(dev, "alice", time.Hour, "t163"); err != nil {
		t.Fatal(err)
	}
	first := dispatchJSONMap(t, h, "agent_ensure", map[string]any{"device": dev, "owner": "alice"})
	if first["ready"] != true || pidOf(t, first) != 42 || launches != 0 || installs != 0 {
		t.Fatalf("first ensure %+v launches=%d installs=%d", first, launches, installs)
	}
	// The reservation is gone, so authorize() would allow a stranger.
	// The supervised owner still rejects them.
	if err := store.Release(dev, "alice"); err != nil {
		t.Fatal(err)
	}
	denied := dispatchJSON(t, h, "launch_app", map[string]any{
		"device": dev, "bundle_id": "com.example.game", "owner": "alice",
	})
	if !denied.IsError || !strings.Contains(resultText(t, &denied), agent.ErrNotOwner.Error()) {
		t.Fatalf("non-owner launch: %+v", denied)
	}
	if appLaunches != 1 {
		t.Fatalf("non-owner launch ran the app: %d", appLaunches)
	}
	tap := dispatchJSON(t, h, "input_tap", map[string]any{
		"device": dev, "owner": "stranger", "x": 1.0, "y": 2.0,
	})
	if !tap.IsError || !strings.Contains(resultText(t, &tap), agent.ErrNotOwner.Error()) || taps != 0 {
		t.Fatalf("non-owner tap %+v taps=%d", tap, taps)
	}

	if _, err := store.Acquire(dev, "bob", time.Hour, "t163"); err != nil {
		t.Fatal(err)
	}
	second := dispatchJSONMap(t, h, "agent_ensure", map[string]any{"device": dev, "owner": "bob"})
	if pidOf(t, second) != 42 || second["ready"] != true || launches != 0 || installs != 0 {
		t.Fatalf("second ensure %+v launches=%d installs=%d", second, launches, installs)
	}
	owned := dispatchJSON(t, h, "launch_app", map[string]any{
		"device": dev, "bundle_id": "com.example.game", "owner": "bob",
	})
	if owned.IsError {
		t.Fatalf("owner launch: %s", resultText(t, &owned))
	}

	idle := dispatchJSONMap(t, h, "agent_idle", map[string]any{"device": dev, "owner": "bob"})
	if idle["aut_running"] != false || idle["lease_held"] != false || idle["host_session"] != false || idle["ready"] != false {
		t.Fatalf("idle %+v", idle)
	}
	if pidOf(t, idle) != 42 {
		t.Fatalf("idle restarted the runner: %+v", idle)
	}
	if cond, _ := idle["condition"].(string); cond != string(agent.CondIdle) {
		t.Fatalf("idle condition %v", idle["condition"])
	}

	down, err := h.agents.NoteTether(dev, false)
	if err != nil || down.Ready || down.Condition != agent.CondDisconnected {
		t.Fatalf("disconnect %+v err=%v", down, err)
	}
	up, err := h.agents.NoteTether(dev, true)
	if err != nil || !up.Ready || !up.Recovered || up.Condition != agent.CondReconnected {
		t.Fatalf("reconnect %+v err=%v", up, err)
	}
	obs.RunnerAlive = false
	obs.Authorized = false
	lie, err := h.agents.NoteTether(dev, true)
	if err != nil || lie.Ready || lie.Condition != agent.CondReconnected {
		t.Fatalf("dead reconnect %+v err=%v", lie, err)
	}
}

func TestAgentHandlers_ConsentIsNotReady(t *testing.T) {
	const dev = "00008110-DDDDEEEEFFFF0000"
	h, store := newHandlerWithReservations(t, &stubAdapter{}, nil)
	if _, err := store.Acquire(dev, "alice", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	var launches int
	h.agents = agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) {
			return agent.Observation{
				Tethered: true, LockKnown: true, Installed: true, InstallGen: "gen-1",
				ConsentRequired: true, ConsentActionable: true, ConsentMessage: "Touch ID",
			}, nil
		},
		OwnerOf: func(id string) (string, bool) {
			r, ok := store.Get(id)
			if !ok {
				return "", false
			}
			return r.Owner, true
		},
		Effects: agent.Effects{
			Launch: func(string) (int, error) {
				launches++
				return 1, nil
			},
		},
	})
	for i := 1; i <= agent.MaxAttempts; i++ {
		snap := dispatchJSONMap(t, h, "agent_ensure", map[string]any{"device": dev, "owner": "alice"})
		if snap["ready"] != false || snap["condition"] != string(agent.CondConsentRequired) {
			t.Fatalf("attempt %d %+v", i, snap)
		}
		consent, _ := snap["consent"].(map[string]any)
		if consent == nil || consent["message"] != "Touch ID" {
			t.Fatalf("attempt %d consent %+v", i, snap["consent"])
		}
	}
	if launches != 0 {
		t.Fatalf("consent launched %d times", launches)
	}
	// 🎯T175: re-observing the same prompt is not an attempt, so it never
	// turns into retry_exhausted or loses the message.
	again := dispatchJSONMap(t, h, "agent_ensure", map[string]any{"device": dev, "owner": "alice"})
	if again["ready"] != false || again["condition"] != string(agent.CondConsentRequired) || again["consent"] == nil || again["attempts"] != float64(0) {
		t.Fatalf("after cap %+v", again)
	}
	if launches != 0 {
		t.Fatalf("consent launched %d", launches)
	}
}

func TestLaunchApp_RecordsBundleForIdle(t *testing.T) {
	prev := postLaunchSessionWait
	postLaunchSessionWait = 20 * time.Millisecond
	t.Cleanup(func() { postLaunchSessionWait = prev })

	const dev = "00008110-AAAABBBBCCCCDDDD"
	const game = "com.minicades.stockcars"
	h, _ := newHandlerWithReservations(t, &stubAdapter{
		launchApp: func(string, string, map[string]string) error { return nil },
	}, nil)
	host := device.NewAutomationHost(nil)
	if host.AUT != "" {
		t.Fatalf("production AUT default %q", host.AUT)
	}
	h.agentHost = host
	res := dispatchJSON(t, h, "launch_app", map[string]any{
		"device": dev, "bundle_id": game, "owner": "alice",
	})
	if res.IsError {
		t.Fatalf("launch: %s", resultText(t, &res))
	}
	if host.LaunchedBundle(dev) != game {
		t.Fatalf("recorded %q", host.LaunchedBundle(dev))
	}
	if strings.Contains(host.LaunchedBundle(dev), device.TestBouncingBallBundleID) {
		t.Fatal("recorded the fixture bundle")
	}
}

func TestAgentStatus_MissedApproval(t *testing.T) {
	const dev = "00008110-AAAABBBBCCCCDDDD"
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	obs := agent.Observation{
		Tethered: true, LockKnown: true, Installed: true, InstallGen: "gen-1",
		RunnerAlive: true, RunnerPID: 42, ConsentPending: true, HostPID: 7,
	}
	h.agents = agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) { return obs, nil },
		Effects: agent.Effects{Launch: func(string) (int, error) {
			t.Fatal("unexpected unattended retry")
			return 0, nil
		}},
	})
	status := func() map[string]any {
		t.Helper()
		if _, err := h.agents.Tick(dev); err != nil {
			t.Fatal(err)
		}
		return dispatchJSONMap(t, h, "agent_status", map[string]any{"device": dev})
	}
	if live := status(); pidOf(t, live) != 42 || live["consent"] == nil || live["recovery"] != nil {
		t.Fatalf("live prompt %+v", live)
	}
	obs.RunnerAlive, obs.RunnerPID, obs.HostPID = false, 0, 0
	obs.ConsentPending, obs.ConsentRequired = false, true
	obs.LastExit = "Timed out while enabling automation mode"
	ended := status()
	hint, _ := ended["recovery"].(string)
	if pidOf(t, ended) != 0 || ended["host_pid"] != nil || ended["consent"] != nil ||
		ended["ready"] != false || ended["runner_healthy"] != false || ended["last_exit"] != obs.LastExit ||
		!strings.Contains(hint, "spyder agent retry") {
		t.Fatalf("ended launch %+v", ended)
	}
	obs.ConsentRequired = false
	obs.RunnerAlive, obs.RunnerPID, obs.Authorized = true, 43, true
	if ready := status(); ready["ready"] != true || ready["recovery"] != nil || pidOf(t, ready) != 43 {
		t.Fatalf("recovered %+v", ready)
	}
}

func pidOf(t *testing.T, snap map[string]any) int {
	t.Helper()
	runner, _ := snap["runner"].(map[string]any)
	pid, _ := runner["pid"].(float64)
	return int(pid)
}

// retry=true is the reservation holder's way out of RetryExhausted
// (🎯T175). agent_retry is the attended command when the device is free.
// Plain agent_ensure keeps the cap.
func TestAgentHandlers_RetryIsAttendedAndOwnerOnly(t *testing.T) {
	const dev = "00008110-1111222233334444"
	h, store := newHandlerWithReservations(t, &stubAdapter{}, nil)
	if _, err := store.Acquire(dev, "alice", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	consent := true
	alive := false
	var launches, resets int
	h.agents = agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) {
			return agent.Observation{
				Tethered: true, LockKnown: true, Installed: true, InstallGen: "gen-1",
				RunnerAlive: alive, RunnerPID: 7, Authorized: alive && !consent,
				ConsentRequired: consent, ConsentActionable: consent, ConsentMessage: "Touch ID",
			}, nil
		},
		OwnerOf: func(id string) (string, bool) {
			r, ok := store.Get(id)
			if !ok {
				return "", false
			}
			return r.Owner, true
		},
		Effects: agent.Effects{
			Launch: func(string) (int, error) {
				launches++
				alive = true
				return 7, nil
			},
			ResetConsent: func(string) {
				resets++
				consent = false
			},
		},
	})
	for i := 0; i <= agent.MaxAttempts; i++ {
		dispatchJSONMap(t, h, "agent_ensure", map[string]any{"device": dev, "owner": "alice"})
	}
	denied := dispatchJSON(t, h, "agent_ensure", map[string]any{"device": dev, "owner": "bob", "retry": true})
	if !denied.IsError || resets != 0 || launches != 0 {
		t.Fatalf("non-owner retry: error=%v resets=%d launches=%d", denied.IsError, resets, launches)
	}
	snap := dispatchJSONMap(t, h, "agent_ensure", map[string]any{"device": dev, "owner": "alice", "retry": true})
	if snap["ready"] != true || resets != 1 || launches != 1 {
		t.Fatalf("retry %+v resets=%d launches=%d", snap, resets, launches)
	}
}

// A name that matches no device is an error, not a device "starting up":
// that answer made a mistyped alias look like a stuck agent.
func TestAgentStatus_UnknownDeviceIsAnError(t *testing.T) {
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	h.agents = agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) { return agent.Observation{}, nil },
	})
	unknown := dispatchJSON(t, h, "agent_status", map[string]any{"device": "NoSuchPhone"})
	if !unknown.IsError {
		t.Fatalf("unknown device answered as a device: %s", resultText(t, &unknown))
	}
	udid := dispatchJSON(t, h, "agent_status", map[string]any{"device": "00008110-AAAABBBBCCCCDDDD"})
	if udid.IsError || !strings.Contains(resultText(t, &udid), `"startup"`) {
		t.Fatalf("UDID with no snapshot yet: %s", resultText(t, &udid))
	}
}

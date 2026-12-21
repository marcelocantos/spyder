// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/notice"
)

const labUDID = "00008103-001122334455667A" // alias iPad in testInventory

type recNotice struct {
	mu     sync.Mutex
	raises []notice.Notice
	clears []string
}

func (r *recNotice) Raise(n notice.Notice) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.raises = append(r.raises, n)
	return nil
}

func (r *recNotice) Clear(key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clears = append(r.clears, key)
	return nil
}

func (r *recNotice) raiseCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.raises)
}

func (r *recNotice) notices() []notice.Notice {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]notice.Notice, len(r.raises))
	copy(out, r.raises)
	return out
}

func (r *recNotice) titles() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.raises))
	for i, n := range r.raises {
		out[i] = n.Title
	}
	return out
}

func (h *Handler) wireAgent(t *testing.T, sink notice.Sink, probe func(string) (agent.Observation, error), launch func(string) (int, error)) *agent.Supervisor {
	t.Helper()
	h.agentSink = sink
	h.agentHealthPath = filepath.Join(t.TempDir(), "agent-health.json")
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		OwnerOf: func(string) (string, bool) { return "job", true },
		Probe:   probe,
		Effects: agent.Effects{Launch: func(id string) (int, error) {
			if launch == nil {
				t.Fatalf("unexpected launch of %s", id)
				return 0, errors.New("unexpected launch")
			}
			return launch(id)
		}},
		OnSnapshot: func(snap agent.Snapshot) { h.noteAgent(snap) },
	})
	h.mu.Lock()
	h.agents = sup
	h.mu.Unlock()
	return sup
}

func TestAgentNotices_OncePerActionThenReady(t *testing.T) {
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	sink := &recNotice{}
	mode := "pending"
	sup := h.wireAgent(t, sink, func(string) (agent.Observation, error) {
		switch mode {
		case "pending":
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true, ConsentPending: true, HostPID: 7, RunnerAlive: true, RunnerPID: 42}, nil
		case "ended":
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true, ConsentRequired: true, LastExit: "Timed out while enabling automation mode"}, nil
		default:
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true, RunnerAlive: true, Authorized: true, RunnerPID: 43, Verified: true, VerifiedDetail: "device.apps.state"}, nil
		}
	}, func(string) (int, error) { return 0, agent.ErrConsent })
	if _, err := sup.Ensure(labUDID, "job"); err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Tick(labUDID); err != nil {
		t.Fatal(err)
	}
	h.syncAgentNotices()
	got := sink.notices()
	if len(got) != 1 || got[0].Title != "Approval needed on iPad" || got[0].Severity != notice.SeverityWarning || got[0].Action != "" || !strings.Contains(got[0].Body, "Tap Allow on iPad within 60 s") {
		t.Fatalf("live prompt notices: %+v", got)
	}
	mode = "ended"
	if _, err := sup.Tick(labUDID); err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Tick(labUDID); err != nil {
		t.Fatal(err)
	}
	h.syncAgentNotices()
	got = sink.notices()
	if len(got) != 1 || len(sink.clears) == 0 || sink.clears[len(sink.clears)-1] != approvalKey(labUDID) {
		t.Fatalf("ended notices: %+v", got)
	}
	mode = "ready"
	snap, err := sup.Tick(labUDID)
	if err != nil || !snap.Ready {
		t.Fatalf("ready %+v err=%v", snap, err)
	}
	h.syncAgentNotices()
	got = sink.notices()
	if len(got) != 1 {
		t.Fatalf("ready notices: %+v", got)
	}
	var attention health.State
	for _, e := range h.Health().Model().Snapshot().Entities {
		if e.ID.Layer == "automation" && e.ID.Name == "iPad" {
			attention = e.State
			if len(e.Evidence) == 0 || !strings.Contains(e.Evidence[len(e.Evidence)-1].Detail, "ready") {
				t.Fatalf("status detail %+v", e.Evidence)
			}
		}
	}
	if attention != health.Healthy {
		t.Fatalf("health state %s", attention)
	}
}

func TestAgentNotices_RepairIsSilentUntilAPersonIsNeeded(t *testing.T) {
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	sink := &recNotice{}
	var launches int
	sup := h.wireAgent(t, sink, func(string) (agent.Observation, error) {
		return agent.Observation{Tethered: true, LockKnown: true, Installed: true}, nil
	}, func(string) (int, error) {
		launches++
		return 0, errors.New("tunnel closed")
	})
	snap, err := sup.Ensure(labUDID, "job")
	h.syncAgentNotices()
	if err != nil || launches != 1 || snap.Health.Blocker != agent.BlockerTransport || sink.raiseCount() != 0 {
		t.Fatalf("repair %+v launches=%d raises=%d err=%v", snap.Health, launches, sink.raiseCount(), err)
	}
}

func TestAgentNotices_LeaveHumanThenReady(t *testing.T) {
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	sink := &recNotice{}
	mode := "down"
	sup := h.wireAgent(t, sink, func(string) (agent.Observation, error) {
		switch mode {
		case "down":
			return agent.Observation{LockKnown: true}, nil
		case "blip":
			return agent.Observation{}, errors.New("read: timeout")
		default:
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true, RunnerAlive: true, Authorized: true, RunnerPID: 5, Verified: true, VerifiedDetail: "device.apps.state"}, nil
		}
	}, nil)
	if _, err := sup.Tick(labUDID); err != nil {
		t.Fatal(err)
	}
	h.syncAgentNotices()
	if sink.raiseCount() != 0 {
		t.Fatalf("disconnect %+v", sink.notices())
	}
	mode = "blip"
	snap, err := sup.NoteTether(labUDID, true)
	h.syncAgentNotices()
	if err == nil || snap.Health.Blocker != agent.BlockerProbeFailed || sink.raiseCount() != 0 {
		t.Fatalf("blip %+v raises=%d err=%v", snap.Health, sink.raiseCount(), err)
	}
	mode = "ready"
	snap, err = sup.Tick(labUDID)
	h.syncAgentNotices()
	if err != nil || !snap.Ready || sink.raiseCount() != 0 {
		t.Fatalf("ready %+v notices %q err=%v", snap, sink.titles(), err)
	}
}

func TestAgentHealth_PersistedConsentSurvivesRestart(t *testing.T) {
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	path := filepath.Join(t.TempDir(), "agent-health.json")
	h.agentHealthPath = path
	h.agentSink = &recNotice{}
	consent := true
	var launches int
	probe := func(string) (agent.Observation, error) {
		if consent {
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true, ConsentRequired: true}, nil
		}
		return agent.Observation{Tethered: true, LockKnown: true, Installed: true, RunnerAlive: true, Authorized: true, RunnerPID: 43, Verified: true, VerifiedDetail: "device.apps.state"}, nil
	}
	launch := func(string) (int, error) {
		launches++
		return 1, nil
	}
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe:      probe,
		Effects:    agent.Effects{Launch: launch},
		OnSnapshot: func(snap agent.Snapshot) { h.noteAgent(snap) },
	})
	h.mu.Lock()
	h.agents = sup
	h.mu.Unlock()
	sup.Restore(labUDID, agent.RestorePoint{Condition: agent.CondConsentRequired, Blocker: agent.BlockerConsentRequired, Attempts: 2})
	snap, err := sup.Tick(labUDID)
	if err != nil || launches != 0 || snap.Attempts != 2 {
		t.Fatalf("first %+v launches=%d err=%v", snap, launches, err)
	}
	body, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(body), "consent_required") || !strings.Contains(string(body), `"attempts": 2`) {
		t.Fatalf("file %s err=%v", body, err)
	}

	h2, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	h2.agentHealthPath = path
	h2.agentSink = &recNotice{}
	sup2 := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe:      probe,
		Effects:    agent.Effects{Launch: launch},
		OnSnapshot: func(snap agent.Snapshot) { h2.noteAgent(snap) },
	})
	h2.mu.Lock()
	h2.agents = sup2
	h2.mu.Unlock()
	h2.restoreAgentHealth()
	snap, err = sup2.Tick(labUDID)
	if err != nil || launches != 0 || snap.Condition != agent.CondConsentRequired || snap.Ready {
		t.Fatalf("restored %+v launches=%d err=%v", snap, launches, err)
	}
	consent = false
	snap, err = sup2.Tick(labUDID)
	if err != nil || launches != 0 || !snap.Ready {
		t.Fatalf("cleared %+v launches=%d err=%v", snap, launches, err)
	}
}

func TestTickAgents_SlowDeviceDoesNotBlockTheOther(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	ios := &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: "slow", Platform: "ios"}, {UUID: "fast", Platform: "ios"}}, nil
	}}
	h, _ := newHandlerWithReservations(t, ios, nil)
	h.agents = agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(id string) (agent.Observation, error) {
			started <- id
			if id == "slow" {
				<-release
			}
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true, RunnerAlive: true, Authorized: true, RunnerPID: 1}, nil
		},
	})
	h.TickAgents()
	seen := map[string]bool{}
	timeout := time.After(2 * time.Second)
	for len(seen) < 2 {
		select {
		case id := <-started:
			seen[id] = true
		case <-timeout:
			t.Fatalf("probes started: %v", seen)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		snap, ok := h.agents.Snapshot("fast")
		if ok && snap.Ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fast device waited on the slow one: %+v", snap)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
}

func TestStopAgentsRefusesANewPass(t *testing.T) {
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	if !h.StopAgents() && h.tryAgent("dev") {
		t.Fatal("a pass started after stop")
	}
	if h.tryAgent("dev") {
		t.Fatal("tryAgent ignored agentStop")
	}
}

func TestAgentRetryNeedsNoReservation(t *testing.T) {
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	var launches int
	cleared := false
	h.agents = agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) {
			if !cleared {
				return agent.Observation{Tethered: true, LockKnown: true, Installed: true, ConsentRequired: true}, nil
			}
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true}, nil
		},
		Effects: agent.Effects{
			ResetConsent: func(string) { cleared = true },
			Launch: func(string) (int, error) {
				launches++
				return 0, agent.ErrConsentPending
			},
		},
	})
	snap := dispatchJSONMap(t, h, "agent_retry", map[string]any{"device": labUDID})
	if launches != 1 || snap["consent_pending"] != true {
		t.Fatalf("retry %+v launches=%d", snap, launches)
	}
	recovery, _ := snap["health"].(map[string]any)
	text, _ := recovery["recovery"].(string)
	if !strings.Contains(text, "Tap Allow") {
		t.Fatalf("recovery %q", text)
	}
}

func TestOnlyWaitingJobGetsLivePrompt(t *testing.T) {
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	sink := &recNotice{}
	unlocked, held, pending := false, true, false
	launches := 0
	h.agentSink = sink
	h.agentHealthPath = filepath.Join(t.TempDir(), "health.json")
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		OwnerOf: func(string) (string, bool) { return "job", held },
		Probe: func(string) (agent.Observation, error) {
			return agent.Observation{Tethered: true, Installed: true, LockKnown: true, Locked: !unlocked, ConsentRequired: !pending, ConsentPending: pending}, nil
		},
		Effects:    agent.Effects{Launch: func(string) (int, error) { launches++; pending = true; return 0, agent.ErrConsentPending }},
		OnSnapshot: h.noteAgent,
	})
	h.agents = sup
	if _, err := sup.Ensure(labUDID, "job"); err != nil {
		t.Fatal(err)
	}
	h.syncAgentNotices()
	if launches != 0 || sink.raiseCount() != 0 {
		t.Fatal("locked device prompted")
	}
	unlocked = true
	for range 2 {
		if _, err := sup.Tick(labUDID); err != nil {
			t.Fatal(err)
		}
	}
	h.syncAgentNotices()
	if launches != 1 || sink.raiseCount() != 1 || !strings.Contains(sink.notices()[0].Body, "Tap Allow on iPad") {
		t.Fatalf("launches=%d notices=%+v", launches, sink.notices())
	}
	held = false
	if _, err := sup.Tick(labUDID); err != nil {
		t.Fatal(err)
	}
	h.syncAgentNotices()
	if len(sink.clears) == 0 || sink.clears[len(sink.clears)-1] != approvalKey(labUDID) {
		t.Fatal("stale approval after reservation ended")
	}
}

// The owner's own devices are recognised by the rule the rest of spyder
// uses (availability personal-daily, or tagged personal), not by one half
// of it.
func TestPersonalDeviceFollowsTheWholeRule(t *testing.T) {
	h, _ := newInUseHandler(t)
	const inv = `[
  {"alias": "Attr", "platform": "ios", "ios_uuid": "00008103-0000000000000001", "attrs": {"availability": "personal-daily"}},
  {"alias": "Tagged", "platform": "ios", "ios_uuid": "00008103-0000000000000002", "tags": ["personal"]},
  {"alias": "Lab", "platform": "ios", "ios_uuid": "00008103-0000000000000003"}
]`
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json"), []byte(inv), 0o600); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{
		"00008103-0000000000000001": true,
		"00008103-0000000000000002": true,
		"00008103-0000000000000003": false,
	} {
		if got := h.personalDevice(id); got != want {
			t.Errorf("personalDevice(%s)=%v, want %v", id, got, want)
		}
	}
}

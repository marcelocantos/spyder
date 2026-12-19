// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/device"
)

func TestAgentHealth_PriorFileBlocksFirstLaunchWhenCurrentFileIsMissing(t *testing.T) {
	dir := t.TempDir()
	body, err := json.Marshal(agentHealthFile{Devices: map[string]agentHealthRec{
		labUDID: {
			Condition: string(agent.CondConsentRequired),
			Consent:   "Timed out while enabling automation mode",
			Attempts:  1,
			Blocker:   agent.BlockerConsentRequired,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	prior := filepath.Join(dir, "agent-health.prior.json")
	if err := os.WriteFile(prior, append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	h.agentHealthPath = filepath.Join(dir, "agent-health.json")
	host := device.NewAutomationHost(nil)
	h.agentHost = host
	var launches int
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) {
			if host.ConsentMessage(labUDID) != "" {
				return agent.Observation{Tethered: true, LockKnown: true, Installed: true, ConsentRequired: true}, nil
			}
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true}, nil
		},
		Effects: agent.Effects{Launch: func(string) (int, error) {
			launches++
			return 42, agent.ErrConsentPending
		}},
		OnSnapshot: func(snap agent.Snapshot) { h.noteAgent(snap) },
	})
	h.mu.Lock()
	h.agents = sup
	h.mu.Unlock()
	h.restoreAgentHealth()
	snap, err := sup.Tick(labUDID)
	if err != nil || launches != 0 || snap.Condition != agent.CondConsentRequired {
		t.Fatalf("missing health file launched anyway: %+v launches=%d err=%v", snap, launches, err)
	}
}

// The upgrade export is applied once. Leaving agent-health.prior.json in
// place lets a later start with no primary file put the old blocker back.
func TestAgentHealth_PriorIsConsumedAfterRestore(t *testing.T) {
	dir := t.TempDir()
	body, err := json.Marshal(agentHealthFile{Devices: map[string]agentHealthRec{
		labUDID: {
			Condition: string(agent.CondConsentRequired),
			Consent:   "Timed out while enabling automation mode",
			Attempts:  1,
			Blocker:   agent.BlockerConsentRequired,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	prior := filepath.Join(dir, "agent-health.prior.json")
	if err := os.WriteFile(prior, append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(dir, "agent-health.json")
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	h.agentHealthPath = primary
	host := device.NewAutomationHost(nil)
	h.agentHost = host
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		OnSnapshot: func(snap agent.Snapshot) { h.noteAgent(snap) },
	})
	h.mu.Lock()
	h.agents = sup
	h.mu.Unlock()
	h.restoreAgentHealth()

	if _, err := os.Stat(prior); !os.IsNotExist(err) {
		t.Fatalf("prior still present after restore: %v", err)
	}
	if _, err := os.Stat(prior + ".consumed"); err != nil {
		t.Fatalf("prior was not consumed: %v", err)
	}
	if _, err := os.Stat(primary); err != nil {
		t.Fatalf("primary was not written: %v", err)
	}
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}

	h2, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	h2.agentHealthPath = primary
	host2 := device.NewAutomationHost(nil)
	h2.agentHost = host2
	var launches int
	sup2 := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) {
			if host2.ConsentMessage(labUDID) != "" {
				return agent.Observation{Tethered: true, LockKnown: true, Installed: true, ConsentRequired: true}, nil
			}
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true}, nil
		},
		Effects: agent.Effects{Launch: func(string) (int, error) {
			launches++
			return 42, agent.ErrConsentPending
		}},
		OnSnapshot: func(snap agent.Snapshot) { h2.noteAgent(snap) },
	})
	h2.mu.Lock()
	h2.agents = sup2
	h2.mu.Unlock()
	h2.restoreAgentHealth()
	snap, err := sup2.Tick(labUDID)
	if err != nil || launches != 1 || snap.Condition == agent.CondConsentRequired {
		t.Fatalf("consumed prior resurrected the blocker: %+v launches=%d err=%v", snap, launches, err)
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/notice"
)

type gateNotice struct {
	raise func()
}

func (g *gateNotice) Raise(notice.Notice) error {
	if g.raise != nil {
		g.raise()
	}
	return nil
}

func (g *gateNotice) Clear(string) error { return nil }

func TestAgentNotice_SavePrecedesRaiseAndTickReturns(t *testing.T) {
	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	path := filepath.Join(t.TempDir(), "agent-health.json")
	h.agentHealthPath = path
	release := make(chan struct{})
	var stop sync.Once
	t.Cleanup(func() { stop.Do(func() { close(release) }) })
	entered := make(chan struct{})
	fileOK := make(chan bool, 1)
	h.agentSink = &gateNotice{raise: func() {
		close(entered)
		body, err := os.ReadFile(path)
		fileOK <- err == nil && strings.Contains(string(body), "disconnected")
		<-release
	}}
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		Probe: func(string) (agent.Observation, error) {
			return agent.Observation{LockKnown: true}, nil
		},
		OnSnapshot: func(snap agent.Snapshot) { h.noteAgent(snap) },
	})
	h.mu.Lock()
	h.agents = sup
	h.mu.Unlock()
	done := make(chan struct{})
	go func() {
		_, _ = sup.Tick(labUDID)
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("notice was not raised")
	}
	select {
	case ok := <-fileOK:
		if !ok {
			t.Error("health file had no blocker when the notice was raised")
		}
	case <-time.After(time.Second):
		t.Error("raise did not inspect the health file")
	}
	if !finishedWithin(done, 300*time.Millisecond) {
		t.Fatal("tick blocked in notice delivery")
	}
	stop.Do(func() { close(release) })
}

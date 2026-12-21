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
		fileOK <- err == nil && strings.Contains(string(body), "consent_pending")
		<-release
	}}
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		OwnerOf: func(string) (string, bool) { return "job", true },
		Probe: func(string) (agent.Observation, error) {
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true, ConsentPending: true, HostPID: 7}, nil
		},
		OnSnapshot: func(snap agent.Snapshot) { h.noteAgent(snap) },
	})
	h.mu.Lock()
	h.agents = sup
	h.mu.Unlock()
	done := make(chan struct{})
	go func() {
		_, _ = sup.Ensure(labUDID, "job")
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

type orderNotice struct {
	raise func(notice.Notice) error
	clear func(string) error
}

func (o *orderNotice) Raise(n notice.Notice) error {
	if o.raise != nil {
		return o.raise(n)
	}
	return nil
}

func (o *orderNotice) Clear(key string) error {
	if o.clear != nil {
		return o.clear(key)
	}
	return nil
}

// An approval raise that outlives the delivery budget must not be the
// last write. The clear that superseded it is delivered while the old
// raise is still inside the sink, and again after that raise returns.
func TestAgentNotice_LateRaiseDoesNotOvertakeClear(t *testing.T) {
	old := noticeDeliveryBudget
	noticeDeliveryBudget = 20 * time.Millisecond
	t.Cleanup(func() { noticeDeliveryBudget = old })

	h, _ := newHandlerWithReservations(t, &stubAdapter{}, nil)
	release := make(chan struct{})
	var stop sync.Once
	t.Cleanup(func() { stop.Do(func() { close(release) }) })
	entered := make(chan struct{})
	var mu sync.Mutex
	var ops []string
	record := func(op string) {
		mu.Lock()
		ops = append(ops, op)
		mu.Unlock()
	}
	var once sync.Once
	h.agentSink = &orderNotice{
		raise: func(n notice.Notice) error {
			if strings.HasPrefix(n.Title, "Approval") {
				once.Do(func() { close(entered) })
				<-release
			}
			record("raise " + n.Title)
			return nil
		},
		clear: func(key string) error {
			record("clear " + key)
			return nil
		},
	}
	mode := "down"
	sup := agent.NewSupervisor(&agent.SupervisorArgs{
		OwnerOf: func(string) (string, bool) { return "job", true },
		Probe: func(string) (agent.Observation, error) {
			if mode == "ready" {
				return agent.Observation{
					Tethered: true, LockKnown: true, Installed: true,
					RunnerAlive: true, Authorized: true, RunnerPID: 43,
					Verified: true, VerifiedDetail: "device.apps.state",
				}, nil
			}
			return agent.Observation{Tethered: true, LockKnown: true, Installed: true, ConsentPending: true, HostPID: 7}, nil
		},
		OnSnapshot: func(snap agent.Snapshot) { h.noteAgent(snap) },
	})
	h.mu.Lock()
	h.agents = sup
	h.mu.Unlock()

	if _, err := sup.Ensure(labUDID, "job"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("approval raise did not start")
	}
	mode = "ready"
	if _, err := sup.Ensure(labUDID, "job"); err != nil {
		t.Fatal(err)
	}
	approval := approvalKey(labUDID)
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		seen := false
		for _, op := range ops {
			if op == "clear "+approval {
				seen = true
				break
			}
		}
		mu.Unlock()
		if seen {
			break
		}
		if time.Now().After(deadline) {
			mu.Lock()
			got := append([]string(nil), ops...)
			mu.Unlock()
			t.Fatalf("clear did not run while the old raise was in flight: %v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop.Do(func() { close(release) })
	// The raise that outlived the budget records after it is released.
	// sync does not wait for that write on the old delivery path.
	deadline = time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		seen := false
		for _, op := range ops {
			if strings.HasPrefix(op, "raise Approval") {
				seen = true
				break
			}
		}
		mu.Unlock()
		if seen {
			break
		}
		if time.Now().After(deadline) {
			mu.Lock()
			got := append([]string(nil), ops...)
			mu.Unlock()
			t.Fatalf("approval raise was not recorded: %v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.syncAgentNotices()

	mu.Lock()
	defer mu.Unlock()
	lastRaise, lastClear := -1, -1
	for i, op := range ops {
		if strings.HasPrefix(op, "raise Approval") {
			lastRaise = i
		}
		if op == "clear "+approval {
			lastClear = i
		}
	}
	if lastRaise < 0 || lastClear < lastRaise {
		t.Fatalf("stale approval raise overtook its clear: %v", ops)
	}
}

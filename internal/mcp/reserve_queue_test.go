// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

func shortQueueTimes(t *testing.T) {
	t.Helper()
	hold, recheck := queuePollHold, queueRecheck
	queuePollHold, queueRecheck = 300*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { queuePollHold, queueRecheck = hold, recheck })
}

func queueCall(h *Handler, name string, args map[string]any) (string, bool, error) {
	res, err := h.Dispatch(context.Background(), name, args)
	if err != nil {
		return "", false, err
	}
	if len(res.Content) == 0 {
		return "", res.IsError, fmt.Errorf("no content")
	}
	tc, _ := res.Content[0].(mcpgo.TextContent)
	return tc.Text, res.IsError, nil
}

// TestReserveQueue_ThreeWaitersServedInOrder: three runs queue for a held
// device and are served in the order they joined, each seeing its place;
// a caller polling without the queue never jumps them.
func TestReserveQueue_ThreeWaitersServedInOrder(t *testing.T) {
	shortQueueTimes(t)
	h, s := newHandlerWithReservations(t, nil, nil)
	if _, err := s.Acquire("iPad", "holder", time.Hour, "first"); err != nil {
		t.Fatal(err)
	}

	// Join in order; each first call answers with a ticket and its place.
	owners := []string{"a", "b", "c"}
	tickets := map[string]string{}
	for i, o := range owners {
		text, isErr, err := queueCall(h, "reserve", map[string]any{"device": "iPad", "owner": o, "wait_seconds": 60.0, "ttl_seconds": 60.0})
		if err != nil || isErr {
			t.Fatalf("%s join: %v %s", o, err, text)
		}
		var st queueStatus
		if err := json.Unmarshal([]byte(text), &st); err != nil || !st.Queued {
			t.Fatalf("%s join: not queued: %s", o, text)
		}
		if st.Position != i+1 || st.Waiting != i+1 {
			t.Fatalf("%s: position %d of %d, want %d of %d", o, st.Position, st.Waiting, i+1, i+1)
		}
		if st.EstimatedWaitSeconds == nil {
			t.Fatalf("%s: no estimate while the device is held: %s", o, text)
		}
		tickets[o] = st.Ticket
	}
	if text, _, _ := queueCall(h, "reservation_queue", nil); !json.Valid([]byte(text)) {
		t.Fatalf("reservation_queue: %s", text)
	}

	var mu sync.Mutex
	var order []string
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	for _, o := range owners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				text, isErr, err := queueCall(h, "reserve", map[string]any{"device": "iPad", "owner": o, "ticket": tickets[o], "ttl_seconds": 60.0})
				if err != nil || isErr {
					errs <- fmt.Errorf("%s: %v %s", o, err, text)
					return
				}
				var st queueStatus
				_ = json.Unmarshal([]byte(text), &st)
				if st.Queued {
					continue
				}
				mu.Lock()
				order = append(order, o)
				mu.Unlock()
				time.Sleep(50 * time.Millisecond) // use the device
				if _, isErr, err := queueCall(h, "release", map[string]any{"device": "iPad", "owner": o}); err != nil || isErr {
					errs <- fmt.Errorf("%s release failed", o)
				}
				return
			}
		}()
	}

	// A poller outside the queue hammers reserve the whole time.
	var sniped atomic.Bool
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, isErr, err := queueCall(h, "reserve", map[string]any{"device": "iPad", "owner": "sniper"}); err == nil && !isErr {
				sniped.Store(true)
				_, _, _ = queueCall(h, "release", map[string]any{"device": "iPad", "owner": "sniper"})
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	time.Sleep(100 * time.Millisecond)
	if err := s.Release("iPad", "holder"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("waiters not all served")
	}
	close(stop)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if len(order) != 3 || order[0] != "a" || order[1] != "b" || order[2] != "c" {
		t.Fatalf("served %v, want [a b c]", order)
	}
	if sniped.Load() {
		t.Fatal("a caller outside the queue took the device while others waited")
	}
}

// A plain reserve on a held device says how to queue.
func TestReserveQueue_ConflictMentionsQueue(t *testing.T) {
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "holder", time.Hour, "")
	text, isErr, _ := queueCall(h, "reserve", map[string]any{"device": "iPad", "owner": "x"})
	if !isErr || !strings.Contains(text, "wait_seconds") {
		t.Fatalf("conflict should point at wait_seconds: %s", text)
	}
}

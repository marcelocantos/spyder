// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/standing"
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
	stop := make(chan struct{})
	stopped := make(chan struct{})
	stopPoller := sync.OnceFunc(func() { close(stop); <-stopped })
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
				// Drain any in-flight poll while the final waiter still holds the lease.
				// After its release a successful outside reservation is legitimate.
				if len(order) == len(owners) {
					stopPoller()
				}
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
	go func() {
		defer close(stopped)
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
	stopPoller()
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

func joinQueue(t *testing.T, h *Handler, owner string) queueStatus {
	t.Helper()
	text, isErr, err := queueCall(h, "reserve", map[string]any{"device": "iPad", "owner": owner, "wait_seconds": 60.0, "ttl_seconds": 3600.0})
	if err != nil || isErr {
		t.Fatalf("%s join: %v %s", owner, err, text)
	}
	var st queueStatus
	if err := json.Unmarshal([]byte(text), &st); err != nil || !st.Queued {
		t.Fatalf("%s not queued: %s", owner, text)
	}
	return st
}

// A waiter whose caller goes away while waiting leaves the queue and
// holds nothing; the device goes to the next waiter.
func TestReserveQueue_CancelWhileWaiting(t *testing.T) {
	shortQueueTimes(t)
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "holder", time.Hour, "")
	w := joinQueue(t, h, "gone")
	next := joinQueue(t, h, "next")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() {
		res, _ := h.handleReserveContext(ctx, map[string]any{"device": "iPad", "owner": "gone", "ticket": w.Ticket})
		tc, _ := res.Content[0].(mcpgo.TextContent)
		done <- tc.Text
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case text := <-done:
		if !strings.Contains(text, "cancelled") {
			t.Fatalf("cancelled waiter answered %s", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	if _, ok := h.resvQueue().Get(w.Ticket); ok {
		t.Fatal("cancelled waiter still queued")
	}
	if err := s.Release("iPad", "holder"); err != nil {
		t.Fatal(err)
	}
	text, isErr, _ := queueCall(h, "reserve", map[string]any{"device": "iPad", "owner": "next", "ticket": next.Ticket})
	if isErr || !strings.Contains(text, `"owner": "next"`) {
		t.Fatalf("next waiter not served: %s", text)
	}
}

// Forced interleaving: the device is granted, then the caller goes away
// before claiming it. It must not end up with a full lease: the claim is
// given back and the next waiter is served.
func TestReserveQueue_CancelBetweenGrantAndClaim(t *testing.T) {
	shortQueueTimes(t)
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "holder", time.Hour, "")
	w := joinQueue(t, h, "gone")
	next := joinQueue(t, h, "next")

	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	queueBeforeClaim = func() { once.Do(cancel) }
	t.Cleanup(func() { queueBeforeClaim = nil })

	done := make(chan string, 1)
	go func() {
		res, _ := h.handleReserveContext(ctx, map[string]any{"device": "iPad", "owner": "gone", "ticket": w.Ticket, "ttl_seconds": 3600.0})
		tc, _ := res.Content[0].(mcpgo.TextContent)
		done <- tc.Text
	}()
	time.Sleep(50 * time.Millisecond)
	if _, isErr, _ := queueCall(h, "release", map[string]any{"device": "iPad", "owner": "holder"}); isErr {
		t.Fatal("holder release failed")
	}
	select {
	case text := <-done:
		if !strings.Contains(text, "cancelled") {
			t.Fatalf("caller that went away got %s", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("caller did not return")
	}
	if r, ok := s.Get("iPad"); ok && r.Owner == "gone" {
		t.Fatalf("a caller that went away holds the device until %v", r.ExpiresAt)
	}
	queueBeforeClaim = nil
	deadline := time.Now().Add(5 * time.Second)
	for {
		text, isErr, _ := queueCall(h, "reserve", map[string]any{"device": "iPad", "owner": "next", "ticket": next.Ticket})
		if !isErr && strings.Contains(text, `"owner": "next"`) {
			break
		}
		if isErr || time.Now().After(deadline) {
			t.Fatalf("next waiter not served: %s", text)
		}
	}
}

// Forced interleaving: the holder's lease ends and a poller asks before
// the queue's grant has run. The store refuses the poller: the device is
// promised to the waiter (or settling), never free to whoever is fastest.
func TestReserveQueue_PollerCannotBeatTheGrant(t *testing.T) {
	shortQueueTimes(t)
	queueRecheck = time.Hour // no background serve
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "holder", time.Hour, "")
	joinQueue(t, h, "waiter")
	if err := s.Release("iPad", "holder"); err != nil { // straight to the store: no serve yet
		t.Fatal(err)
	}
	for _, owner := range []string{"poller", "pending:act-1", "pending:standing-scr"} {
		if _, err := s.Acquire("iPad", owner, time.Minute, ""); !reservations.IsConflict(err) {
			t.Fatalf("%s took the device ahead of the queue: %v", owner, err)
		}
	}
	text, isErr, _ := queueCall(h, "reserve", map[string]any{"device": "iPad", "owner": "poller2"})
	if !isErr {
		t.Fatalf("plain reserve took the device ahead of the queue: %s", text)
	}
}

// A ticket is bound to the request it was issued for.
func TestReserveQueue_TicketCannotRetarget(t *testing.T) {
	shortQueueTimes(t)
	h, s := newHandlerWithReservations(t, nil, nil)
	_, _ = s.Acquire("iPad", "holder", time.Hour, "")
	_, _ = s.Acquire("Pixel", "holder", time.Hour, "")
	w := joinQueue(t, h, "a")
	text, isErr, _ := queueCall(h, "reserve", map[string]any{"device": "Pixel", "owner": "a", "ticket": w.Ticket})
	if !isErr || !strings.Contains(text, "cannot be moved") {
		t.Fatalf("ticket retargeted: %s", text)
	}
}

// A selector waiter is never granted a personal device, even one that
// became personal (inventory edited) after the waiter joined: eligibility
// is checked again at grant. resolve never answers a selector with one.
func TestReserveQueue_PersonalRecheckedAtGrant(t *testing.T) {
	shortQueueTimes(t)
	h, s := newHandlerWithReservations(t, nil, &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: "LAB1", Platform: "android", Model: "SM-A235F"}}, nil
	}})
	invPath := filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json")
	write := func(attrs string) {
		inv := `[{"alias": "Lab", "platform": "android", "android_serial": "LAB1", "attrs": ` + attrs + `}]`
		if err := os.WriteFile(invPath, []byte(inv), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{}`)
	_, _ = s.Acquire("Lab", "holder", time.Hour, "")
	text, isErr, _ := queueCall(h, "reserve", map[string]any{"selector": `{"platform":"android"}`, "owner": "w", "wait_seconds": 60.0})
	if isErr || !strings.Contains(text, `"queued": true`) {
		t.Fatalf("selector waiter not queued: %s", text)
	}
	time.Sleep(20 * time.Millisecond) // inventory mtime must move
	write(`{"availability": "personal-daily"}`)
	if err := s.Release("Lab", "holder"); err != nil {
		t.Fatal(err)
	}
	// Wait out settling, then serve: a grant would happen now.
	for deadline := time.Now().Add(3 * time.Second); ; {
		if r, ok := s.Get("Lab"); !ok || !r.IsSettling() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("device never settled")
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.serveQueue()
	time.Sleep(50 * time.Millisecond)
	if r, ok := s.Get("Lab"); ok && r.Owner == "w" {
		t.Fatal("selector waiter granted a device that became personal")
	}
	if text, isErr, _ := queueCall(h, "resolve", map[string]any{"selector": `{"platform":"android"}`}); !isErr {
		t.Fatalf("resolve answered a selector with a personal device: %s", text)
	}
	// Naming it is still allowed.
	if text, isErr, _ := queueCall(h, "reserve", map[string]any{"device": "Lab", "owner": "me-by-name"}); isErr && !strings.Contains(text, "queue") {
		t.Fatalf("named personal device refused: %s", text)
	}
}

// A pending action takes a place in the queue: it is served after the
// waiter that queued before it and before the one that queued after,
// and a standing order defers with its position, keeping its place.
func TestReserveQueue_PendingAndStandingHavePlaces(t *testing.T) {
	shortQueueTimes(t)
	h, s := newHandlerWithReservations(t, nil, nil)
	h.installLeaseHooks()
	_, _ = s.Acquire("iPad", "holder", time.Hour, "")
	first := joinQueue(t, h, "first")

	done := make(chan error, 1)
	go func() {
		held := ""
		done <- h.pendingLease(context.Background(), pending.Action{ID: "act-1", Device: "iPad"}, "pending:act-1", &actionRunArgs{}, func() bool { return false }, &held)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, ok := h.resvQueue().Find("pending:act-1", "device iPad"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending action never queued")
		}
		time.Sleep(5 * time.Millisecond)
	}
	last := joinQueue(t, h, "last")
	if pos, n := h.resvQueue().Position(last.Ticket); pos != 3 || n != 3 {
		t.Fatalf("last waiter at %d of %d, want 3 of 3", pos, n)
	}

	// Standing order: defers with its position, keeps its place.
	held := ""
	err := h.pendingLease(context.Background(), pending.Action{ID: "order-scr", Device: "iPad"}, "pending:order-scr", &actionRunArgs{NoLeaseWait: true}, func() bool { return false }, &held)
	var skip *standing.Skip
	if !errors.As(err, &skip) || !strings.Contains(skip.Reason, "position 4 of 4") {
		t.Fatalf("standing order did not defer with its place: %v", err)
	}

	serve := func(owner string, ticket string) {
		t.Helper()
		text, isErr, _ := queueCall(h, "reserve", map[string]any{"device": "iPad", "owner": owner, "ticket": ticket})
		if isErr || !strings.Contains(text, `"owner": "`+owner+`"`) {
			t.Fatalf("%s not served: %s", owner, text)
		}
		if _, isErr, _ := queueCall(h, "release", map[string]any{"device": "iPad", "owner": owner}); isErr {
			t.Fatalf("%s release failed", owner)
		}
	}
	if err := s.Release("iPad", "holder"); err != nil {
		t.Fatal(err)
	}
	serve("first", first.Ticket)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("pending action: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pending action not served after the first waiter")
	}
	if r, ok := s.Get("iPad"); !ok || r.Owner != "pending:act-1" {
		t.Fatalf("pending action does not hold the device: %+v", r)
	}
	if _, ok := h.resvQueue().Find("pending:act-1", "device iPad"); ok {
		t.Fatal("served pending action still queued")
	}
	if err := s.Release("iPad", "pending:act-1"); err != nil {
		t.Fatal(err)
	}
	serve("last", last.Ticket)
}

// The same selector, its tags and attrs in another order, names the same
// queue place: a retry is not rejected as a different request.
func TestReserveQueue_SelectorTicketIsCanonical(t *testing.T) {
	shortQueueTimes(t)
	h, s := newHandlerWithReservations(t, nil, &stubAdapter{list: func() ([]device.Info, error) {
		return []device.Info{{UUID: "LAB1", Platform: "android", Model: "SM-A235F"}}, nil
	}})
	inv := `[{"alias": "Lab", "platform": "android", "android_serial": "LAB1", "tags": ["phone", "samsung"], "attrs": {"oem": "samsung", "form": "phone", "soc": "x"}}]`
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".spyder", "inventory.json"), []byte(inv), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = s.Acquire("Lab", "holder", time.Hour, "")
	text, isErr, _ := queueCall(h, "reserve", map[string]any{"selector": `{"platform":"android","tags":["samsung","phone"],"attrs":{"soc":"x","oem":"samsung","form":"phone"}}`, "owner": "w", "wait_seconds": 60.0})
	var st queueStatus
	if isErr || json.Unmarshal([]byte(text), &st) != nil || !st.Queued {
		t.Fatalf("not queued: %s", text)
	}
	for range 5 { // map order varies run to run
		text, isErr, _ = queueCall(h, "reserve", map[string]any{"selector": `{"attrs":{"form":"phone","oem":"samsung","soc":"x"},"tags":["phone","Samsung"],"platform":"android"}`, "owner": "w", "ticket": st.Ticket})
		if isErr {
			t.Fatalf("retry with the same selector rejected: %s", text)
		}
	}
}

// A duplicate release while the device settles cannot run the cleanup as
// the wrong owner: settling is keyed to the lease that ended, as the
// store recorded it, so the real holder's network profile is cleared
// however the cleanup is reached, and only once.
func TestSettle_DuplicateReleaseKeyedToOriginalLease(t *testing.T) {
	var cleared []string
	ios := &stubAdapter{clearNetwork: func(id string) error { cleared = append(cleared, id); return nil }}
	h, s := newHandlerWithReservations(t, ios, nil)
	if _, err := s.Acquire("iPad", "A", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.networkByDevice["iPad"] = appliedNetwork{owner: "A"}
	h.mu.Unlock()
	// A's lease ends with nobody settling it yet (no hooks: the
	// observer's settle has not run).
	s.EnableSettling(time.Minute)
	if err := s.Release("iPad", "A"); err != nil {
		t.Fatal(err)
	}
	// A duplicate release by someone else finds the hold and must not
	// settle it as itself.
	text, isErr, _ := queueCall(h, "release", map[string]any{"device": "iPad", "owner": "B"})
	if isErr {
		t.Fatalf("duplicate release refused: %s", text)
	}
	if r, ok := s.Get("iPad"); !ok || !r.IsSettling() || r.EndedOwner != "A" {
		t.Fatalf("hold lost or rekeyed: %+v", r)
	}
	// However settle is reached, it cleans up after A.
	h.settleDevice("iPad")
	h.settleDevice("iPad") // idempotent
	if len(cleared) != 1 {
		t.Fatalf("A's network profile cleared %d times, want once", len(cleared))
	}
	if _, ok := s.Get("iPad"); ok {
		t.Fatal("not handed on after settling")
	}
}

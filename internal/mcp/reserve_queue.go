// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/selector"
)

// Reservation queue (see reservations.Queue for the why).
//
// reserve with wait_seconds joins the queue when the device (or every
// device a selector accepts) is taken or refused. Each call holds for up
// to queuePollHold, then answers either with the reservation or with the
// caller's ticket, queue position and estimated wait; the caller calls
// again with the ticket. A device that comes free is granted to the
// earliest waiter inside the daemon, as a short claim reservation the
// waiter's next call turns into its full TTL.

// Variables so tests can shorten them.
var (
	// queuePollHold is how long one reserve call waits before answering
	// with the caller's place. It stays well inside the reserve dispatch
	// deadline and the CLI's per-call timeout.
	queuePollHold = 20 * time.Second
	// queueStale drops a waiter that has not called for this long: its
	// caller has gone, and must not hold the queue up.
	queueStale = 90 * time.Second
	// queueClaimTTL is the reservation a granted waiter holds until its
	// next call claims it. If the caller never comes back, it lapses and
	// the next waiter is served.
	queueClaimTTL = 2 * time.Minute
	// queueRecheck re-runs the queue while a waiter holds, so a device
	// admission refused (locked, recharging) is granted once it clears.
	queueRecheck = 3 * time.Second
)

func (h *Handler) resvQueue() *reservations.Queue {
	h.resvQOnce.Do(func() { h.resvQ = reservations.NewQueue(nil) })
	return h.resvQ
}

// queueStatus is reserve's answer while the caller is still waiting.
type queueStatus struct {
	Queued   bool   `json:"queued"`
	Ticket   string `json:"ticket"`
	Want     string `json:"want"`
	Position int    `json:"position"`
	Waiting  int    `json:"waiting"`
	// EstimatedWaitSeconds is omitted when spyder cannot estimate (every
	// candidate is free but refused by admission).
	EstimatedWaitSeconds *int      `json:"estimated_wait_seconds,omitempty"`
	WaitedSeconds        int       `json:"waited_seconds"`
	Deadline             time.Time `json:"deadline"`
	Blocked              string    `json:"blocked,omitempty"`
	Hint                 string    `json:"hint"`
}

// queuedReservation is reserve's answer once a queued caller is served.
type queuedReservation struct {
	reservations.Reservation
	QueuedSeconds int    `json:"queued_seconds"`
	Ticket        string `json:"ticket"`
}

// serveQueue grants free devices to waiters in queue order.
func (h *Handler) serveQueue() {
	if h.reservations == nil {
		return
	}
	h.serveMu.Lock()
	defer h.serveMu.Unlock()
	q := h.resvQueue()
	for _, w := range q.Prune(queueStale) {
		slog.Info("reserve queue: waiter left", "ticket", w.Ticket, "owner", w.Owner, "want", w.Want, "granted", w.Granted)
	}
	served := q.Serve(
		func(key string) string {
			if r, ok := h.reservations.Get(key); ok {
				return fmt.Sprintf("held by %s until %s", r.Owner, r.ExpiresAt.Format("15:04:05"))
			}
			if why := h.leaseRefusal(h.deviceIDForRef(key)); why != "" {
				return "needs_setup: " + why
			}
			return ""
		},
		func(w reservations.Waiter, key string) bool {
			_, err := h.reservations.Acquire(key, w.Owner, queueClaimTTL, w.Note)
			return err == nil
		},
	)
	for _, w := range served {
		slog.Info("reserve queue: device granted", "device", w.Granted, "owner", w.Owner, "ticket", w.Ticket,
			"waited", time.Since(w.Enqueued).Round(time.Second))
	}
}

// queueCandidates lists the canonical devices a reserve request accepts,
// best first, whether or not they are free: the queue waits for them.
func (h *Handler) queueCandidates(args map[string]any) (want string, keys []string, errRes *mcpgo.CallToolResult) {
	devStr := optString(args, "device")
	selRaw := optString(args, "selector")
	switch {
	case devStr != "" && selRaw != "":
		res, _ := toolErr("reserve: supply either device or selector, not both")
		return "", nil, res
	case devStr != "":
		key := h.canonicalDevice(devStr)
		return "device " + key, []string{key}, nil
	case selRaw == "":
		res, _ := toolErr("reserve: one of device or selector is required")
		return "", nil, res
	}
	var sel selector.Selector
	if err := json.Unmarshal([]byte(selRaw), &sel); err != nil {
		res, _ := toolErr("reserve: invalid selector JSON: %v", err)
		return "", nil, res
	}
	if sel.Platform == "" {
		res, _ := toolErr("reserve: selector.platform is required")
		return "", nil, res
	}
	cands := h.selectorCandidates(sel)
	// Physical devices first, as Resolve prefers them.
	var phys, virt []string
	for _, c := range cands {
		c.IsReserved = false
		if ok, _ := selector.Match(sel, c); !ok {
			continue
		}
		key := h.canonicalDevice(c.Info.UUID)
		if c.IsSimOrEmu {
			virt = append(virt, key)
		} else {
			phys = append(phys, key)
		}
	}
	keys = append(phys, virt...)
	if len(keys) == 0 {
		res, _ := toolErr("reserve: no device matches selector %s, so there is nothing to wait for", sel)
		return "", nil, res
	}
	return "selector " + sel.String(), keys, nil
}

// reserveQueued is reserve with wait_seconds or a ticket.
func (h *Handler) reserveQueued(args map[string]any, owner string, ttl time.Duration, note string) (*mcpgo.CallToolResult, error) {
	q := h.resvQueue()
	h.installLeaseHooks()
	wait := time.Duration(optNumber(args, "wait_seconds")) * time.Second
	ticket := optString(args, "ticket")

	want, keys, errRes := h.queueCandidates(args)
	if errRes != nil {
		return errRes, nil
	}
	var w reservations.Waiter
	ok := false
	if ticket != "" {
		w, ok = q.Get(ticket)
		if ok && w.Owner != owner {
			return toolErr("reserve: ticket %s belongs to %s, not %s", ticket, w.Owner, owner)
		}
		if ok {
			q.SetCandidates(ticket, keys)
		}
	}
	if !ok {
		if wait <= 0 {
			// A ticket the daemon no longer knows (it restarted, or the
			// waiter was dropped) and no wait: say so, don't guess.
			return toolErr("reserve: ticket %s is not in the queue (expired, or the daemon restarted); call again with wait_seconds to rejoin", ticket)
		}
		w = q.Join(owner, want, note, ttl, wait, keys)
	}

	// A caller that has just joined hears its place at once, so a person
	// at the CLI sees where they stand; later calls hold for a change.
	holdFor := min(queuePollHold, time.Until(w.Deadline))
	if ticket == "" {
		holdFor = 0
	}
	hold := time.NewTimer(holdFor)
	defer hold.Stop()
	for {
		h.serveQueue()
		cur, present := q.Get(w.Ticket)
		if !present {
			return toolErr("reserve: waited %s for %s and none came free (your queue deadline passed); call again with wait_seconds to queue again",
				time.Since(w.Enqueued).Round(time.Second), want)
		}
		if cur.Granted != "" {
			return h.claimQueued(args, cur, owner, ttl, note)
		}
		changed := q.Changed()
		recheck := time.NewTimer(queueRecheck)
		select {
		case <-hold.C:
			recheck.Stop()
			return toolJSON(h.queueStatusFor(cur))
		case <-changed:
		case <-recheck.C:
		}
		recheck.Stop()
	}
}

// claimQueued turns a granted waiter's claim into its reservation.
func (h *Handler) claimQueued(args map[string]any, w reservations.Waiter, owner string, ttl time.Duration, note string) (*mcpgo.CallToolResult, error) {
	q := h.resvQueue()
	q.Leave(w.Ticket)
	if ttl <= 0 {
		ttl = w.TTL
	}
	r, err := h.reservations.Acquire(w.Granted, owner, ttl, note)
	if err != nil {
		// The claim lapsed and someone else holds it: rejoin at the front
		// would be unfair to nobody, but simpler is honest: say so.
		return toolErr("reserve: %s was granted to you but your claim lapsed before you came back: %v; call again with wait_seconds", w.Granted, err)
	}
	h.openRunOnReserve(w.Granted, owner, note, args)
	slog.Info("reserve queue: claimed", "device", r.Device, "owner", owner, "waited", time.Since(w.Enqueued).Round(time.Second))
	return toolJSON(queuedReservation{Reservation: r, QueuedSeconds: int(time.Since(w.Enqueued).Seconds()), Ticket: w.Ticket})
}

func (h *Handler) queueStatusFor(w reservations.Waiter) queueStatus {
	q := h.resvQueue()
	pos, n := q.Position(w.Ticket)
	st := queueStatus{
		Queued:        true,
		Ticket:        w.Ticket,
		Want:          w.Want,
		Position:      pos,
		Waiting:       n,
		WaitedSeconds: int(time.Since(w.Enqueued).Seconds()),
		Deadline:      w.Deadline,
		Blocked:       w.Blocked,
		Hint:          "call reserve again with this ticket (and the same owner) to keep your place; a waiter that does not call for 90s is dropped",
	}
	var held []reservations.Holding
	for _, key := range w.Candidates {
		if r, ok := h.reservations.Get(key); ok {
			held = append(held, reservations.Holding{Key: key, Since: r.CreatedAt, ExpiresAt: r.ExpiresAt})
		}
	}
	if len(held) > 0 {
		secs := int(q.EstimateWait(pos, held).Seconds())
		st.EstimatedWaitSeconds = &secs
	}
	return st
}

// handleReservationQueue lists the waiters in queue order.
func (h *Handler) handleReservationQueue(_ map[string]any) (*mcpgo.CallToolResult, error) {
	type row struct {
		reservations.Waiter
		Position int `json:"position"`
		Waiting  int `json:"waiting"`
	}
	h.serveQueue()
	rows := []row{}
	for _, w := range h.resvQueue().Waiters() {
		pos, n := h.resvQueue().Position(w.Ticket)
		rows = append(rows, row{Waiter: w, Position: pos, Waiting: n})
	}
	return toolJSON(rows)
}

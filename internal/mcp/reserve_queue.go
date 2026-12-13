// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/selector"
)

// Reservation queue (🎯T319; see reservations.Queue for the why).
//
// The queue lives in the reservation store, and the store's Acquire
// refuses anyone who would jump it, so every path that takes a device
// (reserve, pending actions, standing orders, the queue's own grants)
// keeps the order. This file is the waiting side: reserve with
// wait_seconds joins the queue when the device (or every device a
// selector accepts) is taken or refused; each call holds for up to
// queuePollHold and answers with the reservation or with the caller's
// ticket, place and estimated wait. A device that comes free is granted
// to the earliest eligible waiter as a short claim, which the waiter's
// next call turns into its lease, so a caller that has gone away never
// ends up with a full lease.

// Variables so tests can shorten them.
var (
	// queuePollHold is how long one reserve call waits before answering
	// with the caller's place. It stays well inside the reserve dispatch
	// deadline and the CLI's per-call timeout.
	queuePollHold = 20 * time.Second
	// queueClaimTTL is the reservation a granted waiter holds until its
	// call claims it. If the caller never claims it, it lapses (through
	// settling) to the next waiter.
	queueClaimTTL = 2 * time.Minute
	// queueRecheck re-runs the queue while a waiter holds, so a device
	// admission refused (locked, recharging) is granted once it clears.
	queueRecheck = 3 * time.Second
	// queueBeforeClaim is a test seam: it runs between a grant and its
	// claim.
	queueBeforeClaim func()
)

// resvQueue returns the store's queue (a detached one when the handler
// has no store, so callers need no nil checks).
func (h *Handler) resvQueue() *reservations.Queue {
	if h.reservations != nil {
		return h.reservations.Queue()
	}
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

// grantRefusal says why waiter w may not have device key now, or "".
// It is asked at grant and again at claim, so a device that became
// ineligible while the waiter waited (marked personal, locked) is not
// handed over on a stale decision.
func (h *Handler) grantRefusal(w reservations.Waiter, key string) string {
	if !w.Pinned && h.isPersonal(key) {
		return "personal device; a selector never takes it"
	}
	if why := h.leaseRefusal(h.deviceIDForRef(key)); why != "" {
		return "needs_setup: " + why
	}
	return ""
}

// isPersonal reports whether ref is one of the owner's own devices.
func (h *Handler) isPersonal(ref string) bool {
	if h.inventory == nil {
		return false
	}
	e, ok := h.inventory.Lookup(ref)
	return ok && (e.Attrs["availability"] == personalDaily || containsString(e.Tags, "personal"))
}

// serveQueue grants free devices to waiters in queue order.
func (h *Handler) serveQueue() {
	if h.reservations == nil {
		return
	}
	h.serveMu.Lock()
	defer h.serveMu.Unlock()
	q := h.resvQueue()
	for _, w := range q.Prune() {
		slog.Info("reserve queue: waiter left", "ticket", w.Ticket, "owner", w.Owner, "want", w.Want, "granted", w.Granted)
		if w.Granted != "" {
			h.reservations.ReleaseExact(w.Granted, w.Owner, w.GrantGen) // its claim, if still held
		}
	}
	// A grant whose claim lapsed (nobody came for it in time) goes back
	// to waiting, so its waiter keeps its place for the next device.
	for _, w := range q.Waiters() {
		if w.Granted == "" {
			continue
		}
		if r, ok := h.reservations.Get(w.Granted); !ok || r.Owner != w.Owner {
			if w.Keep {
				// A standing order that did not come for its grant no
				// longer needs the device now; it queues again on its
				// next deferral rather than taking a claim each time.
				q.Leave(w.Ticket)
				continue
			}
			q.Regrant(w.Ticket)
		}
	}
	served := q.Serve(
		func(w reservations.Waiter, key string) string {
			if r, ok := h.reservations.Get(key); ok {
				if r.IsSettling() {
					return "settling after its last holder"
				}
				return fmt.Sprintf("held by %s until %s", r.Owner, r.ExpiresAt.Format("15:04:05"))
			}
			return h.grantRefusal(w, key)
		},
		func(w reservations.Waiter, key string) (uint64, bool) {
			r, err := h.reservations.Acquire(key, w.Owner, queueClaimTTL, w.Note)
			return r.Gen, err == nil
		},
		func(w reservations.Waiter, key string, gen uint64) {
			// The waiter left while its grant was being taken: give back
			// exactly that claim, not a renewal its owner made since.
			h.reservations.ReleaseExact(key, w.Owner, gen)
		},
	)
	for _, w := range served {
		slog.Info("reserve queue: device granted", "device", w.Granted, "owner", w.Owner, "ticket", w.Ticket,
			"waited", time.Since(w.Enqueued).Round(time.Second))
		if strings.HasPrefix(w.Owner, standingQueueOwnerPrefix) && h.standing != nil {
			go h.standing.Recheck() // its next check claims the device
		}
	}
}

// queueCandidates lists the canonical devices a reserve request accepts,
// best first, whether or not they are free: the queue waits for them.
func (h *Handler) queueCandidates(args map[string]any) (want string, pinned bool, keys []string, errRes *mcpgo.CallToolResult) {
	devStr := optString(args, "device")
	selRaw := optString(args, "selector")
	switch {
	case devStr != "" && selRaw != "":
		res, _ := toolErr("reserve: supply either device or selector, not both")
		return "", false, nil, res
	case devStr != "":
		key := h.canonicalDevice(devStr)
		return "device " + key, true, []string{key}, nil
	case selRaw == "":
		res, _ := toolErr("reserve: one of device or selector is required")
		return "", false, nil, res
	}
	var sel selector.Selector
	if err := json.Unmarshal([]byte(selRaw), &sel); err != nil {
		res, _ := toolErr("reserve: invalid selector JSON: %v", err)
		return "", false, nil, res
	}
	if sel.Platform == "" {
		res, _ := toolErr("reserve: selector.platform is required")
		return "", false, nil, res
	}
	// Physical devices first, as Resolve prefers them.
	var phys, virt []string
	for _, c := range h.selectorCandidates(sel) {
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
		return "", false, nil, res
	}
	// Canonical (sorted) form: the same selector always names the same
	// queue place, whatever order its tags and attrs arrived in.
	return "selector " + sel.Canonical(), false, keys, nil
}

// leaseRequest is what a waiter asked for.
type leaseRequest struct {
	owner, note string
	ttl         time.Duration
	allowSleep  bool
	want        string
	pinned      bool
	keys        []string
}

// errQueueGone means the waiter is no longer in the queue: its deadline
// passed, it fell silent, or its caller went away.
var errQueueGone = errors.New("no longer in the reservation queue")

// waitLease holds a waiter's place until it is granted a device (and
// claims it), until holdUntil, or until ctx ends. On a grant it returns
// the claimed reservation. At holdUntil it returns the waiter, still
// queued. When ctx ends the waiter leaves the queue and gives back any
// claim, so a caller that went away holds nothing.
func (h *Handler) waitLease(ctx context.Context, w reservations.Waiter, req leaseRequest, holdUntil time.Time) (*reservations.Reservation, reservations.Waiter, error) {
	q := h.resvQueue()
	hold := time.NewTimer(max(0, time.Until(holdUntil)))
	defer hold.Stop()
	for {
		if err := ctx.Err(); err != nil {
			h.abandonWaiter(w)
			return nil, w, err
		}
		h.serveQueue()
		cur, live := q.Touch(w.Ticket)
		if !live {
			return nil, cur, errQueueGone
		}
		w = cur
		if cur.Granted != "" {
			r, err := h.claimGrant(ctx, cur, req)
			return r, cur, err
		}
		changed := q.Changed()
		recheck := time.NewTimer(queueRecheck)
		select {
		case <-ctx.Done():
		case <-hold.C:
			recheck.Stop()
			return nil, cur, nil
		case <-changed:
		case <-recheck.C:
		}
		recheck.Stop()
	}
}

// abandonWaiter removes a waiter whose caller went away and gives back a
// claim it was granted. Leave reports the waiter as it was when removed,
// atomically with the queue's grants, so a grant made at any moment is
// either seen here or undone by Serve.
func (h *Handler) abandonWaiter(w reservations.Waiter) {
	left, ok := h.resvQueue().Leave(w.Ticket)
	if ok && left.Granted != "" && h.reservations != nil {
		h.reservations.ReleaseExact(left.Granted, left.Owner, left.GrantGen)
	}
	slog.Info("reserve queue: caller went away", "ticket", w.Ticket, "owner", w.Owner, "granted", left.Granted)
}

// claimGrant turns a granted waiter's short claim into its lease.
func (h *Handler) claimGrant(ctx context.Context, w reservations.Waiter, req leaseRequest) (*reservations.Reservation, error) {
	if queueBeforeClaim != nil {
		queueBeforeClaim()
	}
	if err := ctx.Err(); err != nil {
		h.abandonWaiter(w)
		return nil, err
	}
	if why := h.grantRefusal(w, w.Granted); why != "" {
		// It became ineligible between grant and claim: give it back and
		// keep waiting for another.
		h.reservations.ReleaseExact(w.Granted, w.Owner, w.GrantGen)
		h.resvQueue().Regrant(w.Ticket)
		return nil, fmt.Errorf("%w: %s: %s", errRegranted, w.Granted, why)
	}
	left, ok := h.resvQueue().Leave(w.Ticket)
	if !ok {
		return nil, errQueueGone
	}
	if left.Granted != w.Granted {
		if left.Granted != "" {
			h.reservations.ReleaseExact(left.Granted, left.Owner, left.GrantGen)
		}
		return nil, fmt.Errorf("the grant of %s changed before it was claimed; call again with wait_seconds", w.Granted)
	}
	r, err := h.reservations.AcquireWith(w.Granted, req.owner, req.ttl, req.note, req.allowSleep)
	if err != nil {
		return nil, fmt.Errorf("%s was granted to you but the claim lapsed before it could be taken: %w", w.Granted, err)
	}
	slog.Info("reserve queue: claimed", "device", r.Device, "owner", req.owner, "waited", time.Since(w.Enqueued).Round(time.Second))
	return &r, nil
}

// errRegranted means a grant was withdrawn at claim and the waiter keeps
// its place.
var errRegranted = errors.New("grant withdrawn")

// reserveQueued is reserve with wait_seconds or a ticket.
func (h *Handler) reserveQueued(ctx context.Context, args map[string]any, owner string, ttl time.Duration, note string) (*mcpgo.CallToolResult, error) {
	q := h.resvQueue()
	h.installLeaseHooks()
	wait := time.Duration(optNumber(args, "wait_seconds")) * time.Second
	ticket := optString(args, "ticket")

	want, pinned, keys, errRes := h.queueCandidates(args)
	if errRes != nil {
		return errRes, nil
	}
	req := leaseRequest{owner: owner, note: note, ttl: ttl, allowSleep: optBoolArg(args, "allow_sleep", false), want: want, pinned: pinned, keys: keys}

	var w reservations.Waiter
	if ticket != "" {
		cur, ok := q.Get(ticket)
		switch {
		case !ok:
			if wait <= 0 {
				return toolErr("reserve: ticket %s is not in the queue (its deadline passed, it fell silent for %s, or the daemon restarted); call again with wait_seconds to queue again", ticket, reservations.DefaultStale)
			}
			ticket = "" // join afresh below
		case cur.Owner != owner:
			return toolErr("reserve: ticket %s belongs to %s, not %s", ticket, cur.Owner, owner)
		case cur.Want != want:
			// A ticket is bound to the request it was issued for.
			return toolErr("reserve: ticket %s was issued for %s, not %s; a ticket cannot be moved to another device or selector", ticket, cur.Want, want)
		default:
			if cur, ok = q.Touch(ticket); !ok {
				return toolErr("reserve: ticket %s expired (deadline %s); call again with wait_seconds to queue again", ticket, cur.Deadline.Format(time.RFC3339))
			}
			if !pinned {
				q.SetCandidates(ticket, keys) // new devices may match the selector
			}
			w = cur
		}
	}
	if ticket == "" {
		if wait <= 0 {
			return toolErr("reserve: wait_seconds must be positive to queue")
		}
		w = q.Join(owner, want, pinned, note, ttl, wait, keys)
	}

	// A caller that has just joined hears its place at once, so a person
	// at the CLI sees where they stand; later calls hold for a change.
	holdUntil := time.Now().Add(min(queuePollHold, time.Until(w.Deadline)))
	if ticket == "" {
		holdUntil = time.Now()
	}
	for {
		r, cur, err := h.waitLease(ctx, w, req, holdUntil)
		switch {
		case errors.Is(err, errRegranted):
			w = cur
			continue
		case errors.Is(err, errQueueGone):
			return toolErr("reserve: waited %s for %s and it never came to you (your queue deadline passed); call again with wait_seconds to queue again",
				time.Since(cur.Enqueued).Round(time.Second), want)
		case err != nil && ctx.Err() != nil:
			return toolErr("reserve: cancelled while queued for %s; you left the queue and hold nothing", want)
		case err != nil:
			return toolErr("reserve: %v", err)
		case r != nil:
			h.openRunOnReserve(ctx, r.Device, owner, note, args)
			return toolJSON(queuedReservation{Reservation: *r, QueuedSeconds: int(time.Since(cur.Enqueued).Seconds()), Ticket: cur.Ticket})
		}
		return toolJSON(h.queueStatusFor(cur))
	}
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
		Hint:          "call reserve again with this ticket (and the same owner and device or selector) to keep your place; a waiter that does not call for 90s is dropped",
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

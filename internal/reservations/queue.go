// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package reservations

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Reservation queue.
//
// Before the queue, callers that found a device taken polled reserve in
// their own loops. Whoever polled at the right moment won, so several
// runs waiting on one device starved each other, and a 45-minute wait
// could expire without the device ever coming free to that caller. The
// queue makes waiting first-come, first-served: a waiter joins once and
// gets a ticket; a device that comes free goes to the earliest waiter
// that accepts it, granted inside the daemon, so a poller outside the
// queue cannot snatch it in between.
//
// The queue does not know how devices are chosen or admitted. Its owner
// (the MCP handler) refreshes each waiter's Candidates and supplies the
// free and grant functions to Serve.

// DefaultHoldEstimate is assumed for a device's typical hold when the
// queue has not seen a release on it yet.
const DefaultHoldEstimate = 15 * time.Minute

// holdSamples is how many recent holds per device feed the estimate.
const holdSamples = 10

// DefaultStale drops a waiter that has not called for this long: its
// caller has gone and must not hold the queue up.
const DefaultStale = 90 * time.Second

// Waiter is one caller in the queue.
type Waiter struct {
	Ticket string `json:"ticket"`
	Owner  string `json:"owner"`
	Want   string `json:"want"` // what the caller asked for: a device or a selector
	// Pinned is true when the caller named one device; a selector waiter
	// is never granted a personal device.
	Pinned bool `json:"pinned,omitempty"`
	// Keep exempts the waiter from the stale rule: spyder itself is the
	// caller (a pending action or standing order), so it cannot have
	// gone away while the daemon runs. Its deadline still applies.
	Keep bool          `json:"keep,omitempty"`
	Note string        `json:"note,omitempty"`
	TTL  time.Duration `json:"-"`
	// Candidates are the canonical device keys this waiter accepts, in
	// preference order. The handler refreshes them for selector waiters.
	Candidates []string  `json:"candidates"`
	Enqueued   time.Time `json:"enqueued_at"`
	Deadline   time.Time `json:"deadline"`
	LastSeen   time.Time `json:"last_seen"`
	// Granted is the device handed to this waiter, once it has one, and
	// GrantGen the generation of the claim taken for it (so giving the
	// claim back never releases a renewal made since).
	Granted  string `json:"granted,omitempty"`
	GrantGen uint64 `json:"grant_gen,omitempty"`
	// Blocked says why the waiter has not been served (holders, or a
	// device admission refuses), as of the last Serve.
	Blocked string `json:"blocked,omitempty"`
}

// Queue is a FIFO of waiters for devices. It is safe for concurrent use.
type Queue struct {
	mu      sync.Mutex
	now     func() time.Time
	waiters []*Waiter
	holds   map[string][]time.Duration // device → recent hold durations
	changed chan struct{}              // closed and replaced on each change
	stale   time.Duration
}

// NewQueue returns an empty queue. now may be nil (time.Now).
func NewQueue(now func() time.Time) *Queue {
	if now == nil {
		now = time.Now
	}
	return &Queue{now: now, holds: map[string][]time.Duration{}, changed: make(chan struct{}), stale: DefaultStale}
}

// SetStale changes how long a silent waiter keeps its place.
func (q *Queue) SetStale(d time.Duration) {
	q.mu.Lock()
	q.stale = d
	q.mu.Unlock()
}

// liveLocked reports whether w still holds its place: before its
// deadline and heard from within the stale window.
func (q *Queue) liveLocked(w *Waiter, now time.Time) bool {
	return !now.After(w.Deadline) && (w.Keep || now.Sub(w.LastSeen) <= q.stale)
}

// ahead returns how many live, unserved waiters accepting key are ahead
// of owner (all of them when owner is not waiting for key), and the
// first. The store calls it under its own lock, so it touches nothing
// but the queue.
func (q *Queue) ahead(key, owner string) (head string, n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	for _, w := range q.waiters {
		if w.Granted != "" || !q.liveLocked(w, now) || !slices.Contains(w.Candidates, key) {
			continue
		}
		if w.Owner == owner {
			return head, n
		}
		if n == 0 {
			head = w.Owner
		}
		n++
	}
	return head, n
}

// signalLocked wakes everyone blocked in Changed.
func (q *Queue) signalLocked() {
	close(q.changed)
	q.changed = make(chan struct{})
}

// Changed returns a channel that closes at the queue's next change.
func (q *Queue) Changed() <-chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.changed
}

// Join adds a waiter, or returns the existing one when the same owner is
// already waiting for the same thing (a retried call keeps its place).
// A rejoin never extends the waiter's deadline: the wait it asked for
// first is the wait it gets.
func (q *Queue) Join(owner, want string, pinned bool, note string, ttl, wait time.Duration, candidates []string) Waiter {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	for _, w := range q.waiters {
		if w.Owner == owner && w.Want == want && q.liveLocked(w, now) {
			w.LastSeen = now
			if candidates != nil {
				w.Candidates = slices.Clone(candidates)
			}
			return *w
		}
	}
	w := &Waiter{
		Ticket:     newTicket(),
		Owner:      owner,
		Want:       want,
		Pinned:     pinned,
		Note:       note,
		TTL:        ttl,
		Candidates: slices.Clone(candidates),
		Enqueued:   now,
		Deadline:   now.Add(wait),
		LastSeen:   now,
	}
	q.waiters = append(q.waiters, w)
	q.signalLocked()
	return *w
}

// JoinKept is Join for a waiter spyder itself holds (see Waiter.Keep).
func (q *Queue) JoinKept(owner, want string, note string, ttl, wait time.Duration, candidates []string) Waiter {
	w := q.Join(owner, want, true, note, ttl, wait, candidates)
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, x := range q.waiters {
		if x.Ticket == w.Ticket {
			x.Keep = true
			w.Keep = true
		}
	}
	return w
}

// Get returns a waiter by ticket without touching it.
func (q *Queue) Get(ticket string) (Waiter, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, w := range q.waiters {
		if w.Ticket == ticket {
			return *w, true
		}
	}
	return Waiter{}, false
}

// Touch is the waiter's heartbeat. It checks the deadline and the stale
// window first: a waiter that has already lost its place is removed and
// reported gone, never revived by a late call.
func (q *Queue) Touch(ticket string) (Waiter, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	for i, w := range q.waiters {
		if w.Ticket != ticket {
			continue
		}
		if !q.liveLocked(w, now) {
			q.waiters = slices.Delete(q.waiters, i, i+1)
			q.signalLocked()
			return *w, false
		}
		w.LastSeen = now
		return *w, true
	}
	return Waiter{}, false
}

// SetCandidates replaces a waiter's candidates.
func (q *Queue) SetCandidates(ticket string, candidates []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, w := range q.waiters {
		if w.Ticket == ticket {
			w.Candidates = slices.Clone(candidates)
		}
	}
}

// Regrant withdraws a waiter's grant; it keeps its place and waits for
// another device.
func (q *Queue) Regrant(ticket string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, w := range q.waiters {
		if w.Ticket == ticket {
			w.Granted, w.GrantGen = "", 0
			q.signalLocked()
		}
	}
}

// Leave removes a waiter, served or not.
//
// It returns the waiter as it was when removed, so a caller giving up its
// place sees, atomically, any grant made to it (and gives the device
// back).
func (q *Queue) Leave(ticket string) (Waiter, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, w := range q.waiters {
		if w.Ticket == ticket {
			q.waiters = slices.Delete(q.waiters, i, i+1)
			q.signalLocked()
			return *w, true
		}
	}
	return Waiter{}, false
}

// Find returns the waiter owner has queued for want, if any.
func (q *Queue) Find(owner, want string) (Waiter, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, w := range q.waiters {
		if w.Owner == owner && w.Want == want {
			return *w, true
		}
	}
	return Waiter{}, false
}

// Prune removes waiters that are past their deadline or have not been
// heard from within the stale window (a caller that died while
// waiting), and returns them. A
// granted waiter is pruned too: its grant is a short claim reservation
// that lapses on its own.
func (q *Queue) Prune() []Waiter {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	var gone []Waiter
	kept := q.waiters[:0]
	for _, w := range q.waiters {
		if !q.liveLocked(w, now) {
			gone = append(gone, *w)
			continue
		}
		kept = append(kept, w)
	}
	q.waiters = kept
	if len(gone) > 0 {
		q.signalLocked()
	}
	return gone
}

// Waiters returns a snapshot in queue order.
func (q *Queue) Waiters() []Waiter {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Waiter, len(q.waiters))
	for i, w := range q.waiters {
		out[i] = *w
	}
	return out
}

// Wants reports how many unserved waiters accept device key.
func (q *Queue) Wants(key string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, w := range q.waiters {
		if w.Granted == "" && slices.Contains(w.Candidates, key) {
			n++
		}
	}
	return n
}

// Serve hands free devices to waiters in queue order. For each unserved
// waiter, earliest first, it offers that waiter's candidates in order;
// free(waiter, key) says whether that waiter can take the device now (""
// when it can, or why not), and grant(waiter, key) takes it on the
// waiter's behalf. A
// device granted in this pass is not offered again. Serve returns the
// waiters it served.
//
// free and grant run without the queue lock held, so they may consult
// the reservation store and the inventory.
func (q *Queue) Serve(free func(w Waiter, key string) string, grant func(w Waiter, key string) (gen uint64, ok bool), undo func(w Waiter, key string, gen uint64)) []Waiter {
	pending := q.Waiters()
	taken := map[string]bool{}
	var served []Waiter
	blocked := map[string]string{}
	for _, w := range pending {
		if w.Granted != "" {
			taken[w.Granted] = true
		}
	}
	for _, w := range pending {
		if w.Granted != "" {
			continue
		}
		var why []string
		for _, key := range w.Candidates {
			if taken[key] {
				why = append(why, key+": promised to an earlier waiter")
				continue
			}
			if reason := free(w, key); reason != "" {
				why = append(why, key+": "+reason)
				continue
			}
			gen, ok := grant(w, key)
			if !ok {
				why = append(why, key+": taken while granting")
				continue
			}
			taken[key] = true
			// Publish at once, under the lock a leaving waiter takes: either
			// the waiter is still here and now holds the grant (and a later
			// Leave hands it back), or it has already left and the claim is
			// undone here. No claim is ever left without a waiter.
			if !q.publish(w.Ticket, key, gen) {
				undo(w, key, gen)
				break
			}
			w.Granted, w.GrantGen = key, gen
			served = append(served, w)
			break
		}
		if w.Granted == "" {
			blocked[w.Ticket] = joinLimited(why, 3)
		}
	}
	q.mu.Lock()
	for _, w := range q.waiters {
		if b, ok := blocked[w.Ticket]; ok && w.Granted == "" {
			w.Blocked = b
		}
	}
	q.mu.Unlock()
	return served
}

// publish records a grant on a waiter that is still queued.
func (q *Queue) publish(ticket, key string, gen uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, w := range q.waiters {
		if w.Ticket == ticket && w.Granted == "" {
			w.Granted, w.GrantGen = key, gen
			w.Blocked = ""
			q.signalLocked()
			return true
		}
	}
	return false
}

// Position returns a waiter's 1-based place among the unserved waiters
// that compete with it (share a candidate device), and how many such
// waiters there are in all. A granted waiter has position 0.
func (q *Queue) Position(ticket string) (position, competing int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var me *Waiter
	for _, w := range q.waiters {
		if w.Ticket == ticket {
			me = w
		}
	}
	if me == nil || me.Granted != "" {
		return 0, 0
	}
	for _, w := range q.waiters {
		if w.Granted != "" || !overlaps(w.Candidates, me.Candidates) {
			continue
		}
		competing++
		if w == me {
			position = competing
		}
	}
	return position, competing
}

// NoteHold records how long a device was held, for wait estimates.
func (q *Queue) NoteHold(key string, d time.Duration) {
	if d <= 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	h := append(q.holds[key], d)
	if len(h) > holdSamples {
		h = h[len(h)-holdSamples:]
	}
	q.holds[key] = h
}

// TypicalHold is the mean of a device's recent holds, or
// DefaultHoldEstimate.
func (q *Queue) TypicalHold(key string) time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	h := q.holds[key]
	if len(h) == 0 {
		return DefaultHoldEstimate
	}
	var sum time.Duration
	for _, d := range h {
		sum += d
	}
	return sum / time.Duration(len(h))
}

// Holding describes a device's current hold, for EstimateWait.
type Holding struct {
	Key       string
	Since     time.Time // zero when the device is free
	ExpiresAt time.Time
}

// EstimateWait estimates when the waiter at position (1-based among its
// competitors) gets one of the given candidate devices. Each held device
// is expected back at the earlier of its expiry and its start plus its
// typical hold; each later waiter is expected to hold a device for its
// typical hold. It is an estimate: holders release early or renew.
func (q *Queue) EstimateWait(position int, held []Holding) time.Duration {
	if position <= 0 || len(held) == 0 {
		return 0
	}
	now := q.now()
	next := make([]time.Time, len(held))
	typical := make([]time.Duration, len(held))
	for i, h := range held {
		typical[i] = q.TypicalHold(h.Key)
		switch {
		case h.Since.IsZero():
			next[i] = now
		default:
			t := h.Since.Add(typical[i])
			if !h.ExpiresAt.IsZero() && h.ExpiresAt.Before(t) {
				t = h.ExpiresAt
			}
			if t.Before(now) {
				t = now
			}
			next[i] = t
		}
	}
	var at time.Time
	for range position {
		i := 0
		for j := range next {
			if next[j].Before(next[i]) {
				i = j
			}
		}
		at = next[i]
		next[i] = at.Add(typical[i])
	}
	return at.Sub(now)
}

func overlaps(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func joinLimited(parts []string, n int) string {
	sort.Strings(parts)
	if len(parts) > n {
		extra := len(parts) - n
		parts = append(parts[:n:n], "and "+strconv.Itoa(extra)+" more")
	}
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "; "
		}
		out += p
	}
	return out
}

func newTicket() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "q-" + hex.EncodeToString(b[:])
}

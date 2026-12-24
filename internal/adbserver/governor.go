// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Every `adb connect` to a phone makes Android post "Wireless debugging
// connected", with a sound. When something keeps dropping the
// attachment (on 2026-12-14, a dev daemon that did not know the Fold's
// enrolled identity disconnected it every five seconds), reconnecting
// at once each discovery round nags the owner every five seconds
// (🎯T336). The governor spaces reconnects out whatever the cause, and
// further for a personal device. It never stops for good: the cause
// usually goes away by itself (a second daemon exits, the Mac wakes,
// the phone rejoins), and an owner who is not at the Mac cannot be
// asked to plug the phone in.
const (
	// flapWindow: a reconnect this soon after the previous one means the
	// attachment was dropped, not that the device came back later. It is
	// also how long a device must stay unadvertised to count as gone.
	flapWindow = 2 * time.Minute
	// flapBackoffFrom quick reconnects in a row start the backoff.
	flapBackoffFrom = 2
	flapBackoffBase = 30 * time.Second
	flapBackoffMax  = 30 * time.Minute
	// personalSuspendAt quick reconnects in a row suspend a personal
	// device: it is retried only every personalRetryBase, doubling to
	// flapBackoffMax, and at once when something changes.
	personalSuspendAt = 4
	personalRetryBase = 5 * time.Minute
)

type reconnectState struct {
	last     time.Time // when spyder last reconnected it
	lastSeen time.Time // when its attachment was last seen up
	flaps    int
	next     time.Time
	// suspended: a personal device past personalSuspendAt.
	suspended bool
	// excused: the next reconnect follows a sleep or an absence, so the
	// attachment it replaces was not dropped by anyone.
	excused bool
}

// A connect that attached but did not prove the enrolled identity also
// notified the phone. It is held per address, so that an impostor's
// advertisement cannot delay the genuine phone's.
type failedEndpoint struct {
	id, why string
	n       int
	next    time.Time
}

type presence struct {
	at        time.Time
	endpoints map[string]bool
}

type reconnectGovernor struct {
	mu   sync.Mutex
	m    map[string]*reconnectState
	fail map[string]*failedEndpoint // by address
	on   map[string]*presence       // by id
}

func newReconnectGovernor() *reconnectGovernor {
	return &reconnectGovernor{
		m:    map[string]*reconnectState{},
		fail: map[string]*failedEndpoint{},
		on:   map[string]*presence{},
	}
}

func doubled(base time.Duration, n int) time.Duration {
	d := base << n
	if d > flapBackoffMax || d <= 0 || n > 20 {
		return flapBackoffMax
	}
	return d
}

// allow reports whether a reconnect to id at endpoint may be attempted
// now, and if not, why.
func (g *reconnectGovernor) allow(id, endpoint string, now time.Time) (bool, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s := g.m[id]; s != nil && now.Before(s.next) {
		why := "its Wi-Fi attachment keeps being dropped right after each reconnect"
		if s.suspended {
			why += ", so spyder now retries only occasionally to spare its notifications"
		}
		return false, why + "; next attempt at " + s.next.Format("15:04:05")
	}
	if f := g.fail[endpoint]; f != nil && f.id == id && now.Before(f.next) {
		return false, f.why + "; next attempt at " + f.next.Format("15:04:05")
	}
	return true, ""
}

// dropping reports whether id waits out a delay because its attachments
// keep being dropped: the one delay a retry (Resume) does something about.
// A failed identity proof is also delayed, but enrolment over USB cures it.
func (g *reconnectGovernor) dropping(id string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.m[id]
	return s != nil && now.Before(s.next)
}

// connected records a successful reconnect of id at endpoint.
func (g *reconnectGovernor) connected(id, endpoint string, personal bool, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fail, endpoint)
	s := g.m[id]
	if s == nil {
		s = &reconnectState{}
		g.m[id] = s
	}
	// A reconnect is a flap when the previous attachment did not stay
	// up for flapWindow. Time spent waiting out a backoff does not
	// count as staying up.
	switch {
	case s.excused:
		s.excused = false
	case !s.last.IsZero() && s.lastSeen.Sub(s.last) < flapWindow:
		s.flaps++
	default:
		s.flaps = 0
	}
	s.last, s.lastSeen = now, now
	s.suspended = personal && s.flaps >= personalSuspendAt
	switch {
	case s.suspended:
		d := doubled(personalRetryBase, s.flaps-personalSuspendAt)
		s.next = now.Add(d)
		slog.Warn("adb: a personal device's Wi-Fi attachment keeps being dropped; reconnecting it only occasionally, another adb client may be disconnecting it", "device", id, "quick_reconnects", s.flaps, "next_attempt_in", d)
	case s.flaps >= flapBackoffFrom:
		d := doubled(flapBackoffBase, s.flaps-flapBackoffFrom)
		s.next = now.Add(d)
		slog.Warn("adb: Wi-Fi attachment keeps being dropped; backing off reconnects", "device", id, "quick_reconnects", s.flaps, "next_attempt_in", d)
	default:
		s.next = time.Time{}
	}
}

// failed records that a connect to endpoint attached and then did not
// prove id's identity.
func (g *reconnectGovernor) failed(id, endpoint, why string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f := g.fail[endpoint]
	if f == nil || f.id != id {
		f = &failedEndpoint{id: id}
		g.fail[endpoint] = f
	}
	f.why, f.next = why, now.Add(doubled(flapBackoffBase, f.n))
	f.n++
}

// seen records that id's attachment is up.
func (g *reconnectGovernor) seen(id string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s := g.m[id]; s != nil {
		s.lastSeen = now
		if now.Sub(s.last) >= flapWindow {
			s.flaps, s.suspended, s.next = 0, false, time.Time{}
		}
	}
}

// advertised records that id is on the network at endpoint. A device
// that comes back after being gone, or on a new port (Wireless debugging
// was toggled), is retried at once.
func (g *reconnectGovernor) advertised(id, endpoint string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.on[id]
	if p == nil {
		p = &presence{endpoints: map[string]bool{}}
		g.on[id] = p
	}
	returned := !p.at.IsZero() && now.Sub(p.at) >= flapWindow
	moved := !p.at.IsZero() && !p.endpoints[endpoint]
	if returned {
		clear(p.endpoints)
		g.forgetFailures(id)
	}
	p.at, p.endpoints[endpoint] = now, true
	if s := g.m[id]; s != nil && (returned || moved) {
		s.retry()
	}
}

// woke retries everything at once: the Mac slept, which drops
// attachments and leaves the network as if nothing had been tried.
func (g *reconnectGovernor) woke() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range g.m {
		s.retry()
	}
	clear(g.fail)
}

func (s *reconnectState) retry() {
	s.next, s.excused = time.Time{}, true
}

// suspended reports whether id is a personal device now retried only
// occasionally.
func (g *reconnectGovernor) suspended(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.m[id]
	return s != nil && s.suspended
}

// held lists the devices a reconnect is currently waiting on.
func (g *reconnectGovernor) held(now time.Time) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var ids []string
	for id, s := range g.m {
		if s.suspended || now.Before(s.next) {
			ids = append(ids, id)
		}
	}
	for _, f := range g.fail {
		if now.Before(f.next) {
			ids = append(ids, f.id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// reset forgets id's history: it is on USB, where the owner has plugged
// it in on purpose, or someone asked for a retry.
func (g *reconnectGovernor) reset(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.m, id)
	g.forgetFailures(id)
}

func (g *reconnectGovernor) forgetFailures(id string) {
	for k, f := range g.fail {
		if f.id == id {
			delete(g.fail, k)
		}
	}
}

// Resume forgets every delay on automatic Wi-Fi reconnects for id, or
// for all devices when id is empty, so the next discovery round (within
// seconds) tries at once. It returns the devices that were being held.
func Resume(id string) []string {
	var resumed []string
	for _, held := range reconnects.held(now()) {
		if id == "" || id == held {
			resumed = append(resumed, held)
			reconnects.reset(held)
			clearBlocked(held)
		}
	}
	if id != "" {
		reconnects.reset(id)
		clearBlocked(id)
	}
	return resumed
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"log/slog"
	"sync"
	"time"
)

// Every `adb connect` to a phone makes Android post "Wireless debugging
// connected", with a sound. When something keeps dropping the
// attachment (on 2026-12-14, a dev daemon that did not know the Fold's
// enrolled identity disconnected it every five seconds), reconnecting
// at once each discovery round nags the owner every five seconds
// (🎯T336). The governor backs reconnects off whatever the cause, and
// for a personal device stops them until it is seen on USB again.
const (
	// flapWindow: a reconnect this soon after the previous one means the
	// attachment was dropped, not that the device came back later.
	flapWindow = 2 * time.Minute
	// flapBackoffFrom quick reconnects in a row start the backoff.
	flapBackoffFrom = 2
	flapBackoffBase = 30 * time.Second
	flapBackoffMax  = 30 * time.Minute
	// personalStopAt quick reconnects in a row stop reconnecting a
	// personal device altogether.
	personalStopAt = 4
)

type reconnectState struct {
	last     time.Time // when spyder last reconnected it
	lastSeen time.Time // when its attachment was last seen up
	flaps    int
	next     time.Time
	stopped  bool
}

type reconnectGovernor struct {
	mu sync.Mutex
	m  map[string]*reconnectState
}

func newReconnectGovernor() *reconnectGovernor {
	return &reconnectGovernor{m: map[string]*reconnectState{}}
}

// allow reports whether a reconnect to id may be attempted now, and if
// not, why.
func (g *reconnectGovernor) allow(id string, now time.Time) (bool, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.m[id]
	switch {
	case s == nil:
		return true, ""
	case s.stopped:
		return false, "its Wi-Fi attachment kept being dropped right after each reconnect, so spyder stopped reconnecting it rather than notify the owner each time; connect it by USB (or restart spyder) to resume"
	case now.Before(s.next):
		return false, "its Wi-Fi attachment keeps being dropped right after each reconnect; next attempt at " + s.next.Format("15:04:05")
	}
	return true, ""
}

// connected records a successful reconnect of id.
func (g *reconnectGovernor) connected(id string, personal bool, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.m[id]
	if s == nil {
		s = &reconnectState{}
		g.m[id] = s
	}
	// A reconnect is a flap when the previous attachment did not stay
	// up for flapWindow. Time spent waiting out a backoff does not
	// count as staying up.
	if !s.last.IsZero() && s.lastSeen.Sub(s.last) < flapWindow {
		s.flaps++
	} else {
		s.flaps = 0
	}
	s.last, s.lastSeen = now, now
	switch {
	case personal && s.flaps >= personalStopAt:
		s.stopped = true
		slog.Warn("adb: stopped reconnecting a personal device whose Wi-Fi attachment keeps being dropped; another adb client may be disconnecting it", "device", id, "quick_reconnects", s.flaps)
	case s.flaps >= flapBackoffFrom:
		d := flapBackoffBase << (s.flaps - flapBackoffFrom)
		if d > flapBackoffMax || d <= 0 {
			d = flapBackoffMax
		}
		s.next = now.Add(d)
		slog.Warn("adb: Wi-Fi attachment keeps being dropped; backing off reconnects", "device", id, "quick_reconnects", s.flaps, "next_attempt_in", d)
	}
}

// seen records that id's attachment is up.
func (g *reconnectGovernor) seen(id string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s := g.m[id]; s != nil {
		s.lastSeen = now
	}
}

// reset forgets id's history: it is on USB, where the owner has
// plugged it in on purpose.
func (g *reconnectGovernor) reset(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.m, id)
}

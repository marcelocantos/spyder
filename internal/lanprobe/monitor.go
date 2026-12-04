// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lanprobe

import (
	"sync"
	"time"
)

// Confirmations is how many consecutive probes must agree before a
// device's state changes. One lost probe (a phone napping its radio)
// is not news.
const Confirmations = 2

// Change is a settled state change for one device.
type Change struct {
	DeviceID string
	From     Status // zero State on first sighting
	To       Status
}

// Monitor settles per-device observations into statuses.
type Monitor struct {
	mu      sync.Mutex
	status  map[string]*Status
	pending map[string]pending
	player  map[string]*PlayerPaths
	cursor  map[string]PlayerCursor
}

type pending struct {
	state string
	count int
}

// NewMonitor returns an empty monitor.
func NewMonitor() *Monitor {
	return &Monitor{
		status:  map[string]*Status{},
		pending: map[string]pending{},
		player:  map[string]*PlayerPaths{},
		cursor:  map[string]PlayerCursor{},
	}
}

// PlayerCursor says which player log lines the next probe of id should
// read.
func (m *Monitor) PlayerCursor(id string) PlayerCursor {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cursor[id]
}

// Observe records one probe of id at now. It returns the change when the
// device's settled state changed (including the first sighting), and
// ok=false otherwise.
func (m *Monitor) Observe(id string, obs Observation, now time.Time) (Change, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	next := m.nextLocked(id, obs, now)
	cur := m.status[id]
	if cur == nil {
		next.Since = now
		m.status[id] = &next
		delete(m.pending, id)
		return Change{DeviceID: id, To: next}, true
	}
	if obs.State == cur.State {
		delete(m.pending, id)
		next.Since = cur.Since
		*cur = next
		return Change{}, false
	}
	p := m.pending[id]
	if p.state != obs.State {
		p = pending{state: obs.State}
	}
	p.count++
	if p.count < Confirmations {
		m.pending[id] = p
		// Keep the settled state and the Wi-Fi association that went
		// with it: when the change settles, the event reports what the
		// device had before it went wrong.
		cur.CheckedAt = now
		cur.Player = next.Player
		return Change{}, false
	}
	delete(m.pending, id)
	prev := *cur
	next.Since = now
	*cur = next
	return Change{DeviceID: id, From: prev, To: next}, true
}

// Set records a probe of id without waiting for confirmation, as after
// an explicit reconnect, where the caller knows the state just changed.
func (m *Monitor) Set(id string, obs Observation, now time.Time) (Change, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	next := m.nextLocked(id, obs, now)
	delete(m.pending, id)
	cur := m.status[id]
	if cur != nil && cur.State == next.State {
		next.Since = cur.Since
		*cur = next
		return Change{}, false
	}
	next.Since = now
	var prev Status
	if cur != nil {
		prev = *cur
	}
	m.status[id] = &next
	return Change{DeviceID: id, From: prev, To: next}, true
}

// nextLocked counts obs's player sessions and builds the status it
// describes, without Since.
func (m *Monitor) nextLocked(id string, obs Observation, now time.Time) Status {
	c := m.cursor[id]
	if !obs.PlayerReadAt.IsZero() {
		c.ReadFrom = obs.PlayerReadAt
	}
	if len(obs.PlayerSessions) > 0 {
		pp := m.player[id]
		if pp == nil {
			pp = &PlayerPaths{}
			m.player[id] = pp
		}
		pp.Add(obs.PlayerSessions)
		c.LastSession = obs.PlayerSessions[len(obs.PlayerSessions)-1].At
	}
	m.cursor[id] = c
	next := Status{
		State:      obs.State,
		ToDevice:   obs.ToDevice,
		FromDevice: obs.FromDevice,
		HostIP:     obs.HostIP,
		WiFi:       obs.WiFi,
		Detail:     obs.Detail,
		CheckedAt:  now,
	}
	if pp := m.player[id]; pp != nil {
		c := *pp
		next.Player = &c
	}
	return next
}

// Get returns id's status when it was checked within fresh of now.
func (m *Monitor) Get(id string, now time.Time, fresh time.Duration) (Status, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.status[id]
	if s == nil || now.Sub(s.CheckedAt) > fresh {
		return Status{}, false
	}
	return *s, true
}

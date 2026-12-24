// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"time"

	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/notice"
)

// unreachableAfter is how long a device the owner relies on must be on
// the network and unusable before the owner is told.
const unreachableAfter = 10 * time.Minute

type reachState struct {
	since      time.Time // first seen unusable; zero while usable or gone
	advertised time.Time
	raised     bool
	known      bool // this process has said something about the notice
}

// reachWatch keeps one notice up while a personal device is here but
// spyder cannot use it. A phone that has left the network is not a
// fault and is not reported.
type reachWatch struct {
	sink notice.Sink
	m    map[string]*reachState
}

func newReachWatch(sink notice.Sink) *reachWatch {
	return &reachWatch{sink: sink, m: map[string]*reachState{}}
}

func unreachableKey(id string) string { return "device:" + id + "/unreachable" }

func (w *reachWatch) observe(inv *inventory.Store, advertised, usable map[string]bool, now time.Time) {
	if w.sink == nil {
		return
	}
	for _, e := range inv.Entries() {
		id := e.AndroidSerial
		if e.Platform != "android" || id == "" || !personalDevice(inv, id) {
			continue
		}
		s := w.m[id]
		if s == nil {
			s = &reachState{}
			w.m[id] = s
		}
		if advertised[id] {
			s.advertised = now
		}
		// Gone whether or not its reconnect is suspended (🎯T342):
		// discovery reports a suspended device as it does any other, and
		// a phone that has left the network is not a fault.
		gone := !advertised[id] && now.Sub(s.advertised) >= flapWindow
		// A suspended device's brief attachment is not a recovery:
		// clearing on it would post the notice again each retry.
		switch {
		case usable[id] && !reconnects.suspended(id) || gone:
			s.since = time.Time{}
			// Once at start too: the previous process may have left
			// the notice up.
			if s.raised || !s.known {
				_ = w.sink.Clear(unreachableKey(id))
			}
			s.raised, s.known = false, true
		case !advertised[id]:
			// A missed discovery round decides nothing.
		case s.since.IsZero():
			s.since = now
		case !s.raised && now.Sub(s.since) >= unreachableAfter:
			name := e.Alias
			if name == "" {
				name = id
			}
			body := WirelessBlocker(id)
			if body == "" {
				body = "it is on Wi-Fi but has no usable attachment"
			}
			resume := "spyder wifi_resume --device=" + notice.ShellQuote(name)
			_ = w.sink.Raise(notice.Notice{
				Key:   unreachableKey(id),
				Title: "Spyder cannot reach " + name + " over Wi-Fi",
				Body: "Since " + s.since.Format("15:04") + ": " + body + ". Installs for it wait; spyder keeps retrying. " +
					"To retry now run `" + resume + "`; if that fails, turn Wireless debugging off and on.",
				Run:      []string{resume},
				Severity: notice.SeverityWarning,
			})
			s.raised, s.known = true, true
		}
	}
}

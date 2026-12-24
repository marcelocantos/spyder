// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"strings"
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
	known      bool      // this process has said something about the notice
	helps      recovery  // what the raised notice asks for
	pending    recovery  // other advice that now applies, until it settles
	changed    time.Time // since when pending has applied; zero if none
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
		case usable[id]:
			// A suspended device attached for the moment: the next round
			// says whether it was dropped again.
		case now.Sub(s.since) >= unreachableAfter:
			why, helps := wirelessBlocker(id)
			if s.raised {
				if helps == s.helps {
					s.changed = time.Time{}
					break
				}
				// The cause changed, so the notice asks for the wrong
				// thing. Say so once that one advice has settled.
				if s.changed.IsZero() || helps != s.pending {
					s.pending, s.changed = helps, now
				}
				if now.Sub(s.changed) < flapWindow {
					break
				}
			}
			name := e.Alias
			if name == "" {
				name = id
			}
			_ = w.sink.Raise(unreachableNotice(id, name, why, helps, s.since))
			s.raised, s.known, s.helps, s.changed = true, true, helps, time.Time{}
		}
	}
}

// unreachableNotice tells the owner why, and asks only for what helps
// against that. The retry button is for a delay a retry clears.
func unreachableNotice(id, name, why string, helps recovery, since time.Time) notice.Notice {
	if why == "" {
		why = "it is on Wi-Fi but has no usable attachment"
	}
	n := notice.Notice{
		Key:      unreachableKey(id),
		Title:    "Spyder cannot reach " + name + " over Wi-Fi",
		Severity: notice.SeverityWarning,
	}
	next := ""
	switch helps {
	case recoverResume:
		// The serial, not the alias: an alias moved to another phone
		// must not redirect a button still on screen.
		resume := resumeCommand(id)
		n.Run = []string{resume}
		next = "Installs for it wait; spyder keeps retrying. To retry now run `" + resume + "`; if that fails, turn Wireless debugging off and on."
	case recoverToggle:
		next = "Installs for it wait; spyder keeps retrying. If it stays like this, turn Wireless debugging off and on."
	case recoverWait, recoverMacNetwork: // nothing more, or why already says it
		next = "Installs for it wait; spyder keeps retrying."
	case recoverUSB, recoverMacRestart, recoverMacPermission: // why already says it
		next = "Installs for it wait until then."
	}
	n.Body = "Since " + since.Format("15:04") + ": " + strings.TrimSuffix(why, ".") + ". " + next
	return n
}

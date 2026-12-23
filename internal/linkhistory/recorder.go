// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package linkhistory records every change in how a phone or tablet is
// attached to the Mac: it connected, it dropped, its adb authorisation
// changed, it moved between USB and Wi-Fi, its USB speed or host port
// changed (🎯T347). The events land in the telemetry database, so a
// flapping port can be investigated after the fact.
//
// Observers (adb's track-devices frames, usbmuxd's attach and detach
// stream) report what they see; the Recorder compares it with what it
// last knew and stores the difference. It owns no polling of its own.
package linkhistory

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/telemetry"
)

// Event sources, as stored in link_events.source.
const (
	SourceADB     = "adb"     // adb track-devices frame
	SourceUSBMux  = "usbmux"  // usbmuxd attach/detach stream
	SourceSample  = "sample"  // the minute sample noticed a speed or port change
	SourceStartup = "startup" // found on the first look after spyder started
)

// Recorder compares observed links with the last known ones and stores
// each change. It is safe for concurrent use.
type Recorder struct {
	db    *telemetry.DB
	names func(id string) string
	now   func() time.Time

	mu       sync.Mutex
	last     map[string]telemetry.Link
	platform map[string]string
	looked   map[string]bool // platforms observed at least once since start
}

// Args constructs a Recorder.
type Args struct {
	DB *telemetry.DB
	// Names returns a device's inventory alias, or "".
	Names func(id string) string
	// Now defaults to time.Now.
	Now func() time.Time
}

// New returns a Recorder seeded from the database, so a restart does not
// report devices that never moved as connecting again.
func New(args Args) (*Recorder, error) {
	r := &Recorder{
		db: args.DB, names: args.Names, now: args.Now,
		last: map[string]telemetry.Link{}, platform: map[string]string{}, looked: map[string]bool{},
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.db == nil {
		return nil, fmt.Errorf("linkhistory: no database")
	}
	prior, err := r.db.LastLinks()
	if err != nil {
		return nil, fmt.Errorf("linkhistory: seed: %w", err)
	}
	for id, dl := range prior {
		r.last[id] = dl.Link
		r.platform[id] = dl.Platform
	}
	return r, nil
}

// Link returns the device's current link as last observed.
func (r *Recorder) Link(id string) (telemetry.Link, bool) {
	if r == nil {
		return telemetry.Link{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.last[id]
	return l, ok && l.Attached()
}

// Observe reports every link an observer can see for one platform at
// instant at. A device of that platform that was attached and is not in
// links has detached. The first Observe for a platform after startup
// records its changes with source "startup": they happened while spyder
// was not watching, and their timestamps are only when it looked.
func (r *Recorder) Observe(source, platform string, at time.Time, links map[string]telemetry.Link) {
	r.mu.Lock()
	defer r.mu.Unlock()
	first := !r.looked[platform]
	if first {
		source = SourceStartup
	}
	stored := true
	for id, l := range links {
		stored = r.apply(source, platform, id, at, l) && stored
	}
	for id, was := range r.last {
		if _, still := links[id]; !still && r.platform[id] == platform && was.Attached() {
			stored = r.apply(source, platform, id, at, telemetry.Link{Transport: telemetry.TransportNone}) && stored
		}
	}
	// A first look whose events could not be stored is still the first
	// look next time, so its retry keeps the startup label.
	if first && stored {
		r.looked[platform] = true
	}
}

// ObserveOne reports one device's link: the iOS observer sees one
// device change at a time.
func (r *Recorder) ObserveOne(source, platform, id string, at time.Time, l telemetry.Link) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.apply(source, platform, id, at, l)
}

// Refine applies a USB speed and port reading to a device already known
// to be on USB. The minute sample is the only thing that sees a speed
// renegotiation, which carries no attach or detach event.
func (r *Recorder) Refine(id string, at time.Time, speed, port string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	was, ok := r.last[id]
	if !ok || !was.HasUSB() || (speed == "" && port == "") {
		return
	}
	now := was
	if speed != "" {
		now.USBSpeed = speed
	}
	if port != "" {
		now.USBPort = port
	}
	r.apply(SourceSample, r.platform[id], id, at, now)
}

// apply records the change from the last known link to now, if any, and
// reports whether the observation is now stored (or needed no storing).
func (r *Recorder) apply(source, platform, id string, at time.Time, now telemetry.Link) bool {
	was := r.last[id]
	if was.Transport == "" {
		was.Transport = telemetry.TransportNone
	}
	if now.Transport == "" {
		now.Transport = telemetry.TransportNone
	}
	if now.HasUSB() && was.HasUSB() {
		// A reading that could not be taken is unknown, not a change.
		if now.USBSpeed == "" {
			now.USBSpeed = was.USBSpeed
		}
		if now.USBPort == "" {
			now.USBPort = was.USBPort
		}
	}
	if !now.HasUSB() {
		now.USBSpeed, now.USBPort = "", ""
	}
	kind := Classify(was, now)
	if platform != "" {
		r.platform[id] = platform
	}
	if kind == "" {
		r.last[id] = now
		return true
	}
	alias := ""
	if r.names != nil {
		alias = r.names(id)
	}
	ev := telemetry.LinkEvent{TS: at, DeviceID: id, Kind: kind, Source: source, Before: was, After: now}
	if source == SourceStartup {
		ev.Detail = "found when spyder started; it was not watching before this"
	}
	if err := r.db.AddEvent(ev, alias, platform); err != nil {
		// The new link is not remembered, so the next observation still
		// differs from the last stored one and the event is retried.
		slog.Warn("linkhistory: store event failed; will retry on the next observation", "device", id, "kind", kind, "error", err)
		return false
	}
	r.last[id] = now
	slog.Info("device link changed", "device", id, "alias", alias, "kind", kind,
		"transport", now.Transport, "was", was.Transport, "auth", now.Auth,
		"usb_speed", now.USBSpeed, "usb_port", now.USBPort, "source", source)
	return true
}

// Classify names the most significant difference between two links, or
// "" when they are the same. One observation can change several things
// (a replug on another port changes transport, port and speed); the
// stored event carries both whole links, so nothing is lost.
func Classify(was, now telemetry.Link) string {
	switch {
	case !was.Attached() && !now.Attached():
		return ""
	case !was.Attached():
		return telemetry.KindConnected
	case !now.Attached():
		return telemetry.KindDisconnected
	case was.Transport != now.Transport:
		return telemetry.KindTransportChanged
	case was.USBPort != now.USBPort:
		return telemetry.KindPortChanged
	case was.Auth != now.Auth:
		return telemetry.KindAuthChanged
	case was.USBSpeed != now.USBSpeed:
		return telemetry.KindSpeedChanged
	}
	return ""
}

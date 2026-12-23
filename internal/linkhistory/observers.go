// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package linkhistory

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/goios"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/telemetry"
	"github.com/marcelocantos/spyder/internal/usbspeed"
)

const (
	// coalesce lets a burst of adb frames (a replug sends several) settle
	// into one census, so one physical event is one row.
	coalesce = 250 * time.Millisecond
	// iosReplay is how long after subscribing usbmuxd's replay of
	// already-attached devices is read as the first look, not live events.
	iosReplay = 2 * time.Second
	// iosResubscribe spaces reconnects to a usbmux stream that ended.
	iosResubscribe = time.Second
)

// AndroidArgs configures WatchAndroid.
type AndroidArgs struct {
	Recorder  *Recorder
	Inventory *inventory.Store
	// Trigger receives a token each time the adb server reports a change
	// (adbserver.Args.OnFrame feeds it). It is buffered by the caller.
	Trigger <-chan struct{}
	// USBCensus returns one IOUSB snapshot; nil uses ioreg.
	USBCensus func() ([]byte, error)
}

// WatchAndroid turns each adb change frame into an observation of every
// Android device's link, until ctx ends.
func WatchAndroid(ctx context.Context, args AndroidArgs) {
	census := args.USBCensus
	if census == nil {
		census = usbspeed.ReadCensus
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-args.Trigger:
		}
		at := time.Now()
		// Frames come in bursts; wait for the burst to end, but stamp
		// the event with when it began.
		select {
		case <-ctx.Done():
			return
		case <-time.After(coalesce):
		}
		for drained := false; !drained; {
			select {
			case <-args.Trigger:
			default:
				drained = true
			}
		}
		rows, err := adbserver.Census(ctx, "adb")
		if err != nil {
			slog.Warn("linkhistory: adb census failed", "error", err)
			continue
		}
		var usb map[string]usbspeed.CensusEntry
		if raw, err := census(); err == nil {
			usb = usbspeed.ParseCensusDetail(raw)
		}
		links := AndroidLinks(rows, func(t adbserver.Transport) string { return t.Serial(ctx, args.Inventory) }, usb)
		args.Recorder.Observe(SourceADB, "android", at, links)
	}
}

// AndroidLinks folds adb's transport rows into one link per device. A
// wireless row counts only when its identity verifies (serial); a
// device's authorisation is its USB row's state, or its wireless row's
// when it has no cable.
func AndroidLinks(rows []adbserver.Transport, serial func(adbserver.Transport) string, usb map[string]usbspeed.CensusEntry) map[string]telemetry.Link {
	type seen struct{ usb, wireless bool }
	var order []string
	present := map[string]*seen{}
	links := map[string]telemetry.Link{}
	for _, t := range rows {
		id := serial(t)
		if id == "" {
			continue
		}
		s := present[id]
		if s == nil {
			s = &seen{}
			present[id] = s
			order = append(order, id)
		}
		l := links[id]
		if t.Wireless() {
			s.wireless = true
			if l.Auth == "" {
				l.Auth = t.State
			}
		} else {
			s.usb = true
			l.Auth = t.State
		}
		links[id] = l
	}
	for _, id := range order {
		s, l := present[id], links[id]
		switch {
		case s.usb && s.wireless:
			l.Transport = telemetry.TransportBoth
		case s.usb:
			l.Transport = telemetry.TransportUSB
		default:
			l.Transport = telemetry.TransportWireless
		}
		if s.usb {
			if e, ok := usb[usbspeed.CanonicalID(id)]; ok {
				if label, ok := usbspeed.Label(e.Speed); ok {
					l.USBSpeed = label
				}
				l.USBPort = e.Port
			}
		}
		links[id] = l
	}
	return links
}

// IOSArgs configures WatchIOS.
type IOSArgs struct {
	Recorder *Recorder
	// USBCensus returns one IOUSB snapshot; nil uses ioreg.
	USBCensus func() ([]byte, error)
	// NewSource opens the usbmuxd event stream; nil uses the real one.
	NewSource func() (goios.EventSource, error)
	// Replay is how long usbmuxd's replay of what is already attached
	// lasts; zero uses iosReplay.
	Replay time.Duration
}

// WatchIOS follows usbmuxd's attach and detach stream until ctx ends,
// resubscribing if it drops. Attachments seen in the first moments are
// usbmuxd's replay of what was already plugged in, recorded as one first
// look; everything after is live.
func WatchIOS(ctx context.Context, args IOSArgs) {
	for ctx.Err() == nil {
		if err := watchIOSOnce(ctx, args); err != nil && ctx.Err() == nil {
			slog.Warn("linkhistory: usbmux stream unavailable", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(iosResubscribe):
		}
	}
}

type iosAttachment struct {
	udid, conn string
	location   int
}

// iosObservation is one change the stream loop saw, queued for the
// worker that reads ioreg and writes the database. all is the first
// look (every link in links); otherwise it is one device, udid.
type iosObservation struct {
	at    time.Time
	all   bool
	udid  string
	links map[string]telemetry.Link
}

// iosQueue hands observations from the stream loop to its worker. The
// loop never waits on the worker: ioreg takes a while and the database
// can be busy, and usbmuxd's stream must be read meanwhile. Order is
// kept; a stall grows the queue, which holds a few words per event.
type iosQueue struct {
	mu     sync.Mutex
	items  []iosObservation
	closed bool
	wake   chan struct{}
}

func newIOSQueue() *iosQueue { return &iosQueue{wake: make(chan struct{}, 1)} }

func (q *iosQueue) push(o iosObservation) {
	q.mu.Lock()
	q.items = append(q.items, o)
	q.mu.Unlock()
	q.signal()
}

func (q *iosQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

func (q *iosQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// take returns everything queued, and whether the queue is finished
// (closed and empty).
func (q *iosQueue) take() (items []iosObservation, finished bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	items, q.items = q.items, nil
	return items, q.closed && len(items) == 0
}

// iosWorker records queued observations, one census per batch. It ends
// when the queue is closed and drained, or ctx ends.
func iosWorker(ctx context.Context, q *iosQueue, args IOSArgs, census func() ([]byte, error)) {
	for {
		items, finished := q.take()
		if finished {
			return
		}
		if len(items) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-q.wake:
			}
			continue
		}
		var usb map[string]usbspeed.CensusEntry
		for _, o := range items {
			if observationHasUSB(o) {
				usb = usbCensus(census)
				break
			}
		}
		for _, o := range items {
			if o.all {
				args.Recorder.Observe(SourceUSBMux, "ios", o.at, withCensus(o.links, usb))
				continue
			}
			l := o.links[o.udid]
			if l.Transport == "" {
				l = telemetry.Link{Transport: telemetry.TransportNone}
			}
			args.Recorder.ObserveOne(SourceUSBMux, "ios", o.udid, o.at, withCensus(map[string]telemetry.Link{o.udid: l}, usb)[o.udid])
		}
	}
}

func observationHasUSB(o iosObservation) bool {
	for _, l := range o.links {
		if l.HasUSB() {
			return true
		}
	}
	return false
}

func watchIOSOnce(ctx context.Context, args IOSArgs) error {
	open := args.NewSource
	if open == nil {
		open = goios.NewUsbmuxEventSource
	}
	src, err := open()
	if err != nil {
		return err
	}
	defer src.Close()
	stop := context.AfterFunc(ctx, func() { _ = src.Close() })
	defer stop()

	census := args.USBCensus
	if census == nil {
		census = usbspeed.ReadCensus
	}
	replayFor := args.Replay
	if replayFor <= 0 {
		replayFor = iosReplay
	}
	events := make(chan goios.DeviceEvent, 64)
	errs := make(chan error, 1)
	go func() {
		for {
			ev, err := src.Next()
			if err != nil {
				errs <- err
				return
			}
			select {
			case events <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()

	q := newIOSQueue()
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		iosWorker(ctx, q, args, census)
	}()
	// Whatever ends this stream, what it saw is still recorded.
	defer func() {
		q.close()
		<-workerDone
	}()

	byID := map[int]iosAttachment{}
	replay := time.NewTimer(replayFor)
	defer replay.Stop()
	replaying := true
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errs:
			return err
		case <-replay.C:
			replaying = false
			q.push(iosObservation{at: time.Now(), all: true, links: iosLinks(byID, nil)})
		case ev := <-events:
			at := time.Now()
			var udid string
			if ev.Attached {
				if ev.UDID == "" {
					continue
				}
				udid = ev.UDID
				byID[ev.DeviceID] = iosAttachment{udid: ev.UDID, conn: ev.ConnectionType, location: ev.LocationID}
			} else {
				prev, ok := byID[ev.DeviceID]
				if !ok {
					continue
				}
				udid = prev.udid
				delete(byID, ev.DeviceID)
			}
			if replaying {
				continue
			}
			q.push(iosObservation{at: at, udid: udid, links: iosLinks(byID, nil)})
		}
	}
}

func usbCensus(read func() ([]byte, error)) map[string]usbspeed.CensusEntry {
	raw, err := read()
	if err != nil {
		return nil
	}
	return usbspeed.ParseCensusDetail(raw)
}

// iosLinks folds usbmux attachments into one link per UDID. usbmuxd
// reports a USB attachment's location, so the port needs no ioreg; the
// speed does.
// A nil usb map leaves speeds unread.
func iosLinks(byID map[int]iosAttachment, usb map[string]usbspeed.CensusEntry) map[string]telemetry.Link {
	type seen struct {
		usb, wireless bool
		location      int
	}
	present := map[string]*seen{}
	for _, a := range byID {
		s := present[a.udid]
		if s == nil {
			s = &seen{}
			present[a.udid] = s
		}
		if a.conn == "Network" {
			s.wireless = true
		} else {
			s.usb = true
			s.location = a.location
		}
	}
	links := make(map[string]telemetry.Link, len(present))
	for udid, s := range present {
		var l telemetry.Link
		switch {
		case s.usb && s.wireless:
			l.Transport = telemetry.TransportBoth
		case s.usb:
			l.Transport = telemetry.TransportUSB
		default:
			l.Transport = telemetry.TransportWireless
		}
		if s.usb {
			if s.location != 0 {
				l.USBPort = usbspeed.PortPath(uint32(s.location))
			}
			if e, ok := usb[usbspeed.CanonicalID(udid)]; ok {
				if label, ok := usbspeed.Label(e.Speed); ok {
					l.USBSpeed = label
				}
				if l.USBPort == "" {
					l.USBPort = e.Port
				}
			}
		}
		links[udid] = l
	}
	return links
}

// withCensus fills in the USB speed (and a missing port) of each USB link
// from an ioreg snapshot, returning a new map.
func withCensus(links map[string]telemetry.Link, usb map[string]usbspeed.CensusEntry) map[string]telemetry.Link {
	out := make(map[string]telemetry.Link, len(links))
	for udid, l := range links {
		if l.HasUSB() {
			if e, ok := usb[usbspeed.CanonicalID(udid)]; ok {
				if label, ok := usbspeed.Label(e.Speed); ok {
					l.USBSpeed = label
				}
				if l.USBPort == "" {
					l.USBPort = e.Port
				}
			}
		}
		out[udid] = l
	}
	return out
}

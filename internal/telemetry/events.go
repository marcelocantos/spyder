// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Transport values: how a device is attached to the Mac.
const (
	TransportUSB      = "usb"
	TransportWireless = "wireless"
	TransportBoth     = "both"
	TransportNone     = "none"
)

// Link event kinds.
const (
	KindConnected        = "connected"         // no transport before, one now
	KindDisconnected     = "disconnected"      // a transport before, none now
	KindTransportChanged = "transport_changed" // usb, wireless or both changed
	KindPortChanged      = "port_changed"      // the host USB port changed (a hub or socket move)
	KindAuthChanged      = "auth_changed"      // adb state: device, unauthorized, offline
	KindSpeedChanged     = "speed_changed"     // negotiated USB speed changed
)

// Link is one device's attachment to the Mac at an instant.
type Link struct {
	Transport string `json:"transport"`           // usb | wireless | both | none
	Auth      string `json:"auth,omitempty"`      // adb state; empty for iOS
	USBSpeed  string `json:"usb_speed,omitempty"` // e.g. "5 Gb/s"
	USBPort   string `json:"usb_port,omitempty"`  // e.g. "14:2.1"
}

// Attached reports whether the device has any transport.
func (l Link) Attached() bool { return l.Transport != "" && l.Transport != TransportNone }

// HasUSB reports whether the link includes a USB cable.
func (l Link) HasUSB() bool { return l.Transport == TransportUSB || l.Transport == TransportBoth }

// LinkEvent is one change in a device's link, with the state on both
// sides of it.
type LinkEvent struct {
	ID       int64     `json:"id"`
	TS       time.Time `json:"ts"`
	DeviceID string    `json:"device_id"`
	Alias    string    `json:"alias,omitempty"`
	Platform string    `json:"platform,omitempty"`
	Kind     string    `json:"kind"`
	// Source is the observer that saw it: adb (track-devices), usbmux,
	// sample (the minute backstop) or startup (state found when the
	// daemon started, so the change happened while it was not watching).
	Source string `json:"source"`
	Before Link   `json:"before"`
	After  Link   `json:"after"`
	Detail string `json:"detail,omitempty"`
}

// AddEvent stores one event. TS defaults to now.
func (d *DB) AddEvent(e LinkEvent, alias, platform string) error {
	if e.DeviceID == "" || e.Kind == "" {
		return fmt.Errorf("telemetry: event needs device_id and kind")
	}
	if e.TS.IsZero() {
		e.TS = time.Now()
	}
	ts := e.TS.UTC().Unix()
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := Touch(tx, e.DeviceID, platform, alias, ts); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO link_events
		(device_id, ts, kind, source, transport, auth, usb_speed, usb_port,
		 prev_transport, prev_auth, prev_usb_speed, prev_usb_port, detail)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.DeviceID, ts, e.Kind, e.Source,
		transportOrNone(e.After.Transport), e.After.Auth, e.After.USBSpeed, e.After.USBPort,
		transportOrNone(e.Before.Transport), e.Before.Auth, e.Before.USBSpeed, e.Before.USBPort,
		e.Detail); err != nil {
		return err
	}
	return tx.Commit()
}

func transportOrNone(transport string) string {
	if transport == "" {
		return TransportNone
	}
	return transport
}

// DeviceLink is a device's platform and last recorded link.
type DeviceLink struct {
	Platform string
	Link     Link
}

// LastLinks returns the link state after each device's latest event: what
// the history believes is true now. A recorder seeds itself from this so a
// restart does not invent connects for devices that never moved.
func (d *DB) LastLinks() (map[string]DeviceLink, error) {
	rows, err := d.db.Query(`SELECT e.device_id, d.platform, e.transport, e.auth, e.usb_speed, e.usb_port
		FROM link_events e JOIN devices d USING (device_id)
		WHERE e.id = (SELECT MAX(id) FROM link_events WHERE device_id = e.device_id)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]DeviceLink{}
	for rows.Next() {
		var id string
		var dl DeviceLink
		if err := rows.Scan(&id, &dl.Platform, &dl.Link.Transport, &dl.Link.Auth, &dl.Link.USBSpeed, &dl.Link.USBPort); err != nil {
			return nil, err
		}
		out[id] = dl
	}
	return out, rows.Err()
}

// EventQuery selects events. Zero Since/Until leave that side open.
// DeviceIDs, when set, limits the result to those devices.
type EventQuery struct {
	Since, Until time.Time
	DeviceIDs    []string
	Limit        int // 0 means no limit
}

// Events returns events oldest first.
func (d *DB) Events(q EventQuery) ([]LinkEvent, error) {
	var conds []string
	var args []any
	if !q.Since.IsZero() {
		conds = append(conds, "e.ts >= ?")
		args = append(args, q.Since.UTC().Unix())
	}
	if !q.Until.IsZero() {
		conds = append(conds, "e.ts < ?")
		args = append(args, UnixCeil(q.Until))
	}
	if len(q.DeviceIDs) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(q.DeviceIDs)), ",")
		conds = append(conds, "e.device_id IN ("+marks+")")
		for _, id := range q.DeviceIDs {
			args = append(args, id)
		}
	}
	query := `SELECT e.id, e.ts, e.device_id, d.alias, d.platform, e.kind, e.source,
		e.prev_transport, e.prev_auth, e.prev_usb_speed, e.prev_usb_port,
		e.transport, e.auth, e.usb_speed, e.usb_port, e.detail
		FROM link_events e JOIN devices d USING (device_id)`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY e.ts, e.id"
	if q.Limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", q.Limit)
	}
	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LinkEvent{}
	for rows.Next() {
		var e LinkEvent
		var ts int64
		if err := rows.Scan(&e.ID, &ts, &e.DeviceID, &e.Alias, &e.Platform, &e.Kind, &e.Source,
			&e.Before.Transport, &e.Before.Auth, &e.Before.USBSpeed, &e.Before.USBPort,
			&e.After.Transport, &e.After.Auth, &e.After.USBSpeed, &e.After.USBPort, &e.Detail); err != nil {
			return nil, err
		}
		e.TS = time.Unix(ts, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// Flap thresholds: a device whose USB link drops FlapDrops times inside
// FlapWindow is flaky. Three drops in ten minutes is the pattern the
// owner saw on the S24 (2026-12-23, three USB/Wi-Fi flips in two minutes).
const (
	FlapDrops  = 3
	FlapWindow = 10 * time.Minute
)

// Flap summarises one device's link stability over a window.
type Flap struct {
	DeviceID string `json:"device_id"`
	Alias    string `json:"alias,omitempty"`
	Platform string `json:"platform,omitempty"`
	// Connects and Disconnects count the device appearing and vanishing
	// entirely. USBDrops counts the USB cable leaving the link (to Wi-Fi
	// only or to nothing); USBReturns counts it coming back.
	Connects         int `json:"connects"`
	Disconnects      int `json:"disconnects"`
	USBDrops         int `json:"usb_drops"`
	USBReturns       int `json:"usb_returns"`
	TransportChanges int `json:"transport_changes"`
	PortChanges      int `json:"port_changes"`
	AuthChanges      int `json:"auth_changes"`
	SpeedChanges     int `json:"speed_changes"`
	// WorstBurst is the most USB drops inside any FlapWindow, and when
	// that window began.
	WorstBurst   int       `json:"worst_burst"`
	WorstBurstAt time.Time `json:"worst_burst_at,omitzero"`
	// Flaky is WorstBurst >= FlapDrops.
	Flaky      bool      `json:"flaky"`
	FirstEvent time.Time `json:"first_event,omitzero"`
	LastEvent  time.Time `json:"last_event,omitzero"`
}

// Flaps summarises events per device, most USB drops first.
func Flaps(events []LinkEvent) []Flap {
	byDev := map[string]*Flap{}
	drops := map[string][]time.Time{}
	var order []string
	for _, e := range events {
		f := byDev[e.DeviceID]
		if f == nil {
			f = &Flap{DeviceID: e.DeviceID, FirstEvent: e.TS}
			byDev[e.DeviceID] = f
			order = append(order, e.DeviceID)
		}
		if e.Alias != "" {
			f.Alias = e.Alias
		}
		if e.Platform != "" {
			f.Platform = e.Platform
		}
		f.LastEvent = e.TS
		switch e.Kind {
		case KindConnected:
			f.Connects++
		case KindDisconnected:
			f.Disconnects++
		case KindTransportChanged:
			f.TransportChanges++
		case KindPortChanged:
			f.PortChanges++
		case KindAuthChanged:
			f.AuthChanges++
		case KindSpeedChanged:
			f.SpeedChanges++
		}
		switch {
		case e.Before.HasUSB() && !e.After.HasUSB():
			f.USBDrops++
			drops[e.DeviceID] = append(drops[e.DeviceID], e.TS)
		case !e.Before.HasUSB() && e.After.HasUSB():
			f.USBReturns++
		}
	}
	out := make([]Flap, 0, len(order))
	for _, id := range order {
		f := byDev[id]
		ts := drops[id]
		for i := range ts {
			n := 1
			for j := i + 1; j < len(ts) && ts[j].Sub(ts[i]) <= FlapWindow; j++ {
				n++
			}
			if n > f.WorstBurst {
				f.WorstBurst, f.WorstBurstAt = n, ts[i]
			}
		}
		f.Flaky = f.WorstBurst >= FlapDrops
		out = append(out, *f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].USBDrops != out[j].USBDrops {
			return out[i].USBDrops > out[j].USBDrops
		}
		return out[i].Disconnects > out[j].Disconnects
	})
	return out
}

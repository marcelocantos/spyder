// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"log/slog"
	"strings"

	"github.com/marcelocantos/spyder/internal/battery"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/simlease"
)

// The idle sweep's view of which launch-registry devices still exist
// and which are reachable (23 Dec audit).
//
// A deleted simulator never comes back, so its entries are forgotten.
// A physical device or an emulator that is merely unplugged or shut
// down does come back, so its entries are kept and the stop waits for
// it to reappear.

// listKnownSimulators lists every simulator simctl knows, booted or
// shut down. Tests replace it.
var listKnownSimulators = func(ctx context.Context) ([]simlease.Sim, error) {
	return simlease.XcrunSimctl{}.List(ctx)
}

// simulatorShaped reports whether id has the UUID form simulators use.
// Physical iPhones and iPads are keyed by their hardware UDID
// (8-16 hex), and a devicectl CoreDevice identifier is a version-5
// UUID, while simulator UDIDs are version-4 UUIDs. Requiring version 4
// keeps a physical device that is addressed by its CoreDevice
// identifier from ever being mistaken for a deleted simulator.
func simulatorShaped(id string) bool {
	return simUUID.MatchString(id) && id[14] == '4'
}

// idleTarget is what the sweep decided about one idle device.
type idleTarget int

const (
	idleStop idleTarget = iota
	idleSkip
	idleGone
)

// idleSweepView caches one sweep's device censuses.
type idleSweepView struct {
	h       *Handler
	samples []battery.Sample

	simsDone bool
	sims     map[string]bool // upper-case UDIDs; nil when simctl failed

	presentDone bool
	present     map[string]bool // upper-case ids connected now
	listFailed  bool
}

func (v *idleSweepView) knownSims() map[string]bool {
	if !v.simsDone {
		v.simsDone = true
		ctx, cancel := context.WithTimeout(context.Background(), connectedListTimeout)
		defer cancel()
		sims, err := listKnownSimulators(ctx)
		if err != nil {
			slog.Warn("power: idle sweep: simulator list failed", "error", err)
			return nil
		}
		v.sims = map[string]bool{}
		for _, s := range sims {
			v.sims[strings.ToUpper(s.UDID)] = true
		}
	}
	return v.sims
}

// connectedNow reports whether id is connected, from this minute's
// battery samples or from the iOS, Android and booted-simulator lists.
func (v *idleSweepView) connectedNow(id string) bool {
	for _, s := range v.samples {
		if strings.EqualFold(s.DeviceID, id) {
			return true
		}
	}
	if !v.presentDone {
		v.presentDone = true
		v.present = map[string]bool{}
		add := func(infos []device.Info, err error) {
			if err != nil {
				v.listFailed = true
			}
			for _, d := range infos {
				v.present[strings.ToUpper(d.UUID)] = true
			}
		}
		if v.h.ios != nil {
			add(v.h.ios.List())
		}
		if v.h.android != nil {
			if an, ok := v.h.android.(*device.AndroidAdapter); ok {
				// Don't wake phones over Wi-Fi just to read their model.
				add(an.ListUnread(func(string) bool { return true }))
			} else {
				add(v.h.android.List())
			}
		}
		if v.h.sim != nil {
			add(v.h.sim.List())
		}
	}
	return v.present[strings.ToUpper(id)]
}

// inventoriedMobile reports whether the inventory knows id as an iOS
// or Android device, which a simulator never is.
func (h *Handler) inventoriedMobile(id string) bool {
	if h.inventory == nil {
		return false
	}
	e, ok := h.inventory.Lookup(id)
	return ok && (e.Platform == "ios" || e.Platform == "android")
}

// classify decides what the idle sweep does with one idle device.
func (v *idleSweepView) classify(id string) idleTarget {
	if desktopTarget(id) {
		return idleGone
	}
	if simulatorShaped(id) && !v.h.inventoriedMobile(id) {
		if sims := v.knownSims(); sims != nil {
			if sims[strings.ToUpper(id)] {
				// A simulator that exists. Shut down, it cannot be
				// reached, so wait until it is booted again.
				if v.connectedNow(id) {
					return idleStop
				}
				return idleSkip
			}
			if v.connectedNow(id) {
				// Not a simulator simctl lists, but connected.
				return idleStop
			}
			if v.listFailed {
				return idleSkip
			}
			return idleGone
		}
	}
	if v.connectedNow(id) {
		return idleStop
	}
	return idleSkip
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
)

// Never disturb a person at a device (🎯T315). Spyder stops apps (idle
// sweep, lease release) and replaces them (installs), and on a phone
// someone carries every day that can kill the app they are using. These
// checks say when a person is there.

const (
	// idleInstallAfter is how long the screen may stay on and unlocked
	// with no input before an install treats the owner as away.
	idleInstallAfter = 2 * time.Minute
	// activityTimeout bounds one look at a device.
	activityTimeout = 20 * time.Second
	// personalDaily is the inventory availability of a device its owner
	// carries and uses, as opposed to a lab fixture.
	personalDaily = "personal-daily"
	// spyderOwnerPrefix marks the reservations spyder itself takes (pending
	// actions and standing orders); any other owner is a person or an agent.
	spyderOwnerPrefix = "pending:"
)

func (h *Handler) isPersonalDaily(ref string) bool {
	if h.inventory == nil {
		return false
	}
	e, ok := h.inventory.Lookup(ref)
	return ok && e.Attrs["availability"] == personalDaily
}

// activityOf looks at the device through its adapter.
func (h *Handler) activityOf(ctx context.Context, adapter device.Adapter, id string) (device.Activity, error) {
	p, ok := adapter.(device.ActivityProber)
	if !ok {
		return device.Activity{}, fmt.Errorf("cannot tell whether %s is in use on this platform", id)
	}
	ctx, cancel := context.WithTimeout(ctx, activityTimeout)
	defer cancel()
	return p.Activity(ctx, id)
}

// appInUse says why stopping bundle would cut into someone's use of the
// device, or "" when it would not. An app is in use when it is the app in
// front, or when the device is a personal daily device with its screen on
// and unlocked. When it cannot tell on a personal device it assumes use.
func (h *Handler) appInUse(ctx context.Context, adapter device.Adapter, id, bundle string) string {
	act, err := h.activityOf(ctx, adapter, id)
	personal := h.isPersonalDaily(id)
	switch {
	case err != nil && personal:
		return "cannot tell whether the owner is using this personal device: " + err.Error()
	case err != nil:
		return ""
	case act.ForegroundKnown && act.Foreground == bundle:
		return bundle + " is the foreground app"
	case personal && act.InUse():
		return "this is a personal device and its screen is on and unlocked"
	}
	return ""
}

// installBlocker says what an install on the device must wait for, or ""
// when it may go ahead (when: idle). It waits for everything to hold:
//   - nobody but spyder holds a lease on the device;
//   - the owner is away: the screen is off or locked, or it is on with no
//     input for idleInstallAfter;
//   - the app being replaced is not in front of someone (the screen is on
//     and unlocked and the app is the foreground app).
//
// While the screen is off or locked nobody is in the app, even if it is
// still the last app in front.
func (h *Handler) installBlocker(ctx context.Context, alias, platform, id string, bundles []string) (string, error) {
	if h.reservations != nil {
		for _, r := range h.reservations.List() {
			if h.deviceIDForRef(r.Device) == id && !strings.HasPrefix(r.Owner, spyderOwnerPrefix) {
				return "leased by " + r.Owner, nil
			}
		}
	}
	h.mu.Lock()
	adapter, _, resolved, err := h.resolveAdapter(alias)
	h.mu.Unlock()
	if err != nil {
		return "", err
	}
	act, err := h.activityOf(ctx, adapter, resolved)
	if err != nil {
		return "", err
	}
	if !act.InUse() {
		return "", nil
	}
	if act.ForegroundKnown {
		for _, b := range bundles {
			if act.Foreground == b {
				return b + " is open on the screen", nil
			}
		}
	}
	if act.InputIdleKnown && act.InputIdle >= idleInstallAfter {
		return "", nil
	}
	if act.InputIdleKnown {
		return fmt.Sprintf("the screen is on and unlocked (last touch %s ago; waiting for %s)", act.InputIdle.Round(time.Second), idleInstallAfter), nil
	}
	return "the screen is on and unlocked", nil
}

// launchBlocker says why an install should not open the app afterwards,
// or "". Opening an app takes the screen from whoever is using it, and
// does nothing useful while the device is locked, so it happens only when
// the screen is on, unlocked and not showing another app. On a platform
// that cannot say what is in front (iOS) it never opens one.
//
// A relaunch is the app coming back after an install replaced it in front
// of someone: it needs the screen on and unlocked and no other app known
// to be in front, but not the foreground knowledge iOS lacks.
func (h *Handler) launchBlocker(ctx context.Context, alias, bundle string, relaunch bool) string {
	h.mu.Lock()
	adapter, _, resolved, err := h.resolveAdapter(alias)
	h.mu.Unlock()
	if err != nil {
		return err.Error()
	}
	act, err := h.activityOf(ctx, adapter, resolved)
	switch {
	case err != nil:
		return "cannot tell what is on the screen: " + err.Error()
	case !act.InUse():
		return "the device is locked or its screen is off; open the app when you pick it up"
	case !act.ForegroundKnown && !relaunch:
		return "cannot tell what is on the screen"
	case act.Foreground != "" && act.Foreground != bundle:
		return "the owner is in " + act.Foreground
	}
	return ""
}

// wasInFront says whether the app is, as far as the device says, in front
// of someone right now: the screen is on and unlocked and the app is the
// foreground app. Where the platform cannot name the foreground app (iOS)
// an unlocked device counts as having it in front, since a relaunch there
// costs a restart the owner has accepted and a missed one strands them on
// the home screen.
func (h *Handler) wasInFront(ctx context.Context, alias, bundle string) bool {
	h.mu.Lock()
	adapter, _, resolved, err := h.resolveAdapter(alias)
	h.mu.Unlock()
	if err != nil {
		return false
	}
	act, err := h.activityOf(ctx, adapter, resolved)
	switch {
	case err != nil, !act.InUse():
		return false
	case act.ForegroundKnown:
		return act.Foreground == bundle
	}
	return true
}

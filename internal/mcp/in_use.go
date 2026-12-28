// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"slices"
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
	// spyderOwnerPrefix marks the reservations spyder itself takes (pending
	// actions and standing orders); any other owner is a person or an agent.
	spyderOwnerPrefix = "pending:"
)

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
// front, when the screen is on and unlocked and the device could not say
// what is in front, or when the device is a personal daily device with
// its screen on and unlocked. When it cannot tell on a personal device it
// assumes use.
func (h *Handler) appInUse(ctx context.Context, adapter device.Adapter, id, bundle string) string {
	personal := h.isPersonal(id)
	// Desktop and simulator adapters have no activity signal. Preserve
	// their lease/idle policy. A failed mobile probe still fails closed.
	if _, ok := adapter.(device.ActivityProber); !ok && !personal {
		switch adapter.(type) {
		case *device.SimulatorAdapter, *device.DesktopAdapter:
			return ""
		}
	}
	act, err := h.activityOf(ctx, adapter, id)
	switch {
	case err != nil && personal:
		return "cannot tell whether the owner is using this personal device: " + err.Error()
	case err != nil:
		return "cannot establish that the app is in the background: " + err.Error()
	case act.InFront(bundle):
		return bundle + " is the foreground app"
	case act.InUse() && !act.ForegroundKnown:
		return "the screen is on and unlocked and the device did not say what is in front"
	case personal && act.InUse():
		return "this is a personal device and its screen is on and unlocked"
	case act.InUse() && !act.InputIdleKnown:
		return "the screen is on and unlocked and the device did not say when it was last touched"
	case act.InUse() && act.InputIdle < idleInstallAfter:
		return fmt.Sprintf("the screen is on and it was touched in the last %s", idleInstallAfter)
	}
	return ""
}

// appSounding says why stopping bundle could cut off a recording or
// playback, or "". A locked screen says nothing about either. A silent
// app is free to stop. Where spyder cannot tell it assumes use, except
// on an iOS lab device, whose platform can rarely say and which is
// never stopped unless it is locked.
func (h *Handler) appSounding(ctx context.Context, adapter device.Adapter, platform, id, bundle string) string {
	p, ok := adapter.(device.AudioProber)
	if !ok {
		return ""
	}
	strict := platform == "android" || h.isPersonal(id)
	ctx, cancel := context.WithTimeout(ctx, activityTimeout)
	defer cancel()
	uses, err := p.AudioInUse(ctx, id, []string{bundle})
	switch {
	case err != nil:
		return "cannot tell whether it is recording or playing: " + err.Error()
	case len(uses) != 1:
		return "cannot tell whether it is recording or playing"
	case uses[0].Busy():
		return bundle + " is " + uses[0].Kind
	case strict && uses[0].Kind != device.AudioSilent:
		return "cannot tell whether it is recording or playing: " + uses[0].Detail
	}
	return ""
}

// audioBlocker says why replacing an owner app now could cut off the
// owner, or "": one of them is recording or playing, or spyder cannot
// tell. The owner's apps are the order's own (bundles) and every app a
// standing order keeps on that device. Replacing one mid-dictation or
// mid-reply cuts the owner off, and they may be doing that with the
// screen off (an install killed a dictation on the Fold, 2026-12-13).
//
// Unknown means wait, never install: a probe that fails, an app whose
// state cannot be read, and a platform that cannot say all hold the
// install until a later check can tell. A locked screen is no evidence
// about background audio. The iOS adapter can establish silence per app
// from a verified absence of its process (🎯T327).
//
// Callers ask it last, after every other check, so that nothing slow
// comes between it and the change it permits.
func (h *Handler) audioBlocker(ctx context.Context, t deviceTarget, bundles []string) string {
	adapter, err := h.adapterFor(t)
	if err != nil {
		return "cannot tell whether an owner app is recording or playing: " + err.Error()
	}
	var owner []string
	add := func(b string) {
		if b != "" && !slices.Contains(owner, b) {
			owner = append(owner, b)
		}
	}
	for _, b := range bundles {
		add(b)
	}
	if h.standing != nil {
		for _, o := range h.standing.List() {
			for _, d := range o.Devices {
				if d.ID == t.ID {
					add(o.BundleID)
				}
			}
		}
	}
	if len(owner) == 0 {
		return ""
	}
	var uses []device.AudioUse
	if p, ok := adapter.(device.AudioProber); ok {
		pctx, cancel := context.WithTimeout(ctx, activityTimeout)
		uses, err = p.AudioInUse(pctx, t.ID, owner)
		cancel()
		if err != nil {
			return "cannot tell whether an owner app is recording or playing: " + err.Error()
		}
		if len(uses) != len(owner) {
			return "cannot tell whether an owner app is recording or playing: incomplete audio results"
		}
	} else {
		for _, b := range owner {
			uses = append(uses, device.AudioUse{Package: b, Kind: device.AudioUnknown, Detail: "this platform cannot say"})
		}
	}
	var unknown []string
	for i, u := range uses {
		switch {
		case u.Package != owner[i]:
			return "cannot tell whether " + owner[i] + " is recording or playing: mismatched audio result"
		case u.Kind == device.AudioUpdating:
			// Not audio: the app's own updater is replacing it, and the
			// build it installs will be on the device in moments (🎯T1541).
			return u.Package + " is installing an update of itself: " + u.Detail + "; replacing it again would restart it twice"
		case u.Busy():
			return u.Package + " is " + u.Kind + " audio: " + u.Detail + "; the owner may be talking or listening"
		case u.Kind != device.AudioSilent:
			unknown = append(unknown, u.Package+": "+u.Detail)
		}
	}
	if len(unknown) == 0 {
		return ""
	}
	return "cannot tell whether an owner app is recording or playing (" + strings.Join(unknown, "; ") + ")"
}

// deviceTarget is the hardware an action is pinned to: the platform and
// the id its adapter takes. Alias is how people name it and is used only
// in messages; nothing is ever resolved from it once a target exists.
type deviceTarget struct {
	Alias, Platform, ID string
}

// adapterFor returns the adapter of a pinned target without consulting
// the inventory, so an inventory edit cannot redirect the target.
func (h *Handler) adapterFor(t deviceTarget) (device.Adapter, error) {
	var a device.Adapter
	switch t.Platform {
	case "ios":
		a = h.ios
	case "android":
		a = h.android
	default:
		return nil, fmt.Errorf("unsupported platform %q", t.Platform)
	}
	if a == nil || t.ID == "" {
		return nil, fmt.Errorf("no %s adapter for %s", t.Platform, t.Alias)
	}
	return a, nil
}

// installBlocker says what an install on the device must wait for, or ""
// when it may go ahead (when: idle). It waits for everything to hold:
//   - nobody but spyder holds a lease on the device;
//   - the owner is away: the screen is off or locked, or it is on, the
//     device says what is in front, that is not the app being replaced,
//     and there has been no input for idleInstallAfter.
//
// While the screen is off or locked nobody is in the app, even if it is
// still the last app in front. A screen that is on and unlocked needs
// positive evidence: when the device cannot say what is in front or when
// it was last touched, someone may be reading the app, so the install
// waits.
//
// Whether an owner app is recording or playing (audioBlocker) is asked
// last, once everything else says the install may go ahead.
func (h *Handler) installBlocker(ctx context.Context, t deviceTarget, bundles []string) (string, error) {
	why, err := h.presenceBlocker(ctx, t, bundles)
	if why != "" || err != nil {
		return why, err
	}
	return h.audioBlocker(ctx, t, bundles), nil
}

// presenceBlocker is installBlocker without the audio check: the lease,
// and the owner at the screen.
func (h *Handler) presenceBlocker(ctx context.Context, t deviceTarget, bundles []string) (string, error) {
	if h.reservations != nil {
		for _, r := range h.reservations.List() {
			if h.deviceIDForRef(r.Device) == t.ID && !strings.HasPrefix(r.Owner, spyderOwnerPrefix) {
				return "leased by " + r.Owner, nil
			}
		}
	}
	adapter, err := h.adapterFor(t)
	if err != nil {
		return "", err
	}
	act, err := h.activityOf(ctx, adapter, t.ID)
	if err != nil {
		return "", err
	}
	if !act.InUse() {
		return "", nil
	}
	if !act.ForegroundKnown {
		return "the screen is on and unlocked and the device does not say what is in front", nil
	}
	for _, b := range bundles {
		if act.InFront(b) {
			return b + " is open on the screen", nil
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
// does nothing useful while the device is locked, so it needs positive
// evidence: the screen is on and unlocked and the device says the
// launcher, or the app itself, is in front. Any other app (a system app
// such as Settings included) is someone's, and "the device did not say"
// is not permission.
//
// A relaunch is the app coming back after an install replaced it in front
// of someone. On a platform that can never say what is in front (iOS) it
// needs only the screen on and unlocked; where the platform can say, the
// same positive evidence applies.
func (h *Handler) launchBlocker(ctx context.Context, t deviceTarget, bundle string, relaunch bool) string {
	adapter, err := h.adapterFor(t)
	if err != nil {
		return err.Error()
	}
	act, err := h.activityOf(ctx, adapter, t.ID)
	return launchObservation(act, err, bundle, relaunch)
}
func launchObservation(act device.Activity, err error, bundle string, relaunch bool) string {
	switch {
	case err != nil:
		return "cannot tell what is on the screen: " + err.Error()
	case !act.InUse():
		return "the device is locked or its screen is off; open the app when you pick it up"
	case act.AtHome(), act.InFront(bundle):
		return ""
	case act.ForegroundKnown:
		return "the owner is in " + act.Foreground
	case relaunch && !act.ForegroundSupported:
		return ""
	case act.Transient:
		return launchTransient
	}
	return launchUnknown
}

// launchTransient is launchBlocker's answer when a system surface (the
// shade, an install notice) has the focus over whatever app is beneath.
const launchTransient = "a system notice or the notification shade is in front"

// launchUnknown is launchBlocker's answer when the device did not say
// what is in front.
const launchUnknown = "cannot tell what is on the screen"

// relaunchSettle bounds how long a relaunch waits for the device to say
// what is in front after the app there was replaced: for a moment after
// an install kills the foreground app, Android has no resumed activity
// to report.
const (
	relaunchSettle = 5 * time.Second
	relaunchPoll   = 300 * time.Millisecond
)

// relaunchBlocker is launchBlocker for an app that was in front when it
// was replaced. It asks again for a short while when the device does not
// yet say what is in front, or shows only a system surface over it (the
// install's own notice, the shade). If the system surface is still all
// it shows at the end, the owner is taken to be where they were, in the
// app that was replaced: an install notice over an app is not the owner
// going somewhere else (the Fold, 2026-12-13, where "the owner is in
// com.android.systemui" stopped a relaunch while they never left the
// app). A probe that says nothing at all is still no permission.
//
// "Where they were" needs evidence too: nobody has touched the screen
// since the app was replaced (replaced). An install's own notice appears
// by itself; the owner pulling the shade down is a touch, and then the
// shade is where they are.
func (h *Handler) relaunchBlocker(ctx context.Context, t deviceTarget, bundle string, replaced time.Time) string {
	adapter, err := h.adapterFor(t)
	if err != nil {
		return err.Error()
	}
	deadline := time.Now().Add(relaunchSettle)
	for {
		act, err := h.activityOf(ctx, adapter, t.ID)
		why := launchObservation(act, err, bundle, true)
		if why == launchTransient && time.Now().After(deadline) {
			if !replaced.IsZero() && act.InputIdleKnown && act.InputIdle >= time.Since(replaced) {
				return ""
			}
			return "the notification shade is in front and the screen was touched since the app was replaced"
		}
		if (why != launchUnknown && why != launchTransient) || time.Now().After(deadline) {
			return why
		}
		select {
		case <-ctx.Done():
			return why
		case <-time.After(relaunchPoll):
		}
	}
}

// wasInFront says whether the app is, as far as the device says, in front
// of someone right now: the screen is on and unlocked and the app is the
// foreground app. Where the platform can never name the foreground app
// (iOS) an unlocked device counts as having it in front, since a relaunch
// there costs a restart the owner has accepted and a missed one strands
// them on the home screen. Where the platform can name it but did not, the
// answer is no.
func (h *Handler) wasInFront(ctx context.Context, t deviceTarget, bundle string) bool {
	adapter, err := h.adapterFor(t)
	if err != nil {
		return false
	}
	act, err := h.activityOf(ctx, adapter, t.ID)
	switch {
	case err != nil, !act.InUse():
		return false
	case act.ForegroundKnown:
		return act.InFront(bundle)
	}
	return !act.ForegroundSupported
}

// Compare every alias for the pinned id. For idle stops there must be
// no lease. A plan must still own the reservation it acquired.
func (h *Handler) leaseChanged(id, owner string) string {
	if h.reservations == nil {
		return "no reservation store"
	}
	found := false
	for _, r := range h.reservations.List() {
		if r.Device != id && h.deviceIDForRef(r.Device) != id {
			continue
		}
		if r.IsSettling() && owner == "" {
			continue // spyder cleaning up after a lease, not a holder
		}
		if owner == "" || r.Owner != owner {
			return "leased by " + r.Owner
		}
		found = true
	}
	if owner != "" && !found {
		return "the plan no longer holds its lease"
	}
	return ""
}

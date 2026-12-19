// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Pending actions (🎯T313): a Starlark script spyder runs on a device the
// next time it connects, under a reservation on that device, reporting
// the outcome to a T3 thread or webhook. internal/pending owns the
// record and lifecycle; this file wires it to the verb table, the
// reservation store and the report channels.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/standing"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

// pendingQueueWait is how long a pending action without an expiry, or a
// standing order, keeps its place in the reservation queue.
const pendingQueueWait = 24 * time.Hour

// standingQueueOwnerPrefix marks the queue places of standing orders
// (their actions are named order-<id>).
const standingQueueOwnerPrefix = "pending:order-"

const (
	// pendingWebhookTimeout bounds one webhook POST.
	pendingWebhookTimeout = 15 * time.Second
)

// pendingShorthand is what an action with a plan carries as its script.
// It is no longer run: it marks the action as an install/launch plan,
// which runAction carries out step by step. It is kept byte for byte so
// that actions stored by earlier daemons are recognised.
const pendingShorthand = `if params.get("install"):
    emit(install_app(path = params["install"]))
if params.get("launch"):
    emit(launch_app(bundle_id = params["launch"]))
`

// launchGuardParam, when set in an action's params, makes its launch
// open the app only if that takes the screen from nobody. Its values:
// launchGuarded opens the app over the launcher or itself;
// launchGuardRelaunch does the same and, when the app was in front just
// before it was replaced, brings it back on a platform that cannot say
// what is in front; launchGuardRelaunchOnly opens the app only when it
// was in front before it was replaced.
const (
	launchGuardParam        = "launch_guard"
	launchGuarded           = "1"
	launchGuardRelaunch     = "relaunch"
	launchGuardRelaunchOnly = "relaunch-only"
	// warnActionParam and warnSecondsParam, when set, make the action warn
	// the app it is about to replace before it replaces it.
	warnActionParam  = "warn_action"
	warnSecondsParam = "warn_seconds"
)

// The steps of a plan that are recorded as it runs (pending.Manager.Mark).
const (
	stepInstall        = "install"
	stepLaunch         = "launch"
	stepLaunchPrepared = "launch-prepared"
	stepLaunchWithheld = "launch-never-submitted"
)

// errCustomScript is why an action with a script of its own is not run.
var errCustomScript = errors.New("this action carries a script of its own, and spyder no longer runs scripts unattended: with nobody watching, a script could mutate the device through verbs that are not re-checked at the moment they act (ensure_session, deploy_app, launch_player, taps and typing). An unattended action may install a build and launch an app. Register it again with install and/or launch, or run the script yourself with app_exec")

// PendingIdle is pending.Args.Idle: an action with when=idle waits for
// the owner to be away from the device.
func (h *Handler) PendingIdle(ctx context.Context, a pending.Action) (bool, string, error) {
	var bundles []string
	if b := a.Params["launch"]; b != "" {
		bundles = append(bundles, b)
	}
	if p := a.Params["install"]; p != "" {
		if b, err := describeBuild(p, nil); err == nil && !slices.Contains(bundles, b.BundleID) {
			bundles = append(bundles, b.BundleID)
		}
	}
	why, err := h.installBlocker(ctx, actionTarget(a), bundles)
	return why == "", why, err
}

// actionTarget is the hardware an action is pinned to.
func actionTarget(a pending.Action) deviceTarget {
	return deviceTarget{Alias: a.Device, Platform: a.Platform, ID: a.DeviceID}
}

// SetPending attaches the pending-action manager. Its Args must use
// h.RunPendingAction and h.ReportPendingAction.
func (h *Handler) SetPending(m *pending.Manager) { h.pending = m }

// RunPending runs the pending-action jobs until ctx ends.
func (h *Handler) RunPending(ctx context.Context) {
	if h.pending != nil {
		// Pending actions reach a phone over verified Wi-Fi (🎯T322).
		h.pending.Run(device.AllowWireless(device.WithUnattended(ctx)))
	}
}

// RunPendingAction carries out a's plan on its device: it takes the
// device's reservation (waiting while another owner holds it, but not
// past the action's deadline) and the device's gate, and touches only
// the hardware the action was pinned to.
func (h *Handler) RunPendingAction(ctx context.Context, a pending.Action) (string, error) {
	return h.runAction(ctx, a, &actionRunArgs{Mark: func(step string) error {
		if h.pending == nil {
			return nil
		}
		return h.pending.Mark(a.ID, step)
	}})
}

const queuedAPKFingerprint = "install_fingerprint"

// actionRunArgs is what the caller of a run adds to it.
type actionRunArgs struct {
	// Confirm, when set, is asked immediately before the action replaces
	// an app (standing.Confirm).
	Confirm standing.Confirm
	// Fingerprint, BundleID and Version, when set, are the build the
	// caller decided to install: the install goes ahead only if the
	// private copy is that build and says it is that app and version.
	Fingerprint, BundleID, Version string
	// NoLeaseWait makes a device someone else holds a reason to come back
	// later (a *standing.Skip) instead of a wait.
	NoLeaseWait bool
	// Mark records a step of the plan durably; nil records nothing.
	Mark func(step string) error
}

// actionRun is one execution of an unattended plan. Unattended work (a
// pending action or a standing order) can do three things to a device
// and no others: send an app the warning broadcast, install a build from
// a private copy, and launch an app. Each goes through dispatch, which
// is the one rule (🎯T315):
//
//	Every mutation of the device validates, immediately before it is
//	handed to the adapter, the hardware it is pinned to, the app it
//	concerns, that it has not been cancelled, and its owner-presence
//	policy; and the adapter is given the pinned hardware id, which is
//	never resolved from a name again.
//
// What an earlier check found (the order's decision, the idle wait) only
// decides whether to start. The whole plan runs under one hold of the
// device's gate, so no other caller's install or launch lands between
// its steps.
type actionRun struct {
	h      *Handler
	a      pending.Action
	target deviceTarget
	args   *actionRunArgs
	// bundle is the app the plan replaces or opens.
	bundle string
	// changed is set once the plan has replaced an app.
	changed bool
	// inFront is whether the app was in front just before it was replaced,
	// and replacedAt when the install that replaced it was submitted.
	inFront    bool
	replacedAt time.Time
	out        []string
}

// mutation is one thing a plan does to its device.
type mutation struct {
	// what names it in messages: "warn", "install", "launch".
	what string
	// policy is the owner-presence and app-identity precondition. A
	// *stepSkipped leaves the step out without failing the plan.
	policy func(ctx context.Context) error
	// do carries the mutation out, with the pinned id. It may first do
	// whatever the device needs beforehand (an install's settings, a
	// launch's app channel), under ctx, and must then call final and,
	// only if final returns nil, issue the one device operation that is
	// the mutation, with nothing in between.
	do func(ctx context.Context, adapter device.Adapter, id string, final func(context.Context) error) error
}

// stepSkipped says a step was left out on purpose, and why.
type stepSkipped struct{ why string }

func (s *stepSkipped) Error() string { return s.why }

// dispatch is the only way a plan changes its device. It builds the last
// check (final) and hands it to the mutation, which asks it after its
// own preparation and immediately before the operation it submits, so
// the rule reaches inside install and launch instead of stopping at
// their door:
//
//   - not cancelled (a removed order, a cancelled action, a daemon stop);
//   - not expired, for a plan that has not yet changed anything;
//   - the pinned hardware is still what the alias names;
//   - the policy: the app and the owner's presence.
//
// A mutation that returns success without having asked final is a bug,
// and is reported as one instead of passing silently.
func (r *actionRun) dispatch(ctx context.Context, m mutation) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s not sent: cancelled: %w", m.what, err)
	}
	if err := r.h.assertPinned(r.target); err != nil {
		return &pinRefusal{what: m.what, err: err}
	}
	adapter, err := r.h.adapterFor(r.target)
	if err != nil {
		return &pinRefusal{what: m.what, err: err}
	}
	asked := false
	final := func(ctx context.Context) error {
		asked = true
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%s not sent: cancelled: %w", m.what, err)
		}
		if !r.changed && !r.a.ExpiresAt.IsZero() && !time.Now().Before(r.a.ExpiresAt) {
			return &pending.Expired{Reason: "it expired before its first change to the device"}
		}
		if err := r.h.assertPinned(r.target); err != nil {
			return &pinRefusal{what: m.what, err: err}
		}
		if m.policy != nil {
			if err := m.policy(ctx); err != nil {
				return err
			}
		}
		// The policy asked the device, which takes time: cancellation and
		// the deadline are asked again, last, with only the commit after.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%s not sent: cancelled: %w", m.what, err)
		}
		if !r.changed && !r.a.ExpiresAt.IsZero() && !time.Now().Before(r.a.ExpiresAt) {
			return &pending.Expired{Reason: "it expired while its last check was being made"}
		}
		if err := r.h.assertPinned(r.target); err != nil {
			return &pinRefusal{what: m.what, err: err}
		}
		if reason := r.h.leaseChanged(r.target.ID, "pending:"+r.a.ID); reason != "" {
			return r.notNow(reason)
		}
		return ctx.Err()
	}
	err = m.do(ctx, adapter, r.target.ID, final)
	if err == nil && !asked {
		return fmt.Errorf("%s: internal error: the device was changed without its last check", m.what)
	}
	return err
}

// read is how a plan asks its device something. Reads change nothing, so
// they carry no presence policy, but they are pinned and cancellable
// like everything else.
func (r *actionRun) read(ctx context.Context, what string, ask func(ctx context.Context, adapter device.Adapter, id string) (string, error)) {
	out, err := func() (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := r.h.assertPinned(r.target); err != nil {
			return "", fmt.Errorf("refused: %w", err)
		}
		adapter, err := r.h.adapterFor(r.target)
		if err != nil {
			return "", err
		}
		return ask(ctx, adapter, r.target.ID)
	}()
	if err != nil {
		out = "could not be read: " + err.Error()
	}
	r.out = append(r.out, what+": "+out)
}

func (h *Handler) runAction(ctx context.Context, a pending.Action, args *actionRunArgs) (string, error) {
	// Everything below is unattended: an adapter reached with this
	// context refuses any device change made outside device.Mutate.
	// A phone with no USB attachment is reached over a verified Wi-Fi
	// attachment, every command guarded on the device (🎯T322).
	ctx = device.AllowWireless(device.WithUnattended(ctx))
	if strings.TrimSpace(a.Script) == "" {
		// A notify-only action: the transition is the news (🎯T314).
		return a.Device + " is " + pendingReadyWord(a) + ".", nil
	}
	if a.Script != pendingShorthand {
		return "", errCustomScript
	}
	if h.reservations == nil {
		// Without the reservation store nothing says who else is on the
		// device, so nothing unattended runs.
		return "", errors.New("unattended work is off: this daemon has no reservation store (see its startup log)")
	}
	run := &actionRun{h: h, a: a, target: actionTarget(a), args: args, bundle: a.Params["launch"]}
	if run.bundle == "" {
		run.bundle = a.Params[checkBundleParam]
	}
	if err := h.assertPinned(run.target); err != nil {
		return "", &pinRefusal{what: "action", err: err}
	}
	done := func(step string) bool { return slices.Contains(a.Steps, step) }
	expired := func() bool { return !a.ExpiresAt.IsZero() && !time.Now().Before(a.ExpiresAt) }
	changes := a.Params["install"] != "" || a.Params["launch"] != ""

	// The build, first: copying it does not involve the device, and may
	// have to wait for a build that was just written. Everything the
	// device is asked comes after it, so nothing is decided before a wait.
	var snap *buildSnapshot
	if src := a.Params["install"]; src != "" && !done(stepInstall) {
		var err error
		snap, err = h.snapshotBuild(ctx, src, nil)
		switch {
		case errors.Is(err, errBuildMoving):
			return "", run.notNow("the build is still being written")
		case err != nil:
			return "", err
		}
		defer h.dropSnapshot(snap)
		switch {
		case a.Params[queuedAPKFingerprint] != "" && a.Params[queuedAPKFingerprint] != snap.Source.Fingerprint:
			return "", fmt.Errorf("superseded: %s changed since it was queued", filepath.Base(src))
		case args.Fingerprint != "" && snap.Source.Fingerprint != args.Fingerprint:
			return "", standing.Deferred("the build changed after it was checked; the next check takes the new one")
		case args.BundleID != "" && (snap.BundleID != args.BundleID || snap.VersionCode != args.Version):
			return "", fmt.Errorf("refused: the copy of %s is %s version %q, not the %s version %q that was checked", filepath.Base(src), snap.BundleID, snap.VersionCode, args.BundleID, args.Version)
		case a.Params["launch"] != "" && snap.BundleID != a.Params["launch"]:
			// One plan concerns one app: the one it installs is the one
			// it warns, guards and launches.
			return "", fmt.Errorf("refused: %s is %s, but the action launches %s; an action installs and launches one app", filepath.Base(src), snap.BundleID, a.Params["launch"])
		}
		run.bundle = snap.BundleID
	}

	// A plan that changes the device takes its reservation. One that
	// only reads does not: a read disturbs nobody's lease.
	if changes {
		owner := "pending:" + a.ID
		held := "it expired before it could take the device"
		if err := h.pendingLease(ctx, a, owner, args, expired, &held); err != nil {
			return "", err
		}
		defer func() { _ = h.reservations.Release(a.Device, owner) }()

	}

	runCtx, cancel := context.WithTimeout(ctx, maxExecDuration)
	defer cancel()
	// The wait for the device's gate ends at the action's deadline or
	// the run's own limit, whichever is sooner: an action does not sit
	// behind someone's long install past its expiry.
	gateCtx, gateCancel := runCtx, context.CancelFunc(func() {})
	if !a.ExpiresAt.IsZero() {
		gateCtx, gateCancel = context.WithDeadline(runCtx, a.ExpiresAt)
	}
	release, err := h.lockDevice(gateCtx, run.target.Platform, run.target.ID)
	gateCancel()
	if err != nil {
		if runCtx.Err() == nil && expired() {
			return "", &pending.Expired{Reason: "it expired while it waited for another operation on " + a.Device + " to finish"}
		}
		return "", fmt.Errorf("waiting for %s: %w", a.Device, err)
	}
	defer release()
	// Hand over before the lifecycle gate opens. Never leave a
	// pending launch in the idle registry, including across a crash.
	if b := a.Params["launch"]; b != "" {
		defer h.launched.Forget(a.DeviceID, b)
	}
	h.launched.Touch(a.DeviceID, time.Now())

	if snap != nil {
		if err := run.install(runCtx, snap); err != nil {
			return "", err
		}
		if args.Mark != nil {
			if err := args.Mark(stepInstall); err != nil {
				slog.Warn("pending action: install not recorded as a finished step", "action", a.ID, "error", err)
			}
		}
	} else if a.Params["install"] != "" {
		run.out = append(run.out, "already installed before the daemon restarted")
	}
	if a.Params["launch"] != "" {
		if done(stepLaunchWithheld) {
			run.out = append(run.out, "not launched: prepared but never submitted")
		} else if done(stepLaunch) {
			run.out = append(run.out, "not launched again: the launch was already sent before the daemon restarted")
		} else if done(stepLaunchPrepared) {
			run.out = append(run.out, "not launched again: prepared before restart, submission unknown")
		} else if err := run.launch(runCtx); err != nil {
			return "", err
		}
	}
	run.checks(runCtx)
	return strings.Join(run.out, "\n"), runCtx.Err()
}

// notNow is the answer for a plan that cannot start yet and has changed
// nothing: a deferral for a standing order, back to waiting for an idle
// action, a failure otherwise.
func (r *actionRun) notNow(why string) error {
	switch {
	case r.args.Confirm != nil:
		return standing.Deferred(why)
	case r.a.When == pending.WhenIdle && !r.changed:
		return &pending.NotYet{Reason: why}
	}
	return errors.New(why)
}

// ownerAway is the idle rule without its audio check: why the owner is
// not away, or "".
func (r *actionRun) ownerAway(ctx context.Context) string {
	why, err := r.h.presenceBlocker(ctx, r.target, r.bundles())
	if err != nil {
		return "cannot tell whether the owner is away: " + err.Error()
	}
	return why
}

func (r *actionRun) bundles() []string {
	if r.bundle == "" {
		return nil
	}
	return []string{r.bundle}
}

// mayReplace is the owner-presence policy of anything that replaces the
// app or tells it that it is about to be replaced: the standing order's
// own re-check, or for an idle action that the owner is still away.
//
// In every mode an owner app recording or playing, or one whose audio
// cannot be told, holds the replacement (audioBlocker): a when=usable
// install killed a dictation on the Fold (2026-12-13). It is asked last,
// so nothing comes between it and the command it permits. A standing
// order asks it in its own Confirm.
func (r *actionRun) mayReplace(ctx context.Context) error {
	// A usable iOS device may have locked during the reservation wait
	// or install preparation. A stopped app establishes only its own
	// silence, never permission to install behind a passcode.
	if r.target.Platform == "ios" && r.a.When == pending.WhenUsable {
		act, err := r.h.activityOf(ctx, r.h.ios, r.target.ID)
		if err != nil || !act.InUse() {
			why := "the device is locked"
			if err != nil {
				why = "cannot verify that the device is unlocked: " + err.Error()
			}
			if r.args.Confirm != nil {
				return standing.Deferred(why)
			}
			return &pending.NotYet{Reason: why}
		}
	}
	if r.args.Confirm != nil {
		return r.args.Confirm(ctx)
	}
	if r.a.When == pending.WhenIdle {
		if why := r.ownerAway(ctx); why != "" {
			return r.notNow(why)
		}
	}
	if why := r.h.audioBlocker(ctx, r.target, r.bundles()); why != "" {
		if !r.changed {
			return &pending.NotYet{Reason: why}
		}
		return errors.New(why)
	}
	return nil
}

// install warns the app, when the action asks for that, and replaces it
// with the private copy.
func (r *actionRun) install(ctx context.Context, snap *buildSnapshot) error {
	h, a := r.h, r.a
	if action := a.Params[warnActionParam]; action != "" {
		secs, err := strconv.ParseFloat(a.Params[warnSecondsParam], 64)
		if err != nil || secs < 0 {
			secs = standing.DefaultWarnSeconds
		}
		if a.Platform != "android" {
			r.out = append(r.out, "warning "+action+" not sent: "+a.Platform+" has no way to signal an app before an install")
		} else {
			sent, said := false, ""
			var sendErr error
			// An app is told it is about to be replaced only if it is: a
			// refusal by the last check (the pin, a cancellation, the
			// owner being back) ends the plan here. Only the broadcast
			// itself failing is not fatal.
			err := r.dispatch(ctx, mutation{what: "warn", policy: r.mayReplace, do: func(ctx context.Context, _ device.Adapter, id string, final func(context.Context) error) error {
				wctx, cancel := context.WithTimeout(ctx, standingProbeTimeout)
				defer cancel()
				var refused error
				guardRan := false
				guard := func(gctx context.Context) error { guardRan = true; refused = final(gctx); return refused }
				err := device.Mutate(wctx, id, "warn", guard, func(pctx context.Context) (device.Staged, error) {
					return device.StageAndroidWarn(pctx, id, r.bundle, action, &sent, &said)
				})
				switch {
				case !sent && err == nil && !guardRan:
					return final(ctx)
				case refused != nil, ctx.Err() != nil, errors.Is(err, adbserver.ErrIdentity):
					// The last check said no, or the plan was cancelled:
					// the plan ends here.
					if refused != nil {
						return refused
					}
					return err
				case err != nil:
					// The broadcast itself failed: the install goes ahead.
					sendErr = err
					if !guardRan {
						// It failed before its last check: the check is
						// still the gate of the install that follows.
						if ferr := final(ctx); ferr != nil {
							return ferr
						}
					}
				}
				return nil
			}})
			switch {
			case err != nil:
				return err
			case sendErr != nil:
				// A warning that cannot be delivered does not stop the install.
				slog.Warn("pending action: warning the app failed", "action", a.ID, "error", sendErr)
				r.out = append(r.out, "warning "+action+" not sent: "+sendErr.Error())
			case !sent:
				r.out = append(r.out, "warning "+action+" not sent: "+r.bundle+" is "+said)
			default:
				r.changed = true // the app has been told; the plan has begun
				slog.Info("pending action: warned the app; waiting before the install", "action", a.ID, "app", r.bundle, "broadcast", action, "wait", secs)
				pauseCtx(ctx, time.Duration(secs*float64(time.Second)))
				r.out = append(r.out, fmt.Sprintf("warned %s with %s and waited %gs before the install", r.bundle, action, secs))
			}
		}
	}
	var installed []string
	err := r.dispatch(ctx, mutation{what: "install",
		policy: func(ctx context.Context) error {
			if err := snap.intact(); err != nil {
				return err
			}
			// Asked now, with the app still in front: after the install it
			// is gone and nothing says whether the owner was in it.
			if mode := a.Params[launchGuardParam]; device.Operation(ctx) == "install" && (mode == launchGuardRelaunch || mode == launchGuardRelaunchOnly) {
				r.inFront = h.wasInFront(ctx, r.target, r.bundle)
			}
			// Last, after the warning and its wait and after the device
			// has been prepared for the install, with only the install's
			// submission to follow: is the app still to be replaced, and
			// is the owner still away.
			return r.mayReplace(ctx)
		},
		do: func(ctx context.Context, adapter device.Adapter, id string, final func(context.Context) error) error {
			var err error
			installed, err = h.installOn(ctx, &installArgs{Adapter: adapter, ID: id, Path: snap.Path, Parts: snap.Parts, BundleID: snap.BundleID, Source: &snap.Source, Abort: ctx,
				Final: func(fctx context.Context) error {
					if err := final(fctx); err != nil {
						return err
					}
					if device.Operation(fctx) == "install" {
						r.replacedAt = time.Now()
					}
					return nil
				}})
			return err
		}})
	if err != nil {
		return err
	}
	r.changed = true
	r.out = append(r.out, fmt.Sprintf("installed %s on %s", strings.Join(installed, ", "), a.Device))
	return nil
}

// launchPolicy says why the app should not be opened now, or "". Opening
// an app takes the screen, so it needs evidence that it takes it from
// nobody, on every device, whatever the action's parameters say:
//
//   - an action that waited for the owner to be away (when=idle) opens
//     the app only if the owner is still away by the idle rule and the
//     device says the launcher or the app itself is in front. That holds
//     for a lab device as for a personal one, and for an action stored
//     without a launch guard;
//   - a launch marked guarded (a personal device, a standing order)
//     needs the launcher or the app in front;
//   - an unguarded launch of a when=usable or when=connected action is
//     the registrar's explicit "open it when the device is ready".
func (r *actionRun) launchPolicy(ctx context.Context, bundle string) string {
	mode := r.a.Params[launchGuardParam]
	if r.a.When == pending.WhenIdle {
		if mode == launchGuardRelaunchOnly && !r.inFront {
			return "the app was not in front before it was replaced"
		}
		adapter, err := r.h.adapterFor(r.target)
		if err != nil {
			return err.Error()
		}
		act, err := r.h.activityOf(ctx, adapter, r.target.ID)
		// No transient-surface or iOS exception for idle actions. All
		// predicates must be true of the very same observation.
		if why := launchObservation(act, err, bundle, false); why != "" {
			return why
		}
		if !act.InputIdleKnown || act.InputIdle < idleInstallAfter {
			return "the screen is on and unlocked without evidence of two minutes idle"
		}
		return ""
	}
	switch {
	case mode == launchGuardRelaunchOnly && !r.inFront:
		return "the app was not in front before it was replaced"
	case mode != "" && mode != launchGuarded && r.inFront:
		return r.h.relaunchBlocker(ctx, r.target, bundle, r.replacedAt)
	case mode == "" && r.a.When != pending.WhenIdle:
		return ""
	}
	return r.h.launchBlocker(ctx, r.target, bundle, false)
}

// launch opens the app, when that takes the screen from nobody.
func (r *actionRun) launch(ctx context.Context) error {
	h, a := r.h, r.a
	bundle := a.Params["launch"]
	prepared, attempted := false, false
	err := r.dispatch(ctx, mutation{what: "launch",
		policy: func(ctx context.Context) error {
			if device.Operation(ctx) == "launch" && !prepared && r.args.Mark != nil {
				if err := r.args.Mark(stepLaunchPrepared); err != nil {
					return fmt.Errorf("not launched: %w", err)
				}
				prepared = true
			}
			if tr := h.trend(r.target.ID); tr.Held() {
				return &stepSkipped{a.Device + " is held for recharge: battery " + tr.Reason}
			}
			// An install opens the app only when that takes nothing from
			// the person at the device (🎯T315).
			if why := r.launchPolicy(ctx, bundle); why != "" {
				return &stepSkipped{why}
			}
			return nil
		},
		do: func(ctx context.Context, adapter device.Adapter, id string, final func(context.Context) error) error {
			return h.launchOn(ctx, &launchArgs{Adapter: adapter, Platform: r.target.Platform, ID: id, BundleID: bundle, Final: func(ctx context.Context) error {
				if err := final(ctx); err != nil {
					return err
				}
				// Once any launch attempt was allowed, a refused retry
				// cannot certify that the launch was never submitted.
				if device.Operation(ctx) == "launch" {
					attempted = true
				}
				return nil
			}})
		}})
	var skipped *stepSkipped
	switch {
	case errors.As(err, &skipped):
		if attempted {
			r.out = append(r.out, "launch retry withheld: "+skipped.why)
		} else if prepared {
			if err := r.args.Mark(stepLaunchWithheld); err != nil {
				return fmt.Errorf("prepared but never submitted: %w", err)
			}
			r.out = append(r.out, "not launched: prepared but never submitted: "+skipped.why)
		} else {
			r.out = append(r.out, "not launched: "+skipped.why)
		}
	case err != nil:
		return fmt.Errorf("launch %s on %s: %w", bundle, a.Device, err)
	default:
		r.changed = true
		if r.args.Mark != nil {
			if err := r.args.Mark(stepLaunch); err != nil {
				return fmt.Errorf("launched, but recording the outcome failed: %w", err)
			}
		}
		r.out = append(r.out, fmt.Sprintf("launched %s on %s", bundle, a.Device))
	}
	return nil
}

// The read-only checks a plan may end with (checksParam): what scripts
// were mostly used for, as fixed steps that change nothing.
const (
	checksParam      = "checks"
	checkBundleParam = "check_bundle"
	checkIsRunning   = "is_running"
	checkCrashes     = "crashes"
	checkLogs        = "logs"
	// checkLogWindow is how far back the logs check reads, and
	// checkLogLines how many of the last lines it reports.
	checkLogWindow = 2 * time.Minute
	checkLogLines  = 40
	// checkSettle is how long a check waits after a launch in the same
	// plan, so "is it running" is asked of an app that has had time to
	// start (or to crash).
	checkSettle = 3 * time.Second
)

var knownChecks = []string{checkIsRunning, checkCrashes, checkLogs}

// checks runs the plan's read-only checks and adds what they found to
// its output. A check that cannot be read says so; it never fails the
// plan, whose install and launch have already happened.
func (r *actionRun) checks(ctx context.Context) {
	names := strings.FieldsFunc(r.a.Params[checksParam], func(c rune) bool { return c == ',' })
	if len(names) == 0 || r.bundle == "" {
		return
	}
	if r.changed {
		pauseCtx(ctx, checkSettle)
	}
	bundle := r.bundle
	// process is the name the device's logs and crash reports use.
	process := func(ctx context.Context, adapter device.Adapter, id string) (string, error) {
		exe, installed, err := device.ResolveExecutableContext(ctx, adapter, id, bundle)
		switch {
		case err != nil:
			return "", err
		case !installed:
			return "", fmt.Errorf("%s is not installed", bundle)
		case exe == "":
			return bundle, nil
		}
		return exe, nil
	}
	for _, name := range names {
		switch name {
		case checkIsRunning:
			r.read(ctx, bundle+" running", func(ctx context.Context, adapter device.Adapter, id string) (string, error) {
				if _, installed, err := device.ResolveExecutableContext(ctx, adapter, id, bundle); err != nil {
					return "", err
				} else if !installed {
					return "not installed", nil
				}
				pid, err := device.AppPIDContext(ctx, adapter, id, bundle)
				switch {
				case err != nil && appGone(err, bundle):
					return "no", nil
				case err != nil:
					return "", err
				case pid <= 0:
					return "no", nil
				}
				return fmt.Sprintf("yes (pid %d)", pid), nil
			})
		case checkCrashes:
			r.read(ctx, bundle+" crashes since "+r.a.CreatedAt.Format(time.RFC3339), func(ctx context.Context, adapter device.Adapter, id string) (string, error) {
				exe, err := process(ctx, adapter, id)
				if err != nil {
					return "", err
				}
				reports, err := device.CrashesContext(ctx, adapter, id, r.a.CreatedAt, exe)
				if err != nil {
					return "", err
				}
				if len(reports) == 0 {
					return "none", nil
				}
				var b strings.Builder
				fmt.Fprintf(&b, "%d", len(reports))
				for _, c := range reports {
					fmt.Fprintf(&b, "\n  %s %s %s", c.Timestamp.Format(time.RFC3339), c.Process, truncateStr(c.Reason, 200))
				}
				return b.String(), nil
			})
		case checkLogs:
			r.read(ctx, fmt.Sprintf("%s log, last %s", bundle, checkLogWindow), func(ctx context.Context, adapter device.Adapter, id string) (string, error) {
				if r.target.Platform != "android" {
					// iOS keeps no log history spyder can read: its only
					// log source is a live stream, which would show only
					// what happens from now on and read as "no lines".
					return "", errors.New("not available on " + r.target.Platform + ": the device keeps no log history spyder can read, only a live stream of what happens next")
				}
				lines, err := device.AndroidAppLog(ctx, id, bundle, time.Now().Add(-checkLogWindow), checkLogLines)
				if errors.Is(err, device.ErrLogHistoryUnsupported) {
					return "", errors.New("not available: this Android version cannot select log history by app")
				}
				if err != nil {
					return "", err
				}
				if len(lines) == 0 {
					return "no lines from the app", nil
				}
				var b strings.Builder
				fmt.Fprintf(&b, "%d line(s)", len(lines))
				for _, l := range lines {
					fmt.Fprintf(&b, "\n  %s %s %s: %s", l.Timestamp.Format("15:04:05.000"), l.Level, l.Tag, truncateStr(l.Message, 200))
				}
				return b.String(), nil
			})
		}
	}
}

// pinRefusal is a mutation refused because its target is no longer the
// hardware it was pinned to. It is never retried as a failure of the
// connection.
type pinRefusal struct {
	what string
	err  error
}

func (e *pinRefusal) Error() string { return e.what + " refused: " + e.err.Error() }
func (e *pinRefusal) Unwrap() error { return e.err }

// assertPinned refuses to act unless the target is still the hardware it
// was pinned to: the entry whose alias this is (the alias alone, never
// an id that happens to match) still holds that hardware id on that
// platform, and no other entry claims the id, as an id or as its alias.
// An inventory edited since the action was made must not send it to
// another device, and nothing here resolves the id through the
// inventory at all: the adapter is chosen by the pinned platform.
func (h *Handler) assertPinned(t deviceTarget) error {
	if t.Platform == "android" && !inventory.StableAndroidID(t.ID) {
		return fmt.Errorf("wireless adb endpoint %q is not a stable hardware id", t.ID)
	}
	if t.ID == "" || (t.Platform != "ios" && t.Platform != "android") {
		return fmt.Errorf("%q has no pinned hardware id; not touching it", t.Alias)
	}
	if h.inventory == nil {
		return errors.New("inventory unavailable")
	}
	e, ok, err := h.inventory.ByAlias(t.Alias)
	switch {
	case err != nil:
		return fmt.Errorf("%w; not touching %s", err, t.ID)
	case !ok:
		return fmt.Errorf("%q is no longer in the inventory, so it cannot be checked against the id %s this action names; not touching it", t.Alias, t.ID)
	case e.Platform != t.Platform:
		return fmt.Errorf("%q is now a %s device, not the %s device this action names (%s); not touching it", t.Alias, e.Platform, t.Platform, t.ID)
	case t.Platform == "android" && e.AndroidSerial != t.ID,
		t.Platform == "ios" && e.IOSUUID != t.ID && e.IOSCoreDevice != t.ID:
		return fmt.Errorf("%q now resolves to a different device than the one this action names (%s); not touching it", t.Alias, t.ID)
	}
	if claims := h.inventory.ClaimsOf(t.ID); len(claims) > 1 {
		return fmt.Errorf("the id %s is claimed by more than one inventory entry (%s); not touching it", t.ID, strings.Join(claims, ", "))
	}
	return nil
}

// ReportPendingAction tells the action's T3 thread and/or webhook how it
// ended. Both are attempted; either failing fails the report.
func (h *Handler) ReportPendingAction(ctx context.Context, r pending.Report) error {
	var errs []error
	if r.Action.T3Thread != "" {
		if err := t3ThreadSend(r.Action.T3Thread, pendingMessage(r.Action)); err != nil {
			errs = append(errs, err)
		}
	}
	if r.WebhookURL != "" {
		if err := postPendingWebhook(ctx, r.WebhookURL, r.Action); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// pendingReadyWord says what the action waited for.
func pendingReadyWord(a pending.Action) string {
	switch a.When {
	case pending.WhenUsable:
		return "usable (connected, authorised, booted and unlocked)"
	case pending.WhenIdle:
		return "idle (reachable, and its owner is away)"
	}
	return "connected"
}

func pendingMessage(a pending.Action) string {
	var b strings.Builder
	what := a.Note
	if what == "" {
		what = "pending action " + a.ID
	}
	notifyOnly := strings.TrimSpace(a.Script) == ""
	switch {
	case notifyOnly && a.State == pending.StateDone:
		fmt.Fprintf(&b, "spyder: %s is %s now (%s)", a.Device, pendingReadyWord(a), a.ID)
		if a.Note != "" {
			fmt.Fprintf(&b, ": %s", a.Note)
		}
		b.WriteString(".")
		return b.String()
	case a.State == pending.StateDone:
		fmt.Fprintf(&b, "spyder: %s on %s is done (%s).", what, a.Device, a.ID)
	case a.State == pending.StateFailed:
		fmt.Fprintf(&b, "spyder: %s on %s failed (%s): %s", what, a.Device, a.ID, a.Error)
	case a.State == pending.StateExpired:
		fmt.Fprintf(&b, "spyder: %s expired without running (%s): %s", what, a.ID, a.Error)
	default:
		fmt.Fprintf(&b, "spyder: %s on %s is %s (%s).", what, a.Device, a.State, a.ID)
	}
	if a.Output != "" {
		fmt.Fprintf(&b, "\n\nOutput:\n%s", a.Output)
	}
	return b.String()
}

func postPendingWebhook(ctx context.Context, url string, a pending.Action) error {
	body, err := json.Marshal(map[string]any{"event_id": a.ID + ":" + a.State, "event": "pending." + a.State, "action": a})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, pendingWebhookTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("webhook: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("webhook: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (h *Handler) handlePendingAdd(args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.pending == nil {
		return toolErr("pending actions unavailable; check daemon startup log")
	}
	ref, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	platform, id := optString(args, "platform"), ref
	if h.inventory == nil {
		return toolErr("inventory unavailable")
	}
	entry, ok := h.inventory.Lookup(ref)
	if !ok {
		return toolErr("unknown device %q; use an inventory alias", ref)
	}
	if platform != "" && platform != entry.Platform {
		return toolErr("platform does not match inventory")
	}
	platform = entry.Platform
	switch platform {
	case "ios":
		id = entry.IOSUUID
	case "android":
		id = entry.AndroidSerial
		if !inventory.StableAndroidID(id) {
			return toolErr("pending_add: %s needs a stable USB serial, not a wireless adb endpoint", ref)
		}
	default:
		return toolErr("pending actions need an iOS or Android device; %s is %s", ref, platform)
	}
	if id == "" {
		return toolErr("%s has no hardware id in the inventory", ref)
	}

	// The plan's parameters are spyder's own: a caller names a build and
	// an app, and nothing else reaches the run.
	params := map[string]string{}
	install, launch := optString(args, "install"), optString(args, "launch")
	if optString(args, "script") != "" || optString(args, "script_path") != "" {
		return toolErr("pending_add: %v", errCustomScript)
	}
	// Read-only checks: what scripts were mostly used for, as fixed steps.
	checks := optStringList(args, "checks")
	for _, c := range checks {
		if !slices.Contains(knownChecks, c) {
			return toolErr("pending_add: unknown check %q; the read-only checks are %s", c, strings.Join(knownChecks, ", "))
		}
	}
	if len(checks) > 0 {
		params[checksParam] = strings.Join(checks, ",")
		bundle := optString(args, "bundle_id")
		switch {
		case bundle == "" && launch == "" && install == "":
			return toolErr("pending_add: checks need an app: give bundle_id (or install or launch, whose app they then look at)")
		case bundle != "" && launch != "" && bundle != launch:
			return toolErr("pending_add: bundle_id is the app the checks look at; with launch it must be the same app")
		case bundle != "":
			params[checkBundleParam] = bundle
		}
	}
	script := ""
	if install != "" || launch != "" || len(checks) > 0 {
		script = pendingShorthand
		if install != "" {
			if err := checkInstallPath(install); err != nil {
				return toolErr("%v", err)
			}
			params["install"] = install
			if platform == "android" {
				build, err := identifyBuild(install, nil)
				if err != nil {
					return toolErr("pending_add: identify the APK being queued: %v", err)
				}
				params[queuedAPKFingerprint] = build.Fingerprint
			}
		}
		if launch != "" {
			params["launch"] = launch
			// On a device its owner carries, an install does not open the
			// app over whatever they are doing.
			if h.isPersonalDaily(entry.Alias) {
				params[launchGuardParam] = launchGuarded
			}
		}
	}
	var ttl time.Duration
	if v := optString(args, "ttl"); v != "" {
		if ttl, err = time.ParseDuration(v); err != nil {
			return toolErr("ttl must be a duration such as 24h")
		}
	}
	a, err := h.pending.Add(pending.Request{
		Device: entry.Alias, DeviceID: id, Platform: platform, When: optString(args, "when"), Script: script, Replayable: true, Params: params,
		Note: optString(args, "note"), T3Thread: optString(args, "t3_thread"), WebhookURL: optString(args, "webhook_url"), TTL: ttl,
	})
	if err != nil {
		return toolErr("pending_add: %v", err)
	}
	return toolJSON(a)
}

// checkInstallPath rejects a build that is not there now, so a typo
// fails at registration rather than when the owner plugs in.
func checkInstallPath(p string) error {
	if strings.Contains(p, "..") {
		return fmt.Errorf("install path must not contain '..'")
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("install path must be absolute: the daemon resolves it, not your shell")
	}
	if _, err := os.Stat(p); err != nil {
		return fmt.Errorf("install path: %w", err)
	}
	return nil
}

func (h *Handler) handlePendingList(_ map[string]any) (*mcpgo.CallToolResult, error) {
	if h.pending == nil {
		return toolErr("pending actions unavailable; check daemon startup log")
	}
	return toolJSON(h.pending.List())
}

func (h *Handler) handlePendingCancel(args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.pending == nil {
		return toolErr("pending actions unavailable; check daemon startup log")
	}
	id, err := requireString(args, "id")
	if err != nil {
		return nil, err
	}
	a, err := h.pending.Cancel(id)
	if err != nil {
		return toolErr("pending_cancel: %v", err)
	}
	return toolJSON(a)
}

func pendingDefinitions() []mcpgo.Tool {
	return []mcpgo.Tool{
		mcpgo.NewTool("pending_add",
			mcpgo.WithDescription("Register a pending action (🎯T313, 🎯T314): an install and/or a launch that spyder carries out on `device` the next time it becomes usable (when=usable, the default: connected, authorised, booted and not locked behind a PIN, pattern, password or passcode), idle (when=idle: an Android install can proceed behind a secure lock when its owner is away, so an install never cuts into an app in use) or connected (when=connected), or at once if it already is. With neither it only reports the transition, so no agent has to ask the owner whether a device is plugged in or unlocked; while connected but not usable, `pending` shows why under `blocked`. It runs inside the daemon with no agent awake, under a reservation on that device (waiting while another owner holds it, but not past the ttl), once, and reports done (with what it did), failed (with the device's own error) or expired to `t3_thread` (via `t3 thread send`) and/or `webhook_url`. It acts only on the hardware the alias named when the action was made: if the alias has since been edited to mean another device, it refuses. `install` is an absolute .apk or .app path; spyder sends a private copy of the build. `launch` is a bundle id, and when both are given it must be the app the build installs. Unattended actions run no scripts (they could mutate the device through verbs that are not re-checked at the moment they act); run a script yourself with app_exec. Survives daemon restarts (a launch already sent is not sent again); list with `pending`, cancel with `pending_cancel`."),
			mcpgo.WithString("device", mcpgo.Required(), mcpgo.Description("Inventory alias of an iOS or Android device")),
			mcpgo.WithString("install", mcpgo.Description("Absolute path of the build to install (.apk or .app); a private copy is sent (adb install -r on Android)")),
			mcpgo.WithString("launch", mcpgo.Description("Bundle id to launch, after the install when there is one. An action that waited for the owner to be away (when=idle) opens the app only if they still are and the device says the launcher or the app itself is in front, on every device")),
			mcpgo.WithArray("checks", mcpgo.Description("Read-only checks to finish with, reported in the outcome: is_running (is the app running, and its pid), crashes (crash reports of the app since the action was registered), logs (the app's last log lines, from the last 2 minutes). They change nothing on the device and take no reservation of their own; alone, they make an action that just reports on the app when the device is next ready"), mcpgo.Items(map[string]any{"type": "string", "enum": []string{"is_running", "crashes", "logs"}})),
			mcpgo.WithString("bundle_id", mcpgo.Description("The app the checks look at, when the action neither installs nor launches one")),
			mcpgo.WithString("note", mcpgo.Description("One line saying what this is, used in the report")),
			mcpgo.WithString("t3_thread", mcpgo.Description("T3 thread id to report to")),
			mcpgo.WithString("webhook_url", mcpgo.Description("Webhook to POST the outcome to (HTTPS, or loopback HTTP); never listed back")),
			mcpgo.WithString("when", mcpgo.Description("usable (default), idle or connected: what the device must reach before the action fires. idle also waits for the owner to be away: no one else holds a lease, the screen is off or locked (or untouched for 2 minutes), and the app being replaced is not open on screen")),
			mcpgo.WithString("platform", mcpgo.Description("ios or android; checked against the inventory")),
			mcpgo.WithString("ttl", mcpgo.Description("How long to wait for the device, default 24h, maximum 168h"))),
		mcpgo.NewTool("pending", mcpgo.WithDescription("List pending actions, newest first, with state (waiting, running, done, failed, expired, cancelled), what each waits for (`when`), why a waiting one has not fired although its device is connected (`blocked`), output, error and whether the report was delivered.")),
		mcpgo.NewTool("pending_cancel", mcpgo.WithDescription("Cancel a waiting or running pending action. An install under way is abandoned; what it already did on the device stays done."),
			mcpgo.WithString("id", mcpgo.Required(), mcpgo.Description("Pending action id"))),
	}
}

// pendingLease takes the device for a pending action or standing order.
// When the device is held, or others are queued for it, the action takes
// a place in the reservation queue (kept: spyder is the caller), so
// callers polling around it cannot starve it. A pending action waits
// there for its grant until it expires; a standing order (NoLeaseWait)
// defers, keeping its place, and is checked again when the device is
// granted to it.
func (h *Handler) pendingLease(ctx context.Context, a pending.Action, owner string, args *actionRunArgs, expired func() bool, held *string) error {
	q := h.resvQueue()
	key := h.canonicalDevice(a.Device)
	want := "device " + key
	ttl := maxExecDuration + time.Minute
	note := "pending action " + a.ID
	leave := func() {
		if w, ok := q.Find(owner, want); ok {
			if left, ok := q.Leave(w.Ticket); ok && left.Granted != "" && left.Granted != key {
				h.reservations.ReleaseExact(left.Granted, owner, left.GrantGen)
			}
		}
	}
	for {
		// The action's deadline covers this wait too, and is asked
		// before the device is taken: an expired action takes nothing.
		if expired() {
			leave()
			return &pending.Expired{Reason: *held}
		}
		_, err := h.reservations.Acquire(a.Device, owner, ttl, note)
		if err == nil {
			leave() // served (or it was free): give up the place
			return nil
		}
		if !reservations.IsConflict(err) {
			leave()
			return fmt.Errorf("reserve %s: %w", a.Device, err)
		}
		*held = "the device stayed leased: " + err.Error()
		deadline := time.Now().Add(pendingQueueWait)
		if !a.ExpiresAt.IsZero() && a.ExpiresAt.Before(deadline) {
			deadline = a.ExpiresAt
		}
		w := q.JoinKept(owner, want, note, ttl, time.Until(deadline), []string{key})
		if args.NoLeaseWait {
			pos, n := q.Position(w.Ticket)
			return standing.Deferred(fmt.Sprintf("%s; queued for it, position %d of %d", *held, pos, n))
		}
		r, _, werr := h.waitLease(ctx, w, leaseRequest{owner: owner, note: note, ttl: ttl, want: want, pinned: true, keys: []string{key}}, deadline)
		switch {
		case r != nil:
			return nil
		case errors.Is(werr, errRegranted):
			continue
		case ctx.Err() != nil:
			return ctx.Err()
		case werr != nil && !errors.Is(werr, errQueueGone):
			return fmt.Errorf("reserve %s: %w", a.Device, werr)
		}
		// Deadline reached, or the place lapsed: loop to the expiry check.
		if !expired() {
			leave()
			return &pending.Expired{Reason: *held}
		}
	}
}

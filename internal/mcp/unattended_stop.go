// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/notify"
)

// Every stop nobody typed (the idle sweep, the end of a lease,
// agent_idle) goes through stopTracked and obeys one rule:
//
//   - only the process spyder started, by PID;
//   - not while someone may be using the device;
//   - one attempt. The app's record is dropped as soon as a stop has
//     been sent, whatever came of it, so it is never signalled again;
//   - a stop is reported as done only when the adapter saw it exit.
//
// A critical battery drain is the one exception to the first two.

// stopArgs is one request to stop apps spyder started.
type stopArgs struct {
	ID     string
	Apps   []launchedApp
	Reason string
	// Holder is the lease owner asking for the stop (agent_idle), or ""
	// when spyder itself is, which any live lease forbids.
	Holder string
	// Emergency is a critical battery drain.
	Emergency bool
}

// notOurs says the running app is not the process spyder started, or is
// no longer running at all, so spyder's record of it is void.
type notOurs struct{ why string }

func (e *notOurs) Error() string { return e.why }

// bootID is the device's boot id, "" from an adapter that has none.
func bootID(ctx context.Context, adapter device.Adapter, id string) (string, error) {
	b, ok := adapter.(device.BootIdentifier)
	if !ok {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, bootIDWait)
	defer cancel()
	return b.BootID(ctx, id)
}

// bootIDWait bounds one read of a device's boot id.
const bootIDWait = 5 * time.Second

// stopApps stops the given apps on a device and, in an emergency on
// Android, a third-party app in the foreground.
func (h *Handler) stopApps(id string, bundles []string, reason string, emergency bool) {
	_ = h.stopTracked(&stopArgs{ID: id, Apps: h.launched.candidates(id, bundles), Reason: reason, Emergency: emergency})
}

// stopTracked applies the rule above to each app and publishes
// power.stepped_in with what it stopped. The error names every app
// still running: agent.ErrLeftRunning for one deliberately left alone.
func (h *Handler) stopTracked(a *stopArgs) error {
	id := a.ID
	h.mu.Lock()
	adapter, platform, resolved, err := h.resolveAdapter(id)
	h.mu.Unlock()
	if err != nil {
		slog.Warn("power: stop apps: device not resolved", "device", id, "error", err)
		return fmt.Errorf("stop apps on %s: %w", id, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopAppsTimeout)
	defer cancel()

	if resolved != id || (platform == "android" && !inventory.StableAndroidID(id)) {
		slog.Warn("power: unstable device identity", "id", id)
		return fmt.Errorf("%w: unstable device identity %s", agent.ErrLeftRunning, id)
	}
	// A critical drain is a one-shot emergency. An install can
	// hold the lifecycle gate longer than the entire stop deadline.
	if !a.Emergency {
		release, err := h.lockDevice(ctx, platform, id)
		if err != nil {
			slog.Warn("power: device busy", "device", id, "error", err)
			return fmt.Errorf("%w: device busy: %w", agent.ErrLeftRunning, err)
		}
		defer release()
	}
	ctx = device.WithUnattended(ctx)
	var stopped, failures, signalled []string
	var left []error
	stop := func(candidate launchedApp) {
		bundle := candidate.BundleID
		leased := func() string {
			if why := h.leaseChanged(id, a.Holder); why != "" {
				return why
			}
			if a.Holder != "" && !candidate.entry.lease().is(h.currentLease(id)) {
				return "it was not launched under the current lease"
			}
			return ""
		}
		// The battery step-in overrides who holds the device and whether
		// it is in use, never whose process it is. The one app it stops
		// with no record is the Android foreground one.
		guard := func(ctx context.Context) error {
			if a.Emergency && candidate.entry.LaunchedAt.IsZero() {
				return ctx.Err()
			}
			if !a.Emergency && (candidate.entry.LaunchedAt.IsZero() || h.launched.tracked(id, bundle) != candidate.entry) {
				return &stepSkipped{"launch or activity changed"}
			}
			if why := leased(); why != "" && !a.Emergency {
				return &stepSkipped{why}
			}
			if h.inventory != nil && len(h.inventory.ClaimsOf(id)) > 1 && !a.Emergency {
				return &stepSkipped{"ambiguous device id"}
			}
			if candidate.entry.PID == 0 {
				return &notOurs{"spyder did not record which process it started"}
			}
			// The sound probe is the slowest and goes first, then the boot
			// id. The process is identified last, so that nothing slow
			// comes between knowing it is spyder's and signalling it.
			if !a.Emergency {
				if why := h.appSounding(ctx, adapter, platform, id, bundle); why != "" {
					return &stepSkipped{why}
				}
			}
			// Where there is a boot id, the launch and the stop must both
			// have read it and agree.
			now, err := bootID(ctx, adapter, resolved)
			switch {
			case errors.Is(err, device.ErrNoBootID):
			case err != nil:
				return &stepSkipped{"cannot tell whether the device has rebooted since the launch: " + err.Error()}
			case now != candidate.entry.Boot:
				return &notOurs{"it cannot be shown to have been started since the device last booted"}
			}
			if !a.Emergency {
				if why := h.appInUse(ctx, adapter, id, bundle); why != "" {
					return &stepSkipped{why}
				}
			}
			pid, err := device.AppPIDContext(ctx, adapter, resolved, bundle)
			switch {
			case appReadsGone(err, bundle) && !device.PIDUnknown(err, candidate.entry.PID):
				return &notOurs{""}
			case err != nil:
				return &stepSkipped{"cannot read the app's process: " + err.Error()}
			case pid != candidate.entry.PID:
				return &notOurs{"someone else started the running instance"}
			}
			// The probes take time, and the device may have been leased
			// or the app relaunched while they ran.
			if a.Emergency {
				return ctx.Err()
			}
			if h.launched.tracked(id, bundle) != candidate.entry {
				return &stepSkipped{"launch or activity changed"}
			}
			if why := leased(); why != "" {
				return &stepSkipped{why}
			}
			return ctx.Err()
		}
		// sent is set once a command is allowed through: a lookup that
		// fails or finds nothing has signalled nothing.
		sent := false
		permit := func(ctx context.Context) error {
			if err := guard(ctx); err != nil {
				return err
			}
			// A stop that cannot be written down could be sent again after
			// a restart.
			if err := h.launched.stopSent(id, bundle); err != nil {
				if !a.Emergency {
					return &stepSkipped{"cannot record the stop: " + err.Error()}
				}
				slog.Warn("power: stop not recorded", "device", id, "bundle", bundle, "error", err)
			}
			sent = true
			return nil
		}
		err := device.Mutate(ctx, id, "terminate", permit, func(ctx context.Context) (device.Staged, error) {
			return device.Staged{}, device.TerminateAppContext(ctx, adapter, resolved, bundle)
		})
		if sent {
			signalled = append(signalled, bundle)
		}
		var other *notOurs
		var skipped *stepSkipped
		switch {
		case errors.Is(err, device.ErrStillRunning):
			// Sent and survived: final, whatever refused the follow-up.
		case errors.As(err, &other):
			h.launched.Forget(id, bundle)
			if other.why != "" {
				slog.Info("power: leaving app running", "device", id, "bundle", bundle, "reason", other.why)
				left = append(left, fmt.Errorf("%w: %s: %s", agent.ErrLeftRunning, bundle, other.why))
			}
			return
		case errors.As(err, &skipped) && !sent:
			// Nothing was sent. The record stays for a later sweep.
			if h.launched.noteKept(id, bundle, skipped.why) {
				slog.Info("power: not stopping app", "device", id, "bundle", bundle, "reason", skipped.why)
			}
			left = append(left, fmt.Errorf("%w: %s: %s", agent.ErrLeftRunning, bundle, skipped.why))
			return
		case err != nil && !sent:
			left = append(left, fmt.Errorf("%w: %s: %w", agent.ErrLeftRunning, bundle, err))
			return
		case err == nil && !sent:
			// Gone already: there was nothing to stop.
			h.launched.Forget(id, bundle)
			return
		}
		h.launched.Forget(id, bundle)
		if err != nil && !appGone(err, bundle) {
			slog.Warn("power: failed to stop app; not trying again", "device", id, "bundle", bundle, "error", err)
			failures = append(failures, bundle+": "+err.Error())
			left = append(left, fmt.Errorf("stop %s: %w", bundle, err))
			return
		}
		stopped = append(stopped, bundle)
	}
	for _, app := range a.Apps {
		stop(app)
	}
	if a.Emergency && platform == "android" {
		if fg, ok := adapter.(interface {
			ThirdPartyForeground(string) (string, error)
		}); ok {
			pkg, err := fg.ThirdPartyForeground(resolved)
			switch {
			case err != nil:
				failures = append(failures, "foreground: "+err.Error())
			case pkg != "" && !containsString(signalled, pkg):
				stop(launchedApp{DeviceID: id, BundleID: pkg})
			}
		}
	}
	if len(stopped) > 0 || len(failures) > 0 {
		slog.Info("power: stopped apps", "device", id, "reason", a.Reason, "stopped", stopped, "errors", failures)
		h.publishNotification(notify.Event{Event: "power.stepped_in", DeviceID: id, Data: map[string]string{
			"reason": a.Reason, "stopped": strings.Join(stopped, ","), "errors": strings.Join(failures, "; "),
		}})
	}
	return errors.Join(left...)
}

// stopIdleApp is the supervisor's StopAUT: the holder's agent_idle asks
// for the app under test to be stopped. An app spyder did not start for
// this holder is not stopped.
func (h *Handler) stopIdleApp(id, bundle string) error {
	held := h.currentLease(id)
	holder := held.Owner
	entry := h.launched.tracked(id, bundle)
	var why string
	switch {
	case entry.LaunchedAt.IsZero():
		why = "spyder did not start it"
	case holder == "" || !entry.lease().is(held):
		why = "it was not launched under the current lease"
	default:
		return h.stopTracked(&stopArgs{ID: id, Apps: []launchedApp{{DeviceID: id, BundleID: bundle, entry: entry}},
			Reason: "agent_idle by " + holder, Holder: holder})
	}
	slog.Info("power: not stopping app", "device", id, "bundle", bundle, "reason", why)
	return fmt.Errorf("%w: %s: %s", agent.ErrLeftRunning, bundle, why)
}

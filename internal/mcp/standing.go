// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Standing orders (🎯T315): "keep this app at its latest build on these
// devices". internal/standing owns the record, the per-device watch and
// the decision; this file wires it to the inventory, the build ledger,
// the pending-action runner (which supplies the reservation, the device
// scoping and the launch hand-over) and the report channels.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/goios"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/standing"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

// standingProbeTimeout bounds one question to a device.
const standingProbeTimeout = 20 * time.Second

// SetStanding attaches the standing-order manager. Its Args must come
// from StandingArgs.
func (h *Handler) SetStanding(m *standing.Manager) { h.standing = m }

// SetBuildLedger attaches the durable record of installed builds and
// returns why the file there could not be read, when it could not.
func (h *Handler) SetBuildLedger(path string) error {
	h.ledger = openBuildLedger(path)
	return h.ledger.Err()
}

// RunStanding runs the standing-order watchers until ctx ends.
func (h *Handler) RunStanding(ctx context.Context) {
	if h.standing != nil {
		// Its probes and installs reach a phone over verified Wi-Fi
		// when it has no USB attachment (🎯T322).
		h.standing.Run(device.AllowWireless(device.WithUnattended(ctx)))
	}
}

// StandingArgs returns the handler-backed half of the manager's wiring;
// the caller adds Path, Wait and Ready.
func (h *Handler) StandingArgs() standing.Args {
	return standing.Args{
		Resolve: h.resolveStandingBuild,
		Probe:   h.probeStanding,
		Match:   h.matchStanding,
		Last:    h.lastInstalled,
		Busy:    h.standingBusy,
		Idle:    h.standingIdle,
		Sounding: func(ctx context.Context, d standing.DeviceRef, bundleID string) string {
			return h.audioBlocker(ctx, deviceTarget{Alias: d.Alias, Platform: d.Platform, ID: d.ID}, []string{bundleID})
		},
		Install: h.installStanding,
		Report:  h.reportStanding,
	}
}

// standingIdle says whether the owner is away from the device. The audio
// check is the order's Sounding, which the manager asks after it.
func (h *Handler) standingIdle(ctx context.Context, d standing.DeviceRef, bundleID string) (bool, string, error) {
	why, err := h.presenceBlocker(ctx, deviceTarget{Alias: d.Alias, Platform: d.Platform, ID: d.ID}, []string{bundleID})
	return why == "", why, err
}

func (h *Handler) lastInstalled(d standing.DeviceRef, bundleID string) (standing.Ledger, bool) {
	e, ok := h.ledger.last(d.ID, bundleID)
	return standing.Ledger{Fingerprint: e.Fingerprint, BuiltAt: e.BuiltAt, Incomplete: e.Incomplete, VerifiedSHA256: e.VerifiedSHA256, VerifiedPath: e.VerifiedPath, InstalledAt: e.InstalledAt}, ok
}

// --- finding the latest build ------------------------------------------

// resolveStandingBuild finds the order's latest build: the newest
// artifact its glob yields, by build time (an APK's OBB files count),
// that is the order's app and installs on the order's platform. The
// build's fingerprint, bundle id and version come from one reading
// (describeBuild).
func (h *Handler) resolveStandingBuild(ctx context.Context, o standing.Order) (standing.Build, error) {
	platform := o.Devices[0].Platform
	if o.Source.Glob == "" {
		// An order stored by a daemon that still ran command sources.
		return standing.Build{}, errors.New("this order finds its build with a command, which spyder no longer runs (it gave whoever could add an order a host program run with the daemon's permissions). Remove the order and add it again with a glob")
	}
	candidates, err := filepath.Glob(o.Source.Glob)
	if err != nil {
		return standing.Build{}, err
	}
	type cand struct {
		path  string
		built time.Time
	}
	var found []cand
	for _, c := range candidates {
		if platformForArtifact(c) != platform || !filepath.IsAbs(c) {
			continue
		}
		b, err := identifyBuild(c, nil)
		if err != nil {
			continue
		}
		found = append(found, cand{c, b.BuiltAt})
	}
	if len(found) == 0 {
		return standing.Build{}, errors.New("the source found no build")
	}
	slices.SortFunc(found, func(a, b cand) int {
		if c := b.built.Compare(a.built); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})
	var wrong string
	for _, c := range found {
		b, err := describeBuild(c.path, nil)
		if err != nil {
			return standing.Build{}, fmt.Errorf("read %s: %w", c.path, err)
		}
		if b.BundleID != o.BundleID {
			wrong = b.BundleID
			continue
		}
		return standing.Build{Path: c.path, BundleID: b.BundleID, VersionCode: b.VersionCode, BuiltAt: b.BuiltAt, Fingerprint: b.Fingerprint}, nil
	}
	return standing.Build{}, fmt.Errorf("the source's builds are for %s, not %s", wrong, o.BundleID)
}

// --- the device ----------------------------------------------------------

func (h *Handler) probeStanding(ctx context.Context, d standing.DeviceRef, bundleID string) (standing.Installed, error) {
	ctx, cancel := context.WithTimeout(ctx, standingProbeTimeout)
	defer cancel()
	switch d.Platform {
	case "android":
		st, err := device.AndroidPackageState(ctx, d.ID, bundleID)
		return installedPackage(st), err
	case "ios":
		if h.ios == nil {
			return standing.Installed{}, errors.New("iOS adapter unavailable")
		}
		// iOS does not say when an app was installed. It does say
		// whether it is there and its CFBundleVersion, which is what
		// keeps an order from replacing a newer build with an older one.
		p, ok := h.ios.(device.AppVersionProber)
		if !ok {
			_, installed, err := h.ios.ResolveExecutable(d.ID, bundleID)
			return standing.Installed{Present: installed}, err
		}
		return installedIOS(ctx, p, d.ID, bundleID)
	}
	return standing.Installed{}, fmt.Errorf("unsupported platform %q", d.Platform)
}

// standingBusy says when a pending action is about to install the app on
// the device. The order leaves the install to it, and finds the ledger
// updated afterwards.
func (h *Handler) standingBusy(d standing.DeviceRef, bundleID string) string {
	if h.pending == nil {
		return ""
	}
	for _, a := range h.pending.List() {
		install := a.Params["install"]
		if !a.Active() || a.DeviceID != d.ID || install == "" {
			continue
		}
		if a.Params["launch"] == bundleID {
			return "pending action " + a.ID + " installs " + filepath.Base(install) + " first"
		}
		if id, err := describeBuild(install, nil); err == nil && id.BundleID == bundleID {
			return "pending action " + a.ID + " installs " + filepath.Base(install) + " first"
		}
	}
	return ""
}

// installStanding installs the build the way a pending action does:
// under a reservation on the device, pinned to its hardware id, with the
// launched app handed over. confirm and the build's fingerprint go to the
// run, which asks them again under the device's gate immediately before
// it replaces the app (actionRun), and install_app records the build in
// the ledger once all of it is on the device.
func (h *Handler) installStanding(ctx context.Context, o standing.Order, d standing.DeviceRef, b standing.Build, confirm standing.Confirm) (string, error) {
	params := map[string]string{"install": b.Path}
	switch {
	case o.Launch && o.Relaunch:
		params["launch"], params[launchGuardParam] = o.BundleID, launchGuardRelaunch
	case o.Launch:
		params["launch"], params[launchGuardParam] = o.BundleID, launchGuarded
	case o.Relaunch:
		params["launch"], params[launchGuardParam] = o.BundleID, launchGuardRelaunchOnly
	}
	if o.Warn != nil {
		params[warnActionParam] = o.Warn.Action
		params[warnSecondsParam] = strconv.FormatFloat(o.Warn.Seconds, 'f', -1, 64)
	}
	out, err := h.runAction(ctx, pending.Action{
		ID: "order-" + o.ID, Device: d.Alias, DeviceID: d.ID, Platform: d.Platform, When: o.When,
		Script: pendingShorthand, Params: params, Note: "standing order " + o.ID,
	}, &actionRunArgs{Confirm: confirm, Fingerprint: b.Fingerprint, BundleID: o.BundleID, Version: b.VersionCode, NoLeaseWait: true})
	if err != nil && transientDeviceError(err) {
		err = &standing.Transient{Err: err}
	}
	return out, err
}

// transientDeviceError says whether an install failed on the way to the
// device (a session or tunnel that timed out, a connection that dropped)
// rather than at it. The device refusing the build (an install or
// signing rejection) is never transient: retrying it only repeats the
// refusal.
//
// Typed errors decide first. Of the rest, which come from adb and go-ios
// as text, the device's own words for refusing a build are matched
// before the transport phrases (an install can fail with
// INSTALL_FAILED_VERIFICATION_TIMEOUT), and the transport phrases are
// specific ("connection refused" is a transport phrase; a bare "refused"
// matches nothing).
func transientDeviceError(err error) bool {
	var skip *standing.Skip
	var pin *pinRefusal
	switch {
	case errors.As(err, &skip), errors.As(err, &pin), errors.Is(err, standing.ErrRemoved), errors.Is(err, context.Canceled),
		errors.Is(err, goios.ErrIdentityMismatch), errors.Is(err, device.ErrOutsideStage):
		return false
	case errors.Is(err, goios.ErrResolveTimeout), errors.Is(err, goios.ErrHandshakeTimeout), errors.Is(err, goios.ErrStaleTunnel), errors.Is(err, context.DeadlineExceeded),
		// The Wi-Fi attachment changed under the command (an adb server
		// restart); the next attachment is checked afresh (🎯T322).
		errors.Is(err, adbserver.ErrIdentity),
		// A read the install needs first got no answer (🎯T348): the link,
		// not the build, and an unread device is not installed on.
		errors.Is(err, device.ErrDeviceUnreadable):
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, refusal := range []string{"install_failed", "install_parse_failed", "failure [", "applicationverificationfailed", "signature", "code signing", "provisioning profile", "entitlement", "version_downgrade"} {
		if strings.Contains(msg, refusal) {
			return false
		}
	}
	// CoreDevice (an install over Wi-Fi) words a lost link its own way. A
	// refusal of the build was matched above, before these.
	for _, link := range []string{"timed out", "i/o timeout", "tunnel", "device not connected", "device offline", "no devices/emulators found", "connection refused", "connection reset", "broken pipe", "unexpected eof", ": eof", "usbmux", "wedged", "rsd ",
		"unexpectedly closed", "connection was lost", "connection was interrupted", "connection to the device", "disconnected", "device is not available", "signal: killed"} {
		if strings.Contains(msg, link) {
			return true
		}
	}
	return false
}

// --- reporting -------------------------------------------------------------

func (h *Handler) reportStanding(ctx context.Context, r standing.Report) error {
	var errs []error
	if r.State == standing.ReportStarved {
		h.publishNotification(notify.Event{Event: "order.starved", DeviceID: r.Device.ID, Data: map[string]string{"order": r.Order.ID, "bundle_id": r.Order.BundleID, "reason": r.Error, "deferred_since": r.DeferredSince.Format(time.RFC3339), "holding": r.Holding}})
	}
	// A message costs the agent on that thread a turn, and an update that
	// worked asks nothing of it: `spyder order list` shows it. An agent that
	// waits for one build on one device uses a pending action, which reports
	// done.
	if r.State == standing.StateInstalled && r.WebhookURL == "" {
		return standing.ErrNobodyTold
	}
	if r.Order.T3Thread != "" && r.State != standing.StateInstalled {
		if err := t3ThreadSend(r.Order.T3Thread, standingMessage(r)); err != nil {
			errs = append(errs, err)
		}
	}
	if r.WebhookURL != "" {
		if err := postStandingWebhook(ctx, r); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func standingMessage(r standing.Report) string {
	what := r.Order.Name
	if what == "" {
		what = r.Order.BundleID
	}
	if r.State == standing.ReportStarved && r.Holding == standing.StateBlocked {
		return fmt.Sprintf("spyder: standing order %s has been blocked on %s for %s (since %s) and will not update it by itself (%s): %s",
			r.Order.ID, r.Device.Alias, time.Since(r.DeferredSince).Round(time.Second), r.DeferredSince.Format("15:04"), what, r.Error)
	}
	if r.State == standing.ReportStarved {
		return fmt.Sprintf("spyder: standing order %s has held %s on %s (%s) back since %s (%s): %s\nSpyder never installs over an app that is recording or playing, or over a lease, by itself. If that session is stuck, end it (close the app, release the lease) and the install follows at the next check.",
			r.Order.ID, what, r.Device.Alias, filepath.Base(r.Build.Path), r.DeferredSince.Format("15:04"), time.Since(r.DeferredSince).Round(time.Second), r.Error)
	}
	next := "Spyder retries when the device next connects, when a newer build appears, or after 24 hours."
	if !r.RetryAt.IsZero() {
		next = "The connection to the device failed, not the build: it is retried at " + r.RetryAt.Format("15:04") + " while the device stays connected."
	}
	next += " A later success is not reported here; `spyder order list` shows it."
	return fmt.Sprintf("spyder: standing order %s could not update %s on %s (%s): %s\n%s",
		r.Order.ID, what, r.Device.Alias, filepath.Base(r.Build.Path), r.Error, next)
}

func postStandingWebhook(ctx context.Context, r standing.Report) error {
	body, err := json.Marshal(map[string]any{
		"event_id": r.Order.ID + ":" + r.Device.ID + ":" + r.Build.Fingerprint + ":" + r.State + ":" + r.Holding,
		"event":    "order." + r.State, "order": r.Order.ID, "device": r.Device.Alias, "build": r.Build.Path, "error": r.Error, "output": r.Output, "retry_at": retryAtJSON(r.RetryAt),
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, pendingWebhookTimeout)
	defer cancel()
	// notify.Post never follows a redirect and never puts the URL in an
	// error: this error is stored as report_error and listed by `orders`.
	return notify.Post(ctx, r.WebhookURL, "", body)
}

func retryAtJSON(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Format(time.RFC3339)
}

func truncateStr(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// --- verbs -----------------------------------------------------------------

func (h *Handler) handleOrderAdd(args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.standing == nil {
		return toolErr("standing orders unavailable; check daemon startup log")
	}
	bundle, err := requireString(args, "bundle_id")
	if err != nil {
		return nil, err
	}
	names := optStringList(args, "devices")
	if len(names) == 0 {
		return toolErr("devices is required: name each device by its inventory alias. An order never matches devices by platform or pattern")
	}
	if h.inventory == nil {
		return toolErr("inventory unavailable")
	}
	var refs []standing.DeviceRef
	for _, name := range names {
		entry, ok := h.inventory.Lookup(name)
		if !ok {
			return toolErr("unknown device %q; use an inventory alias", name)
		}
		ref := standing.DeviceRef{Alias: entry.Alias, Platform: entry.Platform}
		switch entry.Platform {
		case "ios":
			ref.ID = entry.IOSUUID
		case "android":
			ref.ID = entry.AndroidSerial
			if !inventory.StableAndroidID(ref.ID) {
				return toolErr("order_add: %s needs a stable USB serial, not a wireless adb endpoint", name)
			}
		default:
			return toolErr("standing orders need iOS or Android devices; %s is %s", name, entry.Platform)
		}
		if ref.ID == "" {
			return toolErr("%s has no hardware id in the inventory", name)
		}
		refs = append(refs, ref)
	}
	req := standing.Request{
		Name: optString(args, "name"), BundleID: bundle, Devices: refs,
		Source: standing.Source{Glob: optString(args, "glob")},
		Launch: optBoolArg(args, "launch", true), Relaunch: optBoolArg(args, "relaunch", false), Warn: warnArg(args), When: optString(args, "when"), T3Thread: optString(args, "t3_thread"), WebhookURL: optString(args, "webhook_url"),
	}
	if optString(args, "command") != "" {
		return toolErr("order_add: command sources are not accepted: they ran a host program with the daemon's permissions for whoever could add an order. Give a glob; a build script can write its output where the glob finds it")
	}
	if optBoolArg(args, "adopt", false) {
		// The caller says the devices already hold the current build (an
		// iPad cannot tell spyder so): record it, so the order does not
		// reinstall it and restart the app under someone's hands. Add
		// runs this once the order is known to be acceptable and before
		// it exists, and undoes it if the order is not registered after
		// all: the record and the order appear together or not at all.
		req.Prepare = func(o standing.Order) (func(), error) {
			if h.ledger == nil {
				return nil, errors.New("there is no build ledger to record the adopted build in")
			}
			b, err := h.resolveStandingBuild(context.Background(), o)
			if err != nil {
				return nil, fmt.Errorf("adopt found no build to record: %w", err)
			}
			// The identity recorded is the one that was resolved, in one
			// reading; the path is not read a second time.
			adopted := installedBuild{Path: b.Path, Fingerprint: b.Fingerprint, BuiltAt: b.BuiltAt}
			var made []adoption
			rollback := func() {
				for _, a := range made {
					if err := h.ledger.revoke(a); err != nil {
						slog.Error("order_add: could not take back the adopted build's record", "device", a.id, "bundle", o.BundleID, "error", err)
					}
				}
			}
			for _, d := range o.Devices {
				a, err := h.ledger.adopt(d.ID, o.BundleID, adopted)
				if err != nil {
					rollback()
					return nil, fmt.Errorf("could not record the adopted build for %s: %w", d.Alias, err)
				}
				made = append(made, a)
			}
			return rollback, nil
		}
	}
	o, err := h.standing.Add(req)
	if err != nil {
		return toolErr("order_add: %v", err)
	}
	return toolJSON(o)
}

// warnArg reads an order's pre-install warning: the action to broadcast
// and, optionally, how long to wait afterwards.
func warnArg(args map[string]any) *standing.Warn {
	action := optString(args, "warn_action")
	if action == "" {
		return nil
	}
	w := &standing.Warn{Action: action}
	switch v := args["warn_seconds"].(type) {
	case float64:
		w.Seconds = v
	case int:
		w.Seconds = float64(v)
	case string:
		w.Seconds, _ = strconv.ParseFloat(v, 64)
	}
	return w
}

func (h *Handler) handleOrders(_ map[string]any) (*mcpgo.CallToolResult, error) {
	if h.standing == nil {
		return toolErr("standing orders unavailable; check daemon startup log")
	}
	return toolJSON(h.standing.List())
}

func (h *Handler) handleOrderRemove(args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.standing == nil {
		return toolErr("standing orders unavailable; check daemon startup log")
	}
	id, err := requireString(args, "id")
	if err != nil {
		return nil, err
	}
	o, err := h.standing.Remove(id)
	if err != nil {
		return toolErr("order_remove: %v", err)
	}
	return toolJSON(o)
}

func standingDefinitions() []mcpgo.Tool {
	return []mcpgo.Tool{
		mcpgo.NewTool("order_add",
			mcpgo.WithDescription("Register a standing order (🎯T315): keep app `bundle_id` at its latest build on exactly the named `devices`. Spyder checks it whenever one of those devices becomes usable (connected, authorised, booted, unlocked) and, while it stays usable, looks for a newer build every 30 s (in the build's files, not on the device), so a build an agent just made reaches the device with no pending action and no plug-in. Once the device itself has confirmed it holds the newest build, spyder stops asking it anything (each question wakes a phone's radio) until a new build appears, the device reconnects, spyder's install record changes, a lease on it ends, or 3 hours pass. The latest build is the newest match of `glob` by build time, and it installs only when the device is older: both platforms compare versions first (Android versionCode, iOS CFBundleVersion), then Android checks for an exact single-APK SHA-256 match before comparing build age against the device's install time and iOS against the build spyder last installed there. It never downgrades (with no record and no comparable version it does not install, and says so), installs each build once (Android only: an app that keeps a spyder-busy file and says in it that its own updater has committed an install is left to finish it, and the order then finds the build on the device and says \"already on version N\"), re-checks the device, the build and the owner's presence under the device's gate immediately before replacing the app, installs only while the owner is away (when=idle, the Android default; iOS orders must say when=usable), and a failed install, or one held back for hours, is reported to `t3_thread` / `webhook_url`, and a failed one retried when the device next connects. Devices are named explicitly, never by platform or pattern: a device not listed is never touched. One order covers one platform and one app per device; an active pending action that installs the same app on the device goes first. Survives daemon restarts; list with `orders`, remove with `order_remove`."),
			mcpgo.WithString("bundle_id", mcpgo.Required(), mcpgo.Description("App bundle id / Android package")),
			mcpgo.WithArray("devices", mcpgo.Required(), mcpgo.Description("Inventory aliases of the devices to keep updated; the complete list"), mcpgo.Items(map[string]any{"type": "string"})),
			mcpgo.WithString("glob", mcpgo.Description("Absolute pattern for the build (.apk or .app); `*` matches within one path segment. The newest match by build time wins")),
			mcpgo.WithString("when", mcpgo.Description("idle (the Android default; refused on iOS, which cannot say whether its owner is away): install only while the owner is away from the device (no one else holds a lease, and the screen is off or locked, or the device says another app or the launcher is in front and it has been untouched for 2 minutes; when the device cannot say what is in front the install waits); usable: install as soon as the device is usable, even with the app open in front of the owner (combine with relaunch and warn_action); on Android a locked screen is no obstacle to either mode, on iOS the device must be unlocked. In both modes the install waits while any owner app (this one or another a standing order keeps on the device) is recording or playing, or (Android only) its own updater has committed an install of itself, or when spyder cannot tell: the app's own spyder-busy file first (Android: getExternalFilesDir; iOS: Documents), then on Android the audio service. On iOS, Spyder can verify a stopped app is silent even before first launch. Missing or stale audio status with a running or unverified process holds the install even when locked. An order deferred for 2 hours is reported to its thread and webhook; spyder never overrides confirmed audio use")),
			mcpgo.WithBoolean("launch", mcpgo.Description("Open the app after installing (default true) — but only when the screen is on and unlocked and the device says the launcher or the app itself is in front; never over another app (Settings and other system apps included), never when the device cannot say, and never on iOS, which cannot say what is in front")),
			mcpgo.WithBoolean("adopt", mcpgo.Description("Say the listed devices already hold the build the source finds now: record it as installed without touching them. For iOS, which cannot tell spyder what it holds; use it only when you know")),
			mcpgo.WithBoolean("relaunch", mcpgo.Description("After an install that replaced the app while it was in front (screen on and unlocked), open it again so the owner lands back in it on the new build. Pair with when=usable for a forced upgrade that restarts the app under the owner's hands. On iOS, which cannot say what is in front, an unlocked device counts as having it in front. Default false")),
			mcpgo.WithString("warn_action", mcpgo.Description("Before installing over a running app, broadcast this dotted action name to the app's own package (am broadcast -a <action> -p <bundle_id>) so it can save state or play a sound, then wait warn_seconds. Android only: iOS has no way to signal an app before an install, so the install goes ahead without a warning. Skipped when the app is not running")),
			mcpgo.WithNumber("warn_seconds", mcpgo.Description("How long to wait after the warning before installing (default 1.5, at most 10)")),
			mcpgo.WithString("name", mcpgo.Description("Short label used in reports")),
			mcpgo.WithString("t3_thread", mcpgo.Description("T3 thread id to tell when an update fails or is held back for hours. A successful update is not told to it (`orders` shows it, and a webhook_url gets it): to hear of one build reaching one device use pending_add")),
			mcpgo.WithString("webhook_url", mcpgo.Description("Webhook to POST outcomes to (HTTPS, or loopback HTTP); never listed back"))),
		mcpgo.NewTool("orders", mcpgo.WithDescription("List standing orders with, per device, what the last check found: waiting for the device, blocked (why), up to date, deferred to a pending action, installing, installed, failed (with the error) or no build found; plus observed device evidence when available, when it was last checked (checked_at advances on every check, about every 30 s, so a stale time means a stuck order) and when the device itself last answered (verified_at, which can be hours old on an order that is up to date), the build considered, installs so far and whether the report was delivered.")),
		mcpgo.NewTool("order_remove", mcpgo.WithDescription("Remove a standing order. What it already installed stays installed."),
			mcpgo.WithString("id", mcpgo.Required(), mcpgo.Description("Standing order id"))),
	}
}

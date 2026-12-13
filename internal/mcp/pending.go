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
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/standing"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

const (
	// pendingLeaseWait spaces reservation attempts while another owner
	// holds the device.
	pendingLeaseWait = 10 * time.Second
	// pendingWebhookTimeout bounds one webhook POST.
	pendingWebhookTimeout = 15 * time.Second
)

// pendingShorthand is the script behind `install` / `launch`: install
// the build, then launch it. The device is injected by the scope.
const pendingShorthand = `if params.get("install"):
    emit(install_app(path = params["install"]))
if params.get("launch"):
    emit(launch_app(bundle_id = params["launch"]))
`

// launchGuardParam, when set in an action's params, makes its launch_app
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

// PendingIdle is pending.Args.Idle: an action with when=idle waits for
// the owner to be away from the device.
func (h *Handler) PendingIdle(ctx context.Context, a pending.Action) (bool, string, error) {
	why, err := h.installBlocker(ctx, actionTarget(a), actionBundles(a))
	return why == "", why, err
}

// actionTarget is the hardware an action is pinned to.
func actionTarget(a pending.Action) deviceTarget {
	return deviceTarget{Alias: a.Device, Platform: a.Platform, ID: a.DeviceID}
}

// actionBundles lists the apps an action replaces or opens.
func actionBundles(a pending.Action) []string {
	var out []string
	if b := a.Params["launch"]; b != "" {
		out = append(out, b)
	}
	if p := a.Params["install"]; p != "" {
		if id, err := readBuildIdentity(p); err == nil && !slices.Contains(out, id.BundleID) {
			out = append(out, id.BundleID)
		}
	}
	return out
}

// SetPending attaches the pending-action manager. Its Args must use
// h.RunPendingAction and h.ReportPendingAction.
func (h *Handler) SetPending(m *pending.Manager) { h.pending = m }

// RunPending runs the pending-action jobs until ctx ends.
func (h *Handler) RunPending(ctx context.Context) {
	if h.pending != nil {
		h.pending.Run(ctx)
	}
}

// RunPendingAction runs a's script on its device: it takes the device's
// reservation (waiting while another owner holds it, but not past the
// action's deadline), and the script can address only that device.
func (h *Handler) RunPendingAction(ctx context.Context, a pending.Action) (string, error) {
	return h.runAction(ctx, a, &actionRunArgs{})
}

// actionRunArgs is what a standing order adds to a run.
type actionRunArgs struct {
	// Confirm, when set, is asked under the device's gate before the
	// action replaces an app (standing.Confirm).
	Confirm standing.Confirm
	// Fingerprint, when set, is the build the caller decided to install:
	// the install goes ahead only if the build at the path is still it.
	Fingerprint string
	// NoLeaseWait makes a device someone else holds a reason to come back
	// later (a *standing.Skip) instead of a wait.
	NoLeaseWait bool
}

// actionRun is one execution of an action. It holds the one rule every
// device action of a pending action or standing order follows (🎯T315):
//
//	Every action on the device re-validates its whole precondition under
//	the device's gate, immediately before it acts, against the hardware
//	the action was pinned to when it was made.
//
// The precondition is whatever was decided earlier, on state that can
// have changed since: which hardware the alias names, that the order
// still exists, that the device still lacks the build, that the build is
// still the one decided on, and that the owner is still away. Earlier
// answers only decide whether to start; guard asks again, and the verb
// runs on the pinned id, never on a name resolved again.
type actionRun struct {
	h      *Handler
	a      pending.Action
	target deviceTarget
	args   *actionRunArgs
	// stop is why guard refused, when the refusal is not a failure of the
	// script: the run returns it instead of the script's error.
	stop error
	// changed is set once a verb that replaces or stops an app has run.
	changed bool
	warned  bool
	warnOut string
	// inFront is whether the app was in front just before it was replaced.
	inFront   bool
	snapshots []*buildSnapshot
}

func (h *Handler) runAction(ctx context.Context, a pending.Action, args *actionRunArgs) (string, error) {
	if strings.TrimSpace(a.Script) == "" {
		// A notify-only action: the transition is the news (🎯T314).
		return a.Device + " is " + pendingReadyWord(a) + ".", nil
	}
	run := &actionRun{h: h, a: a, target: actionTarget(a), args: args}
	if err := h.assertPinned(run.target); err != nil {
		return "", fmt.Errorf("refused: %w", err)
	}
	owner := "pending:" + a.ID
	if h.reservations != nil {
		for {
			_, err := h.reservations.Acquire(a.Device, owner, maxExecDuration+time.Minute, "pending action "+a.ID)
			if err == nil {
				break
			}
			if !reservations.IsConflict(err) {
				return "", fmt.Errorf("reserve %s: %w", a.Device, err)
			}
			held := "the device stayed leased: " + err.Error()
			if args.NoLeaseWait {
				return "", standing.Deferred(held)
			}
			// The action's deadline covers this wait too: an action that
			// expires while someone else holds the device has expired.
			wait := time.After(pendingLeaseWait)
			if !a.ExpiresAt.IsZero() {
				left := time.Until(a.ExpiresAt)
				if left <= 0 {
					return "", &pending.Expired{Reason: held}
				}
				if left < pendingLeaseWait {
					wait = time.After(left)
				}
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-wait:
			}
		}
		defer func() { _ = h.reservations.Release(a.Device, owner) }()
	}
	defer func() {
		for _, s := range run.snapshots {
			h.dropSnapshot(s)
		}
	}()
	// Apps the action launches are for the person who plugged the device
	// in: hand them over, so the idle policy (🎯T194.2) does not stop them
	// ten minutes after the reservation ends.
	// An app the action launched is never the idle sweep's to stop, even
	// when an earlier agent's launch had already registered it.
	before := h.launched.OnDevice(a.DeviceID)
	defer func() {
		for _, b := range h.launched.OnDevice(a.DeviceID) {
			if !slices.Contains(before, b) || b == a.Params["launch"] {
				h.launched.Forget(a.DeviceID, b)
			}
		}
	}()
	runCtx, cancel := context.WithTimeout(ctx, maxExecDuration)
	defer cancel()
	verbs := h.scopeVerbs(h.guardedScriptVerbs(runCtx, run.guard), a, owner)
	res, err := h.runScript(runCtx, a.Script, a.Params, maxExecDuration, verbs)
	if run.stop != nil {
		return "", run.stop
	}
	if err != nil {
		return "", err
	}
	out := contentText(res.Content)
	if res.IsError {
		return "", errors.New(out)
	}
	if run.warnOut != "" {
		out = run.warnOut + "\n" + out
	}
	return out, nil
}

// replacingVerbs replace or stop an app: what an owner at the device
// would lose their place to.
var replacingVerbs = map[string]bool{"install_app": true, "deploy_app": true, "uninstall_app": true, "terminate_app": true}

// guard is the run's verbGuard. It runs with the device's gate held (for
// verbs that have one) and immediately before the verb.
func (r *actionRun) guard(ctx context.Context, name string, args map[string]any) *mcpgo.CallToolResult {
	h := r.h
	refuse := func(format string, a ...any) *mcpgo.CallToolResult {
		res, _ := toolErr(format, a...)
		return res
	}
	// The hardware. The alias was checked when the run began and may have
	// been edited while the run waited for the reservation or the gate.
	if err := h.assertPinned(r.target); err != nil {
		return refuse("refused: %v", err)
	}
	if replacingVerbs[name] {
		if err := r.beforeReplace(ctx, name, args); err != nil {
			r.stop = err
			return refuse("%v", err)
		}
		r.changed = true
	}
	if mode := r.a.Params[launchGuardParam]; name == "launch_app" && mode != "" {
		// An install opens the app only when that takes nothing from the
		// person at the device (🎯T315).
		if mode == launchGuardRelaunchOnly && !r.inFront {
			res, _ := toolText("not launched: the app was not in front before it was replaced")
			return res
		}
		why := ""
		if mode != launchGuarded && r.inFront {
			why = h.relaunchBlocker(ctx, r.target, optString(args, "bundle_id"))
		} else {
			why = h.launchBlocker(ctx, r.target, optString(args, "bundle_id"), false)
		}
		if why != "" {
			res, _ := toolText("not launched: " + why)
			return res
		}
	}
	return nil
}

// beforeReplace is the precondition of a verb that replaces or stops an
// app, asked with the gate held. It warns the app (once), then asks again
// everything the action's start was decided on, and for an install swaps
// the build's path for a private copy of the build decided on. A non-nil
// error means the device was not touched by this verb.
func (r *actionRun) beforeReplace(ctx context.Context, name string, args map[string]any) error {
	h := r.h
	bundles := actionBundles(r.a)
	if b := optString(args, "bundle_id"); b != "" && !slices.Contains(bundles, b) {
		bundles = append(bundles, b)
	}
	// still asks whether the action may still replace the app.
	still := func() error {
		if r.args.Confirm != nil {
			return r.args.Confirm(ctx)
		}
		if r.a.When != pending.WhenIdle {
			return nil
		}
		why, err := h.installBlocker(ctx, r.target, bundles)
		if err != nil {
			why = "cannot tell whether the owner is away: " + err.Error()
		}
		switch {
		case why == "":
			return nil
		case !r.changed:
			return &pending.NotYet{Reason: why}
		}
		return fmt.Errorf("stopped before %s: the owner is no longer away (%s). Earlier steps of this action had already run", name, why)
	}
	// Asked before the warning, so an app is not told it is about to be
	// replaced when it is not, and again after it: the warning takes time,
	// and the owner can come back during it.
	if err := still(); err != nil {
		return err
	}
	var snap *buildSnapshot
	if name == "install_app" {
		src := optString(args, "path")
		var err error
		snap, err = h.snapshotBuild(ctx, src, optStringList(args, "parts"))
		switch {
		case errors.Is(err, errBuildMoving) && r.args.Confirm != nil:
			return standing.Deferred("the build is still being written")
		case err != nil:
			return fmt.Errorf("%s: %w", filepath.Base(src), err)
		}
		r.snapshots = append(r.snapshots, snap)
		if r.args.Fingerprint != "" && snap.Source.Fingerprint != r.args.Fingerprint {
			return standing.Deferred("the build changed after it was checked; the next check takes the new one")
		}
	}
	if !r.warned {
		r.warned = true
		r.warnOut = h.warnApp(ctx, r.a)
		if r.warnOut != "" {
			if err := still(); err != nil {
				return err
			}
		}
	}
	// Asked now, with the app still in front: after the install it is gone
	// and nothing says whether the owner was in it.
	if mode := r.a.Params[launchGuardParam]; mode == launchGuardRelaunch || mode == launchGuardRelaunchOnly {
		r.inFront = h.wasInFront(ctx, r.target, r.a.Params["launch"])
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if snap != nil {
		args["path"] = snap.Path
		if len(snap.Parts) > 0 {
			parts := make([]any, len(snap.Parts))
			for i, p := range snap.Parts {
				parts[i] = p
			}
			args["parts"] = parts
		}
	}
	return nil
}

// warnApp sends the action's warning to the app it is about to replace
// and waits the time the action allows for the app to act on it (🎯T315).
// It runs under the device's gate, and never fails the action: a warning
// that cannot be delivered is reported in the output and the install
// goes ahead.
func (h *Handler) warnApp(ctx context.Context, a pending.Action) string {
	action, bundle := a.Params[warnActionParam], a.Params["launch"]
	if action == "" {
		return ""
	}
	if id, err := readBuildIdentity(a.Params["install"]); err == nil {
		bundle = id.BundleID
	}
	if bundle == "" {
		return ""
	}
	if a.Platform != "android" {
		return "warning " + action + " not sent: " + a.Platform + " has no way to signal an app before an install"
	}
	secs, err := strconv.ParseFloat(a.Params[warnSecondsParam], 64)
	if err != nil || secs < 0 {
		secs = standing.DefaultWarnSeconds
	}
	wctx, cancel := context.WithTimeout(ctx, standingProbeTimeout)
	defer cancel()
	sent, out, err := device.AndroidWarnApp(wctx, a.DeviceID, bundle, action)
	switch {
	case err != nil:
		slog.Warn("pending action: warning the app failed", "action", a.ID, "error", err)
		return "warning " + action + " not sent: " + err.Error()
	case !sent:
		return "warning " + action + " not sent: " + bundle + " is " + out
	}
	slog.Info("pending action: warned the app; waiting before the install", "action", a.ID, "app", bundle, "broadcast", action, "wait", secs)
	select {
	case <-ctx.Done():
	case <-time.After(time.Duration(secs * float64(time.Second))):
	}
	return fmt.Sprintf("warned %s with %s and waited %gs before the install", bundle, action, secs)
}

// deviceVerbs are the verbs whose schema requires a device. Only these
// are available to a pending action's script.
var deviceVerbs = sync.OnceValue(func() map[string]bool {
	out := map[string]bool{}
	for _, tool := range legacyDefinitions() {
		if slices.Contains(tool.InputSchema.Required, "device") {
			out[tool.Name] = true
		}
	}
	return out
})

// scopeVerbs confines a script to a's device. A device verb is handed
// the action's hardware id, not its alias, so nothing after this point
// resolves a name that an inventory edit could have re-pointed; it fails
// when the call names another device. Every other verb fails, since it
// could touch other devices or re-enter scripting. The checks that must
// hold at the moment of acting are the run's guard, under the gate.
func (h *Handler) scopeVerbs(verbs map[string]toolFunc, a pending.Action, owner string) map[string]toolFunc {
	for name, fn := range verbs {
		if !deviceVerbs()[name] {
			verbs[name] = func(map[string]any) (*mcpgo.CallToolResult, error) {
				return toolErr("%s is not available in a pending action; it may only use verbs that act on its device (%s)", name, a.Device)
			}
			continue
		}
		verbs[name] = func(callArgs map[string]any) (*mcpgo.CallToolResult, error) {
			if ref, ok := callArgs["device"].(string); ok && ref != "" && !h.sameDevice(ref, a) {
				return toolErr("%s: pending action %s may only address %s, not %s", name, a.ID, a.Device, ref)
			}
			callArgs["device"] = a.DeviceID
			if _, ok := callArgs["owner"]; !ok {
				callArgs["owner"] = owner
			}
			res, err := fn(callArgs)
			return namedByAlias(res, a), err
		}
	}
	return verbs
}

// namedByAlias puts the device's name back where a verb's message used
// the hardware id it was handed.
func namedByAlias(res *mcpgo.CallToolResult, a pending.Action) *mcpgo.CallToolResult {
	// An error keeps the id: a refusal is often about which hardware.
	if res == nil || res.IsError || a.Device == "" || a.Device == a.DeviceID {
		return res
	}
	for i, c := range res.Content {
		if tc, ok := c.(mcpgo.TextContent); ok {
			tc.Text = strings.ReplaceAll(tc.Text, a.DeviceID, a.Device)
			res.Content[i] = tc
		}
	}
	return res
}

// assertPinned refuses to act unless the target is still the hardware it
// was pinned to: its alias still names that hardware id on that platform,
// and the id still reaches that platform's adapter as itself. An
// inventory edited since the action was made must not send it to another
// device.
func (h *Handler) assertPinned(t deviceTarget) error {
	if t.ID == "" || (t.Platform != "ios" && t.Platform != "android") {
		return fmt.Errorf("%q has no pinned hardware id; not touching it", t.Alias)
	}
	if h.inventory == nil {
		return errors.New("inventory unavailable")
	}
	e, ok := h.inventory.Lookup(t.Alias)
	switch {
	case !ok && t.Alias != t.ID:
		return fmt.Errorf("%q is no longer in the inventory, so it cannot be checked against the id %s this action names; not touching it", t.Alias, t.ID)
	case ok && e.Platform != t.Platform:
		return fmt.Errorf("%q is now a %s device, not the %s device this action names (%s); not touching it", t.Alias, e.Platform, t.Platform, t.ID)
	case ok && t.Platform == "android" && e.AndroidSerial != t.ID,
		ok && t.Platform == "ios" && e.IOSUUID != t.ID && e.IOSCoreDevice != t.ID:
		return fmt.Errorf("%q now resolves to a different device than the one this action names (%s); not touching it", t.Alias, t.ID)
	}
	h.mu.Lock()
	_, platform, id, err := h.resolveAdapter(t.ID)
	h.mu.Unlock()
	switch {
	case err != nil:
		return fmt.Errorf("%s (%s): %w", t.Alias, t.ID, err)
	case platform != t.Platform || (id != t.ID && !(ok && t.Platform == "ios" && id == e.IOSUUID)):
		return fmt.Errorf("the id %s now reaches %s device %s, not the %s device this action names; not touching it", t.ID, platform, id, t.Platform)
	}
	return nil
}

func (h *Handler) sameDevice(ref string, a pending.Action) bool {
	if ref == a.Device || ref == a.DeviceID {
		return true
	}
	if h.inventory != nil {
		if e, ok := h.inventory.Lookup(ref); ok {
			return e.Alias == a.Device
		}
	}
	return false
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
		return "idle (usable, and its owner is away)"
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
	default:
		return toolErr("pending actions need an iOS or Android device; %s is %s", ref, platform)
	}
	if id == "" {
		return toolErr("%s has no hardware id in the inventory", ref)
	}

	params := optStringMap(args, "params")
	if params == nil {
		params = map[string]string{}
	}
	install, launch := optString(args, "install"), optString(args, "launch")
	script := optString(args, "script")
	if p := optString(args, "script_path"); p != "" {
		if script != "" {
			return toolErr("give script or script_path, not both")
		}
		script, _, err = resolveExecSource(map[string]any{"script_path": p})
		if err != nil {
			return toolErr("%v", err)
		}
	}
	if install != "" || launch != "" {
		if script != "" {
			return toolErr("install/launch is a shorthand script; do not combine it with script or script_path")
		}
		script = pendingShorthand
		if install != "" {
			if err := checkInstallPath(install); err != nil {
				return toolErr("%v", err)
			}
			params["install"] = install
		}
		if launch != "" {
			params["launch"] = launch
			// On a device its owner carries, an install does not open the
			// app over whatever they are doing.
			if h.isPersonalDaily(entry.Alias) {
				params[launchGuardParam] = "1"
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
		Device: entry.Alias, DeviceID: id, Platform: platform, When: optString(args, "when"), Script: script, Replayable: script == pendingShorthand, Params: params,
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
			mcpgo.WithDescription("Register a pending action (🎯T313, 🎯T314): a Starlark script spyder runs on `device` the next time it becomes usable (when=usable, the default: connected, authorised, booted and not locked behind a PIN, pattern, password or passcode), idle (when=idle: usable and its owner is away, so an install never cuts into an app in use) or connected (when=connected), or at once if it already is. With no script it only reports the transition, so no agent has to ask the owner whether a device is plugged in or unlocked; while connected but not usable, `pending` shows why under `blocked`. It runs inside the daemon with no agent awake, under a reservation on that device (waiting while another owner holds it), once, and reports done (with the script's output), failed (with the tool's own error) or expired to `t3_thread` (via `t3 thread send`) and/or `webhook_url`. The script sees only verbs that take a device; `device` and `owner` are filled in, and naming another device fails. Shorthand: `install` (absolute .apk/.ipa/.app path) and/or `launch` (bundle id) instead of a script. Survives daemon restarts; list with `pending`, cancel with `pending_cancel`."),
			mcpgo.WithString("device", mcpgo.Required(), mcpgo.Description("Inventory alias of an iOS or Android device")),
			mcpgo.WithString("script", mcpgo.Description("Inline Starlark, as for app_exec; `params` is its global")),
			mcpgo.WithString("script_path", mcpgo.Description("Script library name, bundled:name, or file path; resolved at registration")),
			mcpgo.WithString("install", mcpgo.Description("Shorthand: absolute path of the build to install (install_app; adb install -r on Android)")),
			mcpgo.WithString("launch", mcpgo.Description("Shorthand: bundle id to launch after installing")),
			mcpgo.WithObject("params", mcpgo.Description("String map exposed to the script as `params`")),
			mcpgo.WithString("note", mcpgo.Description("One line saying what this is, used in the report")),
			mcpgo.WithString("t3_thread", mcpgo.Description("T3 thread id to report to")),
			mcpgo.WithString("webhook_url", mcpgo.Description("Webhook to POST the outcome to (HTTPS, or loopback HTTP); never listed back")),
			mcpgo.WithString("when", mcpgo.Description("usable (default), idle or connected: what the device must reach before the action fires. idle also waits for the owner to be away: no one else holds a lease, the screen is off or locked (or untouched for 2 minutes), and the app being replaced is not open on screen")),
			mcpgo.WithString("platform", mcpgo.Description("ios or android; checked against the inventory")),
			mcpgo.WithString("ttl", mcpgo.Description("How long to wait for the device, default 24h, maximum 168h"))),
		mcpgo.NewTool("pending", mcpgo.WithDescription("List pending actions, newest first, with state (waiting, running, done, failed, expired, cancelled), what each waits for (`when`), why a waiting one has not fired although its device is connected (`blocked`), output, error and whether the report was delivered.")),
		mcpgo.NewTool("pending_cancel", mcpgo.WithDescription("Cancel a waiting or running pending action. A running script is interrupted; what it already did on the device stays done."),
			mcpgo.WithString("id", mcpgo.Required(), mcpgo.Description("Pending action id"))),
	}
}

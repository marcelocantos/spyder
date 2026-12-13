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
// open the app only if nobody is at the device. The value
// launchGuardRelaunch relaxes that for an app coming back after it was
// replaced in front of someone.
const (
	launchGuardParam    = "launch_guard"
	launchGuardRelaunch = "relaunch"
	// warnActionParam and warnSecondsParam, when set, make the action warn
	// the app it is about to replace before it runs its script.
	warnActionParam  = "warn_action"
	warnSecondsParam = "warn_seconds"
)

// PendingIdle is pending.Args.Idle: an action with when=idle waits for
// the owner to be away from the device.
func (h *Handler) PendingIdle(ctx context.Context, a pending.Action) (bool, string, error) {
	bundles := actionBundles(a)
	why, err := h.installBlocker(ctx, a.Device, a.Platform, a.DeviceID, bundles)
	return why == "", why, err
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
// reservation (waiting while another owner holds it), and the script can
// address only that device.
func (h *Handler) RunPendingAction(ctx context.Context, a pending.Action) (string, error) {
	if strings.TrimSpace(a.Script) == "" {
		// A notify-only action: the transition is the news (🎯T314).
		return a.Device + " is " + pendingReadyWord(a) + ".", nil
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
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(pendingLeaseWait):
			}
		}
		defer func() { _ = h.reservations.Release(a.Device, owner) }()
	}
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
	warnOut := h.warnApp(ctx, a)
	runCtx, cancel := context.WithTimeout(ctx, maxExecDuration)
	defer cancel()
	verbs := h.scopeVerbs(h.scriptVerbs(runCtx), a, owner)
	res, err := h.runScript(runCtx, a.Script, a.Params, maxExecDuration, verbs)
	if err != nil {
		return "", err
	}
	out := contentText(res.Content)
	if res.IsError {
		return "", errors.New(out)
	}
	if warnOut != "" {
		out = warnOut + "\n" + out
	}
	return out, nil
}

// warnApp sends the action's warning to the app it is about to replace
// and waits the time the action allows for the app to act on it (🎯T315).
// It runs under the device's reservation, immediately before the script,
// and never fails the action: a warning that cannot be delivered is
// reported in the output and the install goes ahead.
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

// scopeVerbs confines a script to a's device. A device verb gets the
// action's device and reservation owner when the call omits them and
// fails when it names another device. Every other verb fails, since it
// could touch other devices or re-enter scripting.
func (h *Handler) scopeVerbs(verbs map[string]toolFunc, a pending.Action, owner string) map[string]toolFunc {
	for name, fn := range verbs {
		if !deviceVerbs()[name] {
			verbs[name] = func(map[string]any) (*mcpgo.CallToolResult, error) {
				return toolErr("%s is not available in a pending action; it may only use verbs that act on its device (%s)", name, a.Device)
			}
			continue
		}
		verbs[name] = func(callArgs map[string]any) (*mcpgo.CallToolResult, error) {
			if name == "launch_app" && a.Params[launchGuardParam] != "" {
				// An install opens the app only when that takes nothing from
				// the person at the device (🎯T315).
				if why := h.launchBlocker(context.Background(), a.Device, optString(callArgs, "bundle_id"), a.Params[launchGuardParam] == launchGuardRelaunch); why != "" {
					return toolText("not launched: " + why)
				}
			}
			// Whatever the alias means now, the action acts on the hardware
			// it was created for (🎯T315): an inventory edited since then
			// must not send an install to another device.
			if err := h.assertActionTarget(a); err != nil {
				return toolErr("%s: refused: %v", name, err)
			}
			if ref, ok := callArgs["device"].(string); ok && ref != "" {
				if !h.sameDevice(ref, a) {
					return toolErr("%s: pending action %s may only address %s, not %s", name, a.ID, a.Device, ref)
				}
			} else {
				callArgs["device"] = a.Device
			}
			if _, ok := callArgs["owner"]; !ok {
				callArgs["owner"] = owner
			}
			return fn(callArgs)
		}
	}
	return verbs
}

// assertActionTarget refuses to act when the action's device alias no
// longer resolves to the hardware id the action was made for.
func (h *Handler) assertActionTarget(a pending.Action) error {
	if a.DeviceID == "" {
		return nil
	}
	if h.inventory != nil {
		if e, ok := h.inventory.Lookup(a.Device); ok {
			if a.DeviceID == e.AndroidSerial || a.DeviceID == e.IOSUUID || a.DeviceID == e.IOSCoreDevice {
				return nil
			}
			return fmt.Errorf("%q now resolves to a different device than the one this action names (%s); not touching it", a.Device, a.DeviceID)
		}
	}
	if a.Device != a.DeviceID {
		return fmt.Errorf("%q is not in the inventory and is not the id %s this action names; not touching it", a.Device, a.DeviceID)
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
		Device: entry.Alias, DeviceID: id, Platform: platform, When: optString(args, "when"), Script: script, Params: params,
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

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/network"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/recording"
	"github.com/marcelocantos/spyder/internal/requester"
	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/runs"
	"github.com/marcelocantos/spyder/internal/selector"
	"github.com/marcelocantos/spyder/internal/simemu"
	"github.com/marcelocantos/spyder/internal/simlease"
	"github.com/marcelocantos/spyder/internal/usbspeed"
)

// handleLogsRange returns log lines between since and until for a device.
// Read-only; not subject to reservation checks.
func (h *Handler) handleLogsRange(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleLogsRangeContext(device.WithInteractive(context.Background()), args)
}

func (h *Handler) handleLogsRangeContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}

	processArg := optString(args, "process")
	bundleArg := optString(args, "bundle_id")
	if processArg != "" && bundleArg != "" {
		return toolErr("process and bundle_id are mutually exclusive — pass one or the other")
	}

	filter := device.LogFilter{
		Process:   processArg,
		Subsystem: optString(args, "subsystem"),
		Tag:       optString(args, "tag"),
		Regex:     optString(args, "regex"),
	}

	sinceArg := optString(args, "since")
	untilArg := optString(args, "until")
	if sinceArg == "launch" && bundleArg == "" {
		return toolErr("since=launch requires bundle_id")
	}
	var since, until time.Time
	if sinceArg != "" && sinceArg != "launch" {
		t, err := parseTimeArg(sinceArg)
		if err != nil {
			return toolErr("since: %v", err)
		}
		since = t
	}
	if untilArg != "" {
		t, err := parseTimeArg(untilArg)
		if err != nil {
			return toolErr("until: %v", err)
		}
		until = t
	}

	h.mu.Lock()
	adapter, _, id, adapterErr := h.resolveAdapter(dev)
	h.mu.Unlock()

	if adapterErr != nil {
		return toolErr("%v", adapterErr)
	}

	if bundleArg != "" {
		exe, installed, err := adapter.ResolveExecutable(id, bundleArg)
		if err != nil {
			return toolErr("bundle_id %s on %s: %v", bundleArg, dev, err)
		}
		if !installed {
			return toolErr("bundle_id %s not installed on %s", bundleArg, dev)
		}
		filter.Process = exe
	}

	if sinceArg == "launch" {
		h.mu.Lock()
		t, ok := h.launchTimes[launchKey{deviceID: id, bundleID: bundleArg}]
		h.mu.Unlock()
		if !ok {
			return toolErr("since=launch: no launch_app call recorded for %s on %s in this daemon's lifetime", bundleArg, dev)
		}
		since = t
	}

	lines, err := adapter.LogRange(ctx, id, filter, since, until)
	if err != nil {
		return toolErr("log range on %s: %v", dev, err)
	}
	if lines == nil {
		lines = []device.LogLine{}
	}
	return toolJSON(lines)
}

func requireString(args map[string]any, key string) (string, error) {
	v, ok := args[key].(string)
	if !ok || v == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	return v, nil
}

func optString(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return v
}

// optStringList reads an optional list of strings: a JSON array, or a
// single string for one element.
func optStringList(args map[string]any, key string) []string {
	switch v := args[key].(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []string:
		return v
	case []any:
		var out []string
		for _, e := range v {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// validateParts validates each extra part path the caller listed
// beside the main artifact (🎯T197).
func validateParts(parts []string) ([]string, error) {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		abs, err := validateAppPath(p)
		if err != nil {
			return nil, err
		}
		out = append(out, abs)
	}
	return out, nil
}

// optStringMap reads an optional JSON object of string→string from args.
// Non-string values are coerced via fmt.Sprintf("%v", ...) so callers
// can pass numbers/bools without manual conversion. Returns nil when the
// key is absent or the value isn't an object.
func optStringMap(args map[string]any, key string) map[string]string {
	raw, ok := args[key].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		} else {
			out[k] = fmt.Sprintf("%v", v)
		}
	}
	return out
}

// parseTimeArg parses a `since` / `until` style argument. The string may
// be either an RFC3339 absolute timestamp (e.g. "2026-05-17T16:43:24Z")
// or a Go duration relative to now (e.g. "-2m" for "two minutes ago",
// "+10s" for "ten seconds from now"); the bare word "now" is shorthand
// for "0s". Tries the relative form first (cheaper, unambiguous against
// RFC3339 because the latter starts with a four-digit year and no
// duration suffix), then falls back to RFC3339.
func parseTimeArg(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "now" {
		return time.Now(), nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		// A bare duration is a lookback: "72h" means 72 hours ago, as
		// "-72h" does. Every caller asks about the past (log and battery
		// windows), and reading "72h" as three days ahead gave an empty
		// window. An explicit "+" still means ahead.
		if d > 0 && !strings.HasPrefix(s, "+") {
			d = -d
		}
		return time.Now().Add(d), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf(
			"not a Go duration (e.g. \"-2m\") or RFC3339 timestamp (e.g. \"2026-05-17T16:43:24Z\"): %w",
			err)
	}
	return t, nil
}

// toolErr wraps a user-facing error as a non-nil CallToolResult with
// IsError=true so clients surface it in the tool-result channel rather
// than treating it as a transport fault.
func toolErr(format string, args ...any) (*mcpgo.CallToolResult, error) {
	return mcpgo.NewToolResultError(fmt.Sprintf(format, args...)), nil
}

// toolResultText joins a result's text content.
func toolResultText(r *mcpgo.CallToolResult) string {
	var parts []string
	for _, c := range r.Content {
		if t, ok := c.(mcpgo.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, " ")
}

// toolText returns a successful CallToolResult carrying text.
func toolText(text string) (*mcpgo.CallToolResult, error) {
	return mcpgo.NewToolResultText(text), nil
}

// toolJSON marshals v as pretty-printed JSON and returns it as text.
func toolJSON(v any) (*mcpgo.CallToolResult, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return toolText(string(data))
}

func (h *Handler) handleDevices(args map[string]any) (*mcpgo.CallToolResult, error) {
	platform := optString(args, "platform")
	if platform == "" {
		platform = "all"
	}
	snap := h.listDevices(platform)
	if snap.fatal != "" {
		return toolErr("%s", snap.fatal)
	}
	devices := append([]device.Info(nil), snap.devices...)
	if platform == "all" && len(snap.errors) > 0 {
		return toolJSON(struct {
			Devices []device.Info `json:"devices"`
			Errors  []string      `json:"errors,omitempty"`
		}{devices, snap.errors})
	}
	return toolJSON(devices)
}

// devicesTTL is how long a completed `devices` listing is reused, and
// defaultIOSListBudget how long a listing waits for the iOS census before
// answering with the last good iOS rows (🎯T169, 🎯T170). The runner's
// binding checks, ad-policy renewals and dashboards call `devices` many
// times a minute; each fresh listing spawns adb, devicectl and ioreg.
const (
	devicesTTL           = 1500 * time.Millisecond
	defaultIOSListBudget = 10 * time.Second
)

// iosCall is one in-flight iOS census shared by `devices` listings.
type iosCall struct {
	done    chan struct{}
	devices []device.Info
	err     error
}

type devicesSnapshot struct {
	devices []device.Info
	errors  []string
	fatal   string // single-platform failure, reported as a tool error
	at      time.Time
}

// listDevices returns the listing for platform, sharing an in-flight
// listing with concurrent callers and reusing a completed one for
// devicesTTL.
func (h *Handler) listDevices(platform string) devicesSnapshot {
	h.devicesMu.Lock()
	for {
		if snap, ok := h.devicesCache[platform]; ok && time.Since(snap.at) < devicesTTL {
			h.devicesMu.Unlock()
			return snap
		}
		wait, running := h.devicesInFlight[platform]
		if !running {
			break
		}
		h.devicesMu.Unlock()
		<-wait
		h.devicesMu.Lock()
	}
	if h.devicesInFlight == nil {
		h.devicesInFlight = map[string]chan struct{}{}
	}
	done := make(chan struct{})
	h.devicesInFlight[platform] = done
	h.devicesMu.Unlock()

	snap := h.listDevicesUncached(platform)

	h.devicesMu.Lock()
	if h.devicesCache == nil {
		h.devicesCache = map[string]devicesSnapshot{}
	}
	h.devicesCache[platform] = snap
	delete(h.devicesInFlight, platform)
	h.devicesMu.Unlock()
	close(done)
	return snap
}

func (h *Handler) listDevicesUncached(platform string) devicesSnapshot {
	var devices []device.Info
	var perAdapterErrors []string

	if platform == "ios" || platform == "all" {
		ds, err := h.listIOSBounded()
		if err != nil {
			if platform == "ios" {
				return devicesSnapshot{fatal: fmt.Sprintf("ios: %v", err), at: time.Now()}
			}
			perAdapterErrors = append(perAdapterErrors, fmt.Sprintf("ios: %v", err))
		}
		devices = append(devices, ds...)
		devices = appendBootedSims(devices, h.bootedSimList())
	}
	if platform == "android" || platform == "all" {
		ds, err := h.android.List()
		if err != nil {
			if platform == "android" {
				return devicesSnapshot{fatal: fmt.Sprintf("android: %v", err), at: time.Now()}
			}
			perAdapterErrors = append(perAdapterErrors, fmt.Sprintf("android: %v", err))
		}
		devices = append(devices, ds...)
	}
	if (platform == "desktop" || platform == "all") && h.desktop != nil {
		ds, err := h.desktop.List()
		if err != nil {
			if platform == "desktop" {
				return devicesSnapshot{fatal: fmt.Sprintf("desktop: %v", err), at: time.Now()}
			}
			perAdapterErrors = append(perAdapterErrors, fmt.Sprintf("desktop: %v", err))
		}
		devices = append(devices, ds...)
	}

	for i := range devices {
		if alias := h.inventory.AliasFor(devices[i].UUID); alias != "" {
			devices[i].Alias = alias
		}
	}

	h.annotateUSB(devices)
	h.annotatePower(devices)
	h.annotateLAN(devices)
	for i := range devices {
		devices[i].Logcat = h.logcatStatusFor(devices[i].UUID)
		devices[i].StayAwake = h.stayAwakeStatusFor(devices[i].UUID)
	}
	return devicesSnapshot{devices: devices, errors: perAdapterErrors, at: time.Now()}
}

// listIOSBounded runs the iOS census within the iOS budget (🎯T169). When
// the census overruns, it answers with the last good iOS rows and an
// error naming their age; the census keeps running and refreshes those
// rows when it finishes, and at most one overrunning census is in flight.
func (h *Handler) listIOSBounded() ([]device.Info, error) {
	budget := h.iosListBudget
	if budget <= 0 {
		budget = defaultIOSListBudget
	}
	h.devicesMu.Lock()
	call := h.iosInFlight
	if call == nil {
		call = &iosCall{done: make(chan struct{})}
		h.iosInFlight = call
		go func() {
			ds, err := h.ios.List()
			h.devicesMu.Lock()
			call.devices, call.err = ds, err
			if err == nil {
				h.lastIOS, h.lastIOSAt = ds, time.Now()
			}
			h.iosInFlight = nil
			h.devicesMu.Unlock()
			close(call.done)
		}()
	}
	h.devicesMu.Unlock()

	select {
	case <-call.done:
		h.devicesMu.Lock()
		defer h.devicesMu.Unlock()
		return append([]device.Info(nil), call.devices...), call.err
	case <-time.After(budget):
		h.devicesMu.Lock()
		defer h.devicesMu.Unlock()
		if h.lastIOSAt.IsZero() {
			return nil, fmt.Errorf("listing still running after %s", budget)
		}
		return append([]device.Info(nil), h.lastIOS...),
			fmt.Errorf("listing still running after %s; showing rows from %s ago",
				budget, time.Since(h.lastIOSAt).Round(time.Second))
	}
}

// annotateUSB joins one ioreg census onto the just-listed devices
// (🎯T131 / 🎯T131.1). ioreg failure omits the USB fields and leaves
// the list intact.
func (h *Handler) annotateUSB(devices []device.Info) {
	if len(devices) == 0 {
		return
	}
	read := h.readUSBCensus
	if read == nil {
		read = usbspeed.ReadCensus
	}
	raw, err := read()
	if err != nil {
		return
	}
	h.mu.Lock()
	if h.usbCeilings == nil {
		h.usbCeilings = usbspeed.Open(paths.USBSpeedPath())
	}
	ceilings := h.usbCeilings
	h.mu.Unlock()
	usbspeed.Enrich(devices, raw, ceilings, usbMaxSeeds(h.inventory))
}

func usbMaxSeeds(inv *inventory.Store) map[string]string {
	if inv == nil {
		return nil
	}
	out := map[string]string{}
	for _, e := range inv.Entries() {
		if e.USBMax == "" {
			continue
		}
		if e.IOSUUID != "" {
			out[e.IOSUUID] = e.USBMax
		}
		if e.AndroidSerial != "" {
			out[e.AndroidSerial] = e.USBMax
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (h *Handler) handleResolve(args map[string]any) (*mcpgo.CallToolResult, error) {
	name := optString(args, "name")
	selRaw := optString(args, "selector")

	if name == "" && selRaw == "" {
		return nil, fmt.Errorf("name or selector is required")
	}
	if name != "" && selRaw != "" {
		return toolErr("resolve: supply either name or selector, not both")
	}

	// Selector path: resolve to the first matching live device, then
	// project back to its inventory entry (or a synthetic entry built
	// from the live device.Info).
	if selRaw != "" {
		var sel selector.Selector
		if err := json.Unmarshal([]byte(selRaw), &sel); err != nil {
			return toolErr("resolve: invalid selector JSON: %v", err)
		}
		if sel.Platform == "" {
			return toolErr("resolve: selector.platform is required")
		}

		h.mu.Lock()
		defer h.mu.Unlock()

		candidates := h.selectorCandidates(sel)
		info, err := selector.Resolve(sel, candidates, h.pool)
		if err != nil {
			return toolErr("resolve: %v", err)
		}
		entry, ok := h.inventory.Lookup(info.UUID)
		if !ok {
			// Fall back to a synthetic entry from the live device.Info.
			entry = inventory.Entry{
				Alias:    info.Alias,
				Platform: info.Platform,
			}
			switch info.Platform {
			case "ios":
				entry.IOSUUID = info.UUID
			case "android":
				entry.AndroidSerial = info.UUID
			}
		}
		return toolJSON(entry)
	}

	// Name path (existing behaviour): inventory lookup with raw fallback.
	h.mu.Lock()
	defer h.mu.Unlock()

	entry, ok := h.inventory.Lookup(name)
	if !ok {
		entry = inventory.ClassifyRaw(name)
	}
	return toolJSON(entry)
}

func (h *Handler) handleDeviceState(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}

	h.mu.Lock()

	adapter, _, id, err := h.resolveAdapter(dev)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	state, err := adapter.State(id)
	if err != nil {
		return toolErr("reading state: %v", err)
	}
	if state.Power != nil {
		state.Power.Trend = h.trend(id)
	}
	state.LAN = h.lanStatusFor(id)
	state.Logcat = h.logcatStatusFor(id)
	state.StayAwake = h.stayAwakeStatusFor(id)
	return toolJSON(state)
}

func (h *Handler) handleScreenshot(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleScreenshotContext(device.WithInteractive(context.Background()), args)
}

func (h *Handler) handleScreenshotContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")
	outPath := optString(args, "path")

	h.mu.Lock()

	adapter, _, id, err := h.resolveAdapter(dev)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	shot, err := device.ScreenshotDisplayContext(ctx, adapter, id, optString(args, "display"))
	if err != nil {
		return toolErr("screenshot on %s: %v", dev, err)
	}
	png := shot.PNG
	h.archiveArtefact(dev, owner, "screenshot", "image/png", ".png", png)
	if inline, _ := args["inline"].(bool); inline {
		label := fmt.Sprintf("screenshot of %s (%d bytes)", dev, len(png))
		if shot.Display != "" {
			label = fmt.Sprintf("screenshot of %s display %s (%d bytes)", dev, shot.Display, len(png))
		}
		return mcpgo.NewToolResultImage(
			label,
			base64.StdEncoding.EncodeToString(png),
			"image/png",
		), nil
	}
	// 🎯T114: default is a filesystem-path result, not multi-MB inline
	// base64 in the transcript.
	if outPath == "" {
		outPath = defaultScreenshotPath("screenshot-"+sanitizeFilename(dev), "png")
	}
	abs, err := resolveOutputPath(outPath)
	if err != nil {
		return toolErr("%v", err)
	}
	if err := writeOutputFile(abs, png); err != nil {
		return toolErr("saving screenshot: %v", err)
	}
	width, height := pngDimensions(png)
	out := map[string]any{
		"device": dev,
		"path":   abs,
		"width":  width,
		"height": height,
		"bytes":  len(png),
	}
	if shot.Display != "" {
		out["display"] = shot.Display
	}
	if len(shot.Displays) > 0 {
		out["displays"] = shot.Displays
	}
	return toolJSON(out)
}

// defaultScreenshotPath returns a timestamped file path under the
// screenshots directory (~/.spyder/screenshots) for the 🎯T114 default
// save-to-disk behaviour of the screenshot verbs.
func defaultScreenshotPath(prefix, ext string) string {
	// Every part is reduced to a plain file name, so the result is always
	// a direct child of the screenshots directory whatever the caller passes.
	if f, ok := screenshotFormat(ext); ok {
		ext = f
	} else {
		ext = "png"
	}
	name := fmt.Sprintf("%s-%s.%s",
		sanitizeFilename(prefix), time.Now().UTC().Format("20060102-150405.000000000"), ext)
	return filepath.Join(paths.ScreenshotsBase(), filepath.Base(name))
}

// screenshotFormat maps a reported image format onto the file extension
// spyder writes and the MIME subtype it serves. Empty means png.
func screenshotFormat(f string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "", "png":
		return "png", true
	case "jpg", "jpeg":
		return "jpeg", true
	case "webp":
		return "webp", true
	}
	return "", false
}

// truncateRunes shortens s to at most n runes for quoting in messages.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// pngDimensions best-effort decodes a PNG header for its dimensions.
// Returns zeros when the data is not decodable PNG (e.g. stub bytes in
// tests) — the path result is still useful without them.
func pngDimensions(data []byte) (width, height int) {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// archiveArtefact writes data into the active run for (device, owner)
// if one exists. Best-effort: missing run store, no active run, or a
// write failure all log and return. The primary tool result is
// authoritative; artefact persistence is observability.
func (h *Handler) archiveArtefact(dev, owner, source, mime, ext string, data []byte) {
	if h.runs == nil {
		return
	}
	canonical := h.canonicalDevice(dev)
	run, err := h.runs.Active(canonical, owner)
	if err != nil {
		slog.Error("runs: active lookup failed",
			"device", canonical, "owner", owner, "error", err)
		return
	}
	if run == nil {
		return
	}
	name := fmt.Sprintf("%s-%s%s",
		source, time.Now().UTC().Format("20060102-150405"), ext)
	if _, err := h.runs.AddArtefact(run.ID, source, name, mime, data); err != nil {
		slog.Error("runs: archive artefact failed",
			"run", run.ID, "source", source, "error", err)
	}
}

// canonicalDevice returns the inventory alias for ref when one is
// known, mirroring the reservation normaliser so Active() lookups key
// off the same string regardless of whether the caller passed an
// alias or a raw UDID/serial.
func (h *Handler) canonicalDevice(ref string) string {
	if h.inventory == nil {
		return ref
	}
	if entry, ok := h.inventory.Lookup(ref); ok && entry.Alias != "" {
		return entry.Alias
	}
	return ref
}

func (h *Handler) handleListApps(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleListAppsContext(context.Background(), args)
}

func (h *Handler) handleListAppsContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	adapter, _, id, err := h.resolveAdapter(dev)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	apps, err := device.ListAppsContext(ctx, adapter, id)
	if err != nil {
		return toolErr("list_apps on %s: %v", dev, err)
	}
	return toolJSON(apps)
}

// launchAppResult is the JSON payload returned by launch_app. SessionID
// and ChannelPort are populated when the app dials back and completes
// the app-channel handshake within the post-launch wait (🎯T119).
type launchAppResult struct {
	Device      string `json:"device"`
	BundleID    string `json:"bundle_id"`
	SessionID   string `json:"session_id,omitempty"`
	ChannelPort int    `json:"channel_port,omitempty"`
}

func (h *Handler) handleLaunchApp(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleLaunchAppContext(device.WithInteractive(context.Background()), args)
}
func (h *Handler) handleLaunchAppContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	bundleID, err := requireString(args, "bundle_id")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")
	env := optStringMap(args, "env")
	deviceID, errRes := h.launchAppLocked(ctx, args, dev, bundleID, owner, env)
	if errRes != nil {
		return errRes, nil
	}
	out := launchAppResult{Device: dev, BundleID: bundleID}
	if s, ok := h.waitForChannelSessionContext(ctx, appchannel.AppKey{DeviceID: deviceID, BundleID: bundleID}, time.Time{}, postLaunchSessionWait); ok {
		out.SessionID = s.ID
		out.ChannelPort = s.Port
	}
	return toolJSON(out)
}

// launchAppLocked resolves/authorizes under h.mu; provider I/O runs outside
// the shared lock. It returns the id for the post-launch session wait.
func (h *Handler) launchAppLocked(ctx context.Context, args map[string]any, dev, bundleID, owner string, env map[string]string) (string, *mcpgo.CallToolResult) {
	h.mu.Lock()
	if res := h.authorize(dev, owner); res != nil {
		h.mu.Unlock()
		return "", res
	}
	adapter, platform, id, err := h.resolveArgs(args, dev)
	h.mu.Unlock()
	if err != nil {
		res, _ := toolErr("%v", err)
		return "", res
	}
	if res := h.gateAgentAny(owner, agent.MutLifecycle, dev, id); res != nil {
		return "", res
	}
	if err := h.launchOn(ctx, &launchArgs{Adapter: adapter, Platform: platform, ID: id, BundleID: bundleID, Env: env}); err != nil {
		res, _ := toolErr("launch_app %s on %s: %v", bundleID, dev, err)
		return "", res
	}
	return id, nil
}

// launchArgs says what launchOn launches and where.
type launchArgs struct {
	// Adapter, Platform and ID are the device, already resolved.
	Adapter  device.Adapter
	Platform string
	ID       string
	BundleID string
	Env      map[string]string
	// Final, when set, is the caller's last check. It is asked after the
	// launch's own preparation (the app channel and its USB reverse, the
	// player's permissions) and immediately before the launch is
	// submitted. An error from it means the app was not opened.
	Final func(context.Context) error
}

// launchOn launches an app on a device that is already resolved: it
// wires the app channel, grants the player's permissions, launches and
// records the launch. It resolves nothing. Its preparation ends with
// ctx, and nothing is launched once ctx has ended.
func (h *Handler) launchOn(ctx context.Context, a *launchArgs) error {
	adapter, id, bundleID := a.Adapter, a.ID, a.BundleID
	var rollback func(bool)
	// An unattended launch is never stopped when idle, so nothing is
	// claimed for it.
	var claim *launchClaim
	if !device.Unattended(ctx) {
		claim = h.claimLaunch(ctx, adapter, id, bundleID)
		ctx = claim.ctx
	}
	err := device.Mutate(ctx, id, "launch", a.Final, func(pctx context.Context) (device.Staged, error) {
		// The launch's preparation: the app channel (and its USB
		// reverse), the player's permissions, then the adapter's own
		// (the launcher activity; on iOS the app's config, the session
		// and the launch service). All under pctx.
		env, err := h.prepareAppChannel(pctx, a.Env, a.Platform, id, bundleID, &rollback)
		if err != nil {
			return device.Staged{}, err
		}
		grantPlayerPermissions(pctx, adapter, id, bundleID)
		if err := pctx.Err(); err != nil {
			return device.Staged{}, fmt.Errorf("launch cancelled while the app channel was being set up: %w", err)
		}
		if claim != nil {
			claim.readBefore(pctx)
		}
		return device.StageLaunch(pctx, adapter, id, bundleID, env)
	})
	if err != nil {
		if rollback != nil {
			rollback(!errors.Is(err, adbserver.ErrIdentity))
		}
		return err
	}
	h.noteLaunchedAUT(id, bundleID)
	if claim == nil {
		h.mu.Lock()
		h.launchTimes[launchKey{deviceID: id, bundleID: bundleID}] = time.Now()
		h.mu.Unlock()
	} else {
		claim.launched()
	}
	return nil
}

// replaceable at the command boundary for hermetic transport tests.
var reverseAppChannel = device.AcquireReverseTCP

// ensureAppChannelEnv injects SPYDER_APP_CHANNEL=host:port into the
// env map unless the caller already supplied a value (caller wins so
// an explicit override or opt-out remains possible). The listener is
// created lazily and shared across relaunches of the same
// (device, bundle_id) pair (🎯T83).
//
// Returns an error if the channel can't be wired (no LAN address, or
// listener creation failed) so the caller fails the launch — letting
// the launch succeed without a channel would silently produce an app
// that can't be observed via app_* tools.
//
// Returns (env, nil) unchanged when the appchannel manager isn't
// wired (test handlers without WithAppChannel) — channel-less mode
// is an explicit configuration choice, not a runtime failure.
func (h *Handler) ensureAppChannelEnv(ctx context.Context, env map[string]string, platform, deviceID, bundleID string) (map[string]string, error) {
	return h.prepareAppChannel(ctx, env, platform, deviceID, bundleID, nil)
}

func (h *Handler) prepareAppChannel(ctx context.Context, env map[string]string, platform, deviceID, bundleID string, rollback *func(bool)) (map[string]string, error) {
	if h.appChannel == nil {
		return env, nil
	}
	if addr, ok := env["SPYDER_APP_CHANNEL"]; ok {
		// Even explicit overrides need a keyed diagnostic record. This listener
		// may not be the endpoint the override points at; diagnose says so.
		// 🎯T176: reuse whatever listener this key already has. Asking for a
		// loopback one failed outright when an earlier auto-injected launch
		// had created a LAN listener for the same (device, bundle).
		key := appchannel.AppKey{DeviceID: deviceID, BundleID: bundleID}
		l, ok := h.appChannel.LookupKeyed(key)
		if ok {
			l.Touch()
		} else {
			var err error
			if l, err = h.appChannel.GetOrCreateListener(key); err != nil {
				return nil, fmt.Errorf("appchannel: %w", err)
			}
		}
		// Never forward a listener secret to an unrelated override.
		delete(env, appchannel.LaunchTokenEnv)
		host, portText, splitErr := net.SplitHostPort(addr)
		port, portErr := strconv.Atoi(portText)
		if splitErr == nil && portErr == nil {
			for _, candidate := range h.appChannel.KeyedListeners() {
				if !candidate.RequiresLaunchProof() || port != candidate.Port {
					continue
				}
				bound := l.BindHost()
				matches := host != "" && (host == bound || (bound == "" && (host == strings.TrimSpace(os.Getenv("SPYDER_APP_CHANNEL_HOST")) || appchannel.LocalAddress(host))))
				if candidate != l || !matches {
					return nil, fmt.Errorf("appchannel: override %q cannot be matched to this launch's LAN listener", addr)
				}
				env[appchannel.LaunchTokenEnv] = l.LaunchToken()
			}
		}
		l.RecordInjectedAddress(addr)
		return env, nil
	}
	// An explicitly diagnosed USB reverse failure can opt one serial into
	// LAN transport; never let a global iOS host override expose every USB
	// listener. The exception list names peers, not an all-devices switch.
	lanException := false
	for _, serial := range strings.Split(os.Getenv("SPYDER_APP_CHANNEL_ANDROID_LAN_SERIALS"), ",") {
		if strings.TrimSpace(serial) != "" && strings.TrimSpace(serial) == deviceID {
			lanException = true
			break
		}
	}
	usbAndroid := platform == "android" && !strings.HasPrefix(deviceID, "emulator-") && !strings.Contains(deviceID, ":") && !lanException
	host := "127.0.0.1"
	var err error
	if !usbAndroid {
		host, err = pickAppChannelHost(platform, deviceID)
	}
	if err != nil {
		return nil, fmt.Errorf("appchannel: %w", err)
	}
	// A device that cannot reach loopback gets a listener bound to the one
	// address chosen for it, never to every interface.
	key := appchannel.AppKey{DeviceID: deviceID, BundleID: bundleID}
	l, created, err := h.appChannel.AcquireListenerOn(key, host)
	if override := strings.TrimSpace(os.Getenv("SPYDER_APP_CHANNEL_HOST")); override == host && host != "127.0.0.1" && !appchannel.LocalAddress(host) {
		// The owner named an address that is not this Mac's (a forwarded or
		// translated one). Nothing but every-interface can serve it.
		slog.Warn("appchannel: SPYDER_APP_CHANNEL_HOST is not an address of this Mac; the listener binds every interface",
			"host", host, "device", deviceID, "bundle_id", bundleID)
		l, created, err = h.appChannel.AcquireListener(key, true)
	}
	if err != nil {
		return nil, fmt.Errorf("appchannel: %w", err)
	}
	// A listener kept from an earlier launch answers on the address it was
	// bound to.
	if bound := l.BindHost(); bound != "" {
		host = bound
	}
	if rollback != nil && created && device.Unattended(ctx) {
		*rollback = func(bool) { l.Stop() }
	}
	if usbAndroid && !created && device.Unattended(ctx) {
		// adb restarts lose reverses even when the listener survives.
		mapped, err := device.HasReverseTCP(ctx, deviceID, l.Port)
		if err != nil {
			return nil, fmt.Errorf("appchannel: %w", err)
		}
		usbAndroid = !mapped
	}
	if usbAndroid {
		remove, err := reverseAppChannel(ctx, deviceID, l.Port)
		if err != nil {
			return nil, fmt.Errorf("appchannel: USB reverse: %w", err)
		}
		key := adbReverse{deviceID, l.Port}
		lease := &reverseLease{remove: remove, wireless: device.WirelessAllowed(ctx)}
		h.reverseMu.Lock()
		if h.reverses == nil {
			h.reverses = map[adbReverse]*reverseLease{}
		}
		h.reverses[key] = lease
		h.reverseMu.Unlock()
		var refused atomic.Bool
		undo := sync.OnceFunc(func() {
			h.reverseMu.Lock()
			defer h.reverseMu.Unlock()
			if h.reverses[key] != lease {
				return
			}
			delete(h.reverses, key)
			if refused.Load() {
				slog.Warn("appchannel: identity failed, reverse left untouched", "device", deviceID, "port", l.Port)
				return
			}
			if err := lease.remove(); err != nil {
				slog.Warn("appchannel: remove reverse", "device", deviceID, "port", l.Port, "error", err)
			}
		})
		l.SetCleanup(undo)
		if rollback != nil && device.Unattended(ctx) {
			*rollback = func(verified bool) {
				refused.Store(!verified)
				if created {
					l.Stop()
				} else {
					undo()
				}
			}
		}
	}
	if env == nil {
		env = map[string]string{}
	}
	env["SPYDER_APP_CHANNEL"] = fmt.Sprintf("%s:%d", host, l.Port)
	// The app signs each hello with this key.
	env[appchannel.LaunchTokenEnv] = l.LaunchToken()
	l.RecordInjectedAddress(env["SPYDER_APP_CHANNEL"])
	return env, nil
}

// isRunningResult is the structured response of the is_running tool.
// state is one of "running", "not_running", or "not_installed". pid is
// populated only when state == "running".
type isRunningResult struct {
	State string `json:"state"`
	PID   int    `json:"pid,omitempty"`
}

// handleIsRunning answers "is this app currently running on this device?"
// without forcing a launch (distinct from launch_app's PID-verify).
// Read-only; not subject to reservations. Used by ge's smoke-test
// scripts to passively check app state. (🎯T38.1)
func (h *Handler) handleIsRunning(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleIsRunningContext(context.Background(), args)
}

func (h *Handler) handleIsRunningContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	bundleID, err := requireString(args, "bundle_id")
	if err != nil {
		return nil, err
	}
	// Only inventory/adapter resolution needs the handler lock. A stalled
	// device provider must not block reads or cleanup on other devices.
	h.mu.Lock()
	adapter, _, id, err := h.resolveAdapter(dev)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}

	// Try AppPID first — fast and authoritative for "running".
	if pid, pidErr := device.AppPIDContext(ctx, adapter, id, bundleID); pidErr == nil && pid > 0 {
		return toolJSON(isRunningResult{State: "running", PID: pid})
	}

	// Not running — distinguish "not installed" from "not running" via
	// ListApps. Some adapters return errors that already indicate
	// installation state; the ListApps cross-check is the universal
	// source of truth.
	apps, listErr := device.ListAppsContext(ctx, adapter, id)
	if listErr != nil {
		return toolErr("is_running: list_apps on %s: %v", dev, listErr)
	}
	for _, app := range apps {
		if app.BundleID == bundleID {
			return toolJSON(isRunningResult{State: "not_running"})
		}
	}
	return toolJSON(isRunningResult{State: "not_installed"})
}

func (h *Handler) handleTerminateApp(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleTerminateAppContext(device.WithInteractive(context.Background()), args)
}

func (h *Handler) handleTerminateAppContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	bundleID, err := requireString(args, "bundle_id")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")
	h.mu.Lock()
	if res := h.authorize(dev, owner); res != nil {
		h.mu.Unlock()
		return res, nil
	}
	adapter, _, id, err := h.resolveArgs(args, dev)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	if res := h.gateAgentAny(owner, agent.MutLifecycle, dev, id); res != nil {
		return res, nil
	}
	// terminate_app means "ensure the app is not running": an app that
	// is already gone is success on every adapter, so callers need no
	// is_running guard (and its race with the app exiting on its own).
	if err := device.TerminateAppContext(ctx, adapter, id, bundleID); err != nil {
		if appGone(err, bundleID) {
			h.launched.Forget(id, bundleID)
			if strings.HasPrefix(bundleID, playerBundleID) {
				h.playerForwards.cleanup(id)
			}
			return toolText(fmt.Sprintf("%s already not running on %s", bundleID, dev))
		}
		return toolErr("terminate_app %s on %s: %v", bundleID, dev, err)
	}
	if strings.HasPrefix(bundleID, playerBundleID) {
		h.playerForwards.cleanup(id)
	}
	// A successful kill request does not mean the process has exited yet.
	// In particular, iOS appservice can acknowledge KillProcess while the
	// process still appears in the live process list. Do not let Verify's
	// cleanup report success until the app is actually gone.
	const stopChecks = 10
	for check := range stopChecks {
		pid, pidErr := device.AppPIDContext(ctx, adapter, id, bundleID)
		if pidErr != nil {
			// Adapters word "gone" differently: iOS "app not running…",
			// the simulator "<bundle> is not running".
			if appGone(pidErr, bundleID) {
				h.launched.Forget(id, bundleID)
				return toolText(fmt.Sprintf("terminated %s on %s", bundleID, dev))
			}
			return toolErr("verify termination of %s on %s: %v", bundleID, dev, pidErr)
		}
		if pid <= 0 {
			h.launched.Forget(id, bundleID)
			return toolText(fmt.Sprintf("terminated %s on %s", bundleID, dev))
		}
		if check == stopChecks/2 {
			if err := device.TerminateAppContext(ctx, adapter, id, bundleID); err != nil && !appGone(err, bundleID) {
				return toolErr("retry termination of %s on %s: %v", bundleID, dev, err)
			}
		}
		select {
		case <-ctx.Done():
			return toolErr("termination cancelled: %v", ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
	return toolErr("terminate_app %s on %s: process is still running", bundleID, dev)
}

// authorize checks that the caller (identified by owner) may perform
// a mutating operation against dev. Returns nil if allowed;
// a *mcpgo.CallToolResult with IsError=true otherwise. Passes through
// when no reservation store is wired (tests/embedded use).
func (h *Handler) authorize(dev, owner string) *mcpgo.CallToolResult {
	if h.reservations == nil {
		return nil
	}
	if err := h.reservations.Authorize(dev, owner); err != nil {
		res, _ := toolErr("%v", err)
		return res
	}
	return nil
}

// --- reservation tools -------------------------------------------------

// resolveReserveDevice resolves the concrete device reference from the
// reserve args. Returns the canonical device string (alias or UUID) to
// pass to Acquire, or an error result when args are invalid.
func (h *Handler) resolveReserveDevice(args map[string]any) (string, *mcpgo.CallToolResult) {
	devStr := optString(args, "device")
	selRaw := optString(args, "selector")

	if devStr != "" && selRaw != "" {
		res, _ := toolErr("reserve: supply either device or selector, not both")
		return "", res
	}
	if devStr == "" && selRaw == "" {
		res, _ := toolErr("reserve: one of device or selector is required")
		return "", res
	}

	if devStr != "" {
		return devStr, nil
	}

	// Parse selector JSON.
	var sel selector.Selector
	if err := json.Unmarshal([]byte(selRaw), &sel); err != nil {
		res, _ := toolErr("reserve: invalid selector JSON: %v", err)
		return "", res
	}
	if sel.Platform == "" {
		res, _ := toolErr("reserve: selector.platform is required")
		return "", res
	}

	// Build candidate list from live devices + inventory entries.
	candidates := h.selectorCandidates(sel)
	// Leave out devices admission would refuse (🎯T194.4).
	if !optBoolArg(args, "force", false) {
		kept := candidates[:0]
		for _, c := range candidates {
			if why := h.leaseRefusal(c.Info.UUID); why != "" {
				slog.Info("reserve: selector skips device", "device", c.Info.UUID, "reason", why)
				continue
			}
			kept = append(kept, c)
		}
		candidates = kept
	}

	info, err := selector.Resolve(sel, candidates, h.pool)
	if err != nil {
		res, _ := toolErr("reserve: %v", err)
		return "", res
	}

	// Determine the canonical reference: alias if known, else UUID.
	if alias := h.inventory.AliasFor(info.UUID); alias != "" {
		return alias, nil
	}
	return info.UUID, nil
}

// selectorCandidates is buildCandidates without the owner's personal
// devices (availability personal-daily, or tagged personal): a selector
// such as "any Android" must never lease the owner's own phone. A
// personal device is reserved only by naming it.
func (h *Handler) selectorCandidates(sel selector.Selector) []selector.Candidate {
	all := h.buildCandidates(sel.Platform)
	kept := all[:0]
	q := h.resvQueue()
	for _, c := range all {
		if c.Entry.Personal() {
			continue
		}
		// A device the queue is waiting for is not free to a caller
		// outside it; the store would refuse it anyway.
		if !c.IsReserved && q.Wants(h.canonicalDevice(c.Info.UUID)) > 0 {
			c.IsReserved = true
		}
		kept = append(kept, c)
	}
	return kept
}

// buildCandidates assembles a []selector.Candidate from the live device
// set (for the given platform) combined with inventory entries.
// Errors from List() are silently dropped — we use whatever is available.
func (h *Handler) buildCandidates(platform string) []selector.Candidate {
	// Fetch live device list.
	var liveDevices []device.Info
	fetchForPlatform := func(p string, adapter device.Adapter) {
		if platform != "all" && !strings.EqualFold(p, platform) {
			return
		}
		list := adapter.List
		if a, ok := adapter.(*device.AndroidAdapter); ok {
			// Every caller leaves the owner's phone out (selectorCandidates),
			// and reading its model over Wi-Fi wakes it for nothing.
			list = func() ([]device.Info, error) { return a.ListUnread(h.isPersonal) }
		}
		ds, err := list()
		if err != nil {
			return
		}
		liveDevices = append(liveDevices, ds...)
	}
	fetchForPlatform("ios", h.ios)
	fetchForPlatform("android", h.android)

	// Index inventory entries by UUID for quick join.
	entries := h.inventory.Entries()
	entryByUUID := make(map[string]inventory.Entry, len(entries))
	for _, e := range entries {
		if e.IOSUUID != "" {
			entryByUUID[e.IOSUUID] = e
		}
		if e.IOSCoreDevice != "" {
			entryByUUID[e.IOSCoreDevice] = e
		}
		if e.AndroidSerial != "" {
			entryByUUID[e.AndroidSerial] = e
		}
	}

	var candidates []selector.Candidate
	for _, info := range liveDevices {
		e := entryByUUID[info.UUID]
		// Annotate alias from inventory.
		if info.Alias == "" && e.Alias != "" {
			info.Alias = e.Alias
		}
		isSimOrEmu := isSimulatorOrEmulator(info)
		if isSimOrEmu {
			e.Tags = h.emulatorTags(info, e.Tags)
		}
		isReserved := false
		if h.reservations != nil {
			ref := info.UUID
			if info.Alias != "" {
				ref = info.Alias
			}
			_, isReserved = h.reservations.Get(ref)
		}
		candidates = append(candidates, selector.Candidate{
			Info:       info,
			Entry:      e,
			IsSimOrEmu: isSimOrEmu,
			IsReserved: isReserved,
		})
	}
	return candidates
}

// emulatorPostureTimeout bounds the posture probe emulatorTags makes per
// emulator while building selector candidates.
const emulatorPostureTimeout = 5 * time.Second

// emulatorTags adds the tags an emulator earns from what it is rather than
// from an inventory entry (emulators rarely have one): "foldable" when it
// reports fold states, so a selector such as
// {"platform":"android","orientation_capable":true,"tags":["foldable"]}
// resolves a foldable emulator (a pool clone of a Pixel Fold-class AVD)
// and not any other emulator. Physical foldables carry the tag in their
// inventory entry. The input slice is not modified.
func (h *Handler) emulatorTags(info device.Info, tags []string) []string {
	if containsFold(tags) {
		return tags
	}
	adapter := h.android
	if !strings.EqualFold(info.Platform, "android") || adapter == nil {
		return tags
	}
	pc, ok := adapter.(device.PostureController)
	if !ok {
		return tags
	}
	ctx, cancel := context.WithTimeout(context.Background(), emulatorPostureTimeout)
	defer cancel()
	st, err := pc.Posture(ctx, info.UUID)
	if err != nil || !st.Foldable {
		return tags
	}
	return append(append([]string(nil), tags...), "foldable")
}

func containsFold(tags []string) bool {
	for _, t := range tags {
		if strings.EqualFold(t, "foldable") {
			return true
		}
	}
	return false
}

// isSimulatorOrEmulator returns true when the device's UUID or model
// suggests it is a simulator or emulator (not a physical device).
//
// Heuristics:
//   - iOS: simctl UDIDs are standard UUIDs (8-4-4-4-12 hex). Physical iOS
//     hardware UDIDs have the form XXXXXXXX-XXXXXXXXXXXXXXXX (8 then 16 hex).
//   - Android: emulator serials start with "emulator-".
func isSimulatorOrEmulator(info device.Info) bool {
	switch strings.ToLower(info.Platform) {
	case "ios":
		// Standard UUID → simulator. iOS hardware UDID has 8+16 hex groups.
		return looksLikeStandardUUID(info.UUID)
	case "android":
		return strings.HasPrefix(strings.ToLower(info.UUID), "emulator-")
	}
	return false
}

// looksLikeStandardUUID returns true when s matches the 8-4-4-4-12 hex UUID form.
func looksLikeStandardUUID(s string) bool {
	// Quick length check: 8+1+4+1+4+1+4+1+12 = 36.
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !isHexRune(c) {
			return false
		}
	}
	return true
}

func isHexRune(r rune) bool {
	return (r >= '0' && r <= '9') ||
		(r >= 'a' && r <= 'f') ||
		(r >= 'A' && r <= 'F')
}

func (h *Handler) handleReserve(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleReserveContext(context.Background(), args)
}

// handleReserveContext is reserve. ctx is the caller's: a queued caller
// that goes away leaves the queue and holds nothing.
func (h *Handler) handleReserveContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.reservations == nil {
		return toolErr("reservations not configured on this server")
	}
	owner, err := requireString(args, "owner")
	if err != nil {
		return nil, err
	}
	ttl := time.Duration(optNumber(args, "ttl_seconds")) * time.Second
	note := optString(args, "note")
	h.installLeaseHooks()
	if optString(args, "ticket") != "" {
		return h.reserveQueued(ctx, args, owner, ttl, note)
	}

	// Waiters already in the queue get any free device they accept
	// before this caller looks (first come, first served).
	h.serveQueue()
	res := h.reserveNow(ctx, args, owner, ttl, note)
	if res == nil || !res.IsError {
		return res, nil
	}
	if optNumber(args, "wait_seconds") > 0 {
		return h.reserveQueued(ctx, args, owner, ttl, note)
	}
	return res, nil
}

// reserveNow reserves without waiting.
func (h *Handler) reserveNow(ctx context.Context, args map[string]any, owner string, ttl time.Duration, note string) *mcpgo.CallToolResult {
	h.mu.Lock()
	dev, errRes := h.resolveReserveDevice(args)
	h.mu.Unlock()
	if errRes != nil {
		return errRes
	}

	// Admission (🎯T194.4): refuse a device that cannot run or is about
	// to run flat. A renewal by the current holder is never refused.
	if !optBoolArg(args, "force", false) {
		held, isHeld := h.reservations.Get(dev)
		if !isHeld || held.Owner != owner {
			if why := h.leaseRefusal(h.deviceIDForRef(dev)); why != "" {
				res, _ := toolErr("needs_setup: %s: %s. Pass force=true to reserve anyway, or wait_seconds to queue for it.", dev, why)
				return res
			}
		}
	}

	r, err := h.reservations.AcquireWith(dev, owner, ttl, note, optBoolArg(args, "allow_sleep", false))
	if err != nil {
		res, _ := toolErr("%v. Pass wait_seconds to queue for it (first come, first served).", err)
		return res
	}
	h.openRunOnReserve(ctx, dev, owner, note, args)
	res, _ := toolJSON(r)
	return res
}

// openRunOnReserve ensures a run is open for this (device, owner).
// Best-effort; the reservation is already committed.
func (h *Handler) openRunOnReserve(ctx context.Context, dev, owner, note string, args map[string]any) {
	if h.runs == nil {
		return
	}
	canonical := h.canonicalDevice(dev)
	existing, lerr := h.runs.Active(canonical, owner)
	switch {
	case lerr != nil:
		slog.Error("runs: active lookup on reserve failed",
			"device", canonical, "owner", owner, "error", lerr)
	case existing == nil:
		p := h.runOpenParams(ctx, dev, canonical, owner, note, args, true)
		if _, err := h.runs.OpenWith(p); err != nil {
			slog.Error("runs: open on reserve failed",
				"device", canonical, "owner", owner, "error", err)
		}
	case hasProvenanceArgs(args):
		p := h.runOpenParams(ctx, dev, canonical, owner, note, args, true)
		if err := h.runs.UpdateProvenance(existing.ID, p); err != nil {
			slog.Error("runs: provenance update on reserve failed",
				"run", existing.ID, "error", err)
		}
	}
}

func (h *Handler) handleRelease(args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.reservations == nil {
		return toolErr("reservations not configured on this server")
	}
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner, err := requireString(args, "owner")
	if err != nil {
		return nil, err
	}
	closeParams, err := runCloseParams(args)
	if err != nil {
		return toolErr("%v", err)
	}
	h.installLeaseHooks()
	// Someone else's live lease: refuse before touching the device.
	if held, ok := h.reservations.Get(dev); ok && held.Owner != owner && !held.IsSettling() {
		return toolErr("%v", &reservations.Conflict{Reservation: held})
	}

	canonical := h.canonicalDevice(dev)
	// From here the store holds the device as settling, and settleDevice
	// ends everything this holder left on it (recording, network
	// profile, player forward, apps, stay-awake) before anyone else gets
	// it. With no apps to stop it is quick, so the release waits for it
	// and returns with the device handed on; stopping apps can take tens
	// of seconds, so then it runs from the store observer.
	id := h.deviceIDForRef(dev)
	leftRunning := h.launched.OnDevice(id)
	var mine []string
	held := h.currentLease(dev)
	for _, b := range leftRunning {
		if held.Owner == owner && h.launched.tracked(id, b).lease().is(held) {
			mine = append(mine, b)
		}
	}
	if err := h.reservations.Release(dev, owner); err != nil {
		return toolErr("%v", err)
	}
	var notes []string
	// Wait for settling only when this release ended this owner's lease;
	// a duplicate release finds the hold of an earlier one and leaves its
	// cleanup to it.
	if hold, ok := h.reservations.Get(dev); ok && hold.IsSettling() && hold.EndedOwner == owner && len(leftRunning) == 0 {
		notes = h.settleDevice(dev)
	}

	// Close the matching run, if any. Best-effort.
	if h.runs != nil {
		if run, lerr := h.runs.Active(canonical, owner); lerr == nil && run != nil {
			if cerr := h.runs.CloseWith(run.ID, closeParams); cerr != nil {
				slog.Error("runs: close on release failed",
					"run", run.ID, "error", cerr)
			}
		}
	}
	text := fmt.Sprintf("released reservation on %s", dev)
	if len(notes) > 0 {
		text += " (" + strings.Join(notes, "; ") + ")"
	}
	if len(mine) > 0 {
		text += fmt.Sprintf("; stopping %s before handing it on, unless someone is using it", strings.Join(mine, ", "))
	}
	return toolText(text)
}

// handleNetwork applies or clears a network condition profile on a device.
// Requires an active reservation from the caller (owner field).
//
// Arguments:
//
//	device  — required; device alias or UUID.
//	owner   — required; must match the current reservation holder.
//	profile — optional; named or dynamic profile string. Mutually exclusive with clear.
//	clear   — optional bool; if true, clears any applied profile. Mutually exclusive with profile.
//
// Exactly one of profile or clear must be supplied.
func (h *Handler) handleNetwork(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner, err := requireString(args, "owner")
	if err != nil {
		return nil, err
	}

	profileName := optString(args, "profile")
	clearFlag, _ := args["clear"].(bool)

	if profileName == "" && !clearFlag {
		return toolErr("network: supply either profile=<name> or clear=true")
	}
	if profileName != "" && clearFlag {
		return toolErr("network: profile and clear are mutually exclusive")
	}

	// Resolve + authorize under h.mu, but do not hold it across device I/O
	// (ApplyNetwork / ClearNetwork) — a wedged network op must not stall
	// unrelated tools (🎯T99.2).
	h.mu.Lock()
	if res := h.authorize(dev, owner); res != nil {
		h.mu.Unlock()
		return res, nil
	}
	adapter, _, id, err := h.resolveAdapter(dev)
	if err != nil {
		h.mu.Unlock()
		return toolErr("%v", err)
	}
	h.mu.Unlock()

	if clearFlag {
		if err := adapter.ClearNetwork(id); err != nil {
			return toolErr("clear network on %s: %v", dev, err)
		}
		h.mu.Lock()
		delete(h.networkByDevice, dev)
		h.mu.Unlock()
		return toolText(fmt.Sprintf("network conditions cleared on %s", dev))
	}

	// Apply profile.
	p, err := network.Parse(profileName)
	if err != nil {
		return toolErr("%v", err)
	}

	if applyErr := adapter.ApplyNetwork(id, p); applyErr != nil {
		return toolErr("apply network %q on %s: %v", profileName, dev, applyErr)
	}

	h.mu.Lock()
	h.networkByDevice[dev] = appliedNetwork{profile: p, owner: owner}
	h.mu.Unlock()
	return toolText(fmt.Sprintf("network profile %q applied on %s", profileName, dev))
}

func (h *Handler) handleRenew(args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.reservations == nil {
		return toolErr("reservations not configured on this server")
	}
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner, err := requireString(args, "owner")
	if err != nil {
		return nil, err
	}
	ttl := time.Duration(optNumber(args, "ttl_seconds")) * time.Second
	r, err := h.reservations.Renew(dev, owner, ttl)
	if err != nil {
		return toolErr("%v", err)
	}
	return toolJSON(r)
}

func (h *Handler) handleReservations(_ map[string]any) (*mcpgo.CallToolResult, error) {
	if h.reservations == nil {
		return toolJSON([]reservations.Reservation{})
	}
	return toolJSON(h.reservations.List())
}

// reservationGatedVerbs lists exactly the verbs whose handlers call
// authorize() — the device-state-mutating surface a foreign reservation
// blocks. Observational verbs (screenshot, record_*, logs, state reads)
// never consult reservations — standing policy, do not "fix". Keep this
// list in sync with the h.authorize call sites (tools.go,
// android_control.go requireOSControlCap, launch_player.go).
var reservationGatedVerbs = []string{
	"deploy_app",
	"input_swipe",
	"input_tap",
	"system_alert_tap",
	"input_key",
	"input_text",
	"ui_tap",
	"notification_shade",
	"notification_tap_first",
	"install_app",
	"launch_app",
	"launch_player",
	"network",
	"perf_fps",
	"port_forward_list",
	"port_forward_start",
	"port_forward_stop",
	"rotate",
	"terminate_app",
	"uninstall_app",
	"wifi_reconnect",
}

// reservationPolicy is the one-line statement of the gating policy,
// surfaced verbatim by reservation_status and help("reservations").
const reservationPolicy = "reservations gate device-state-mutating verbs only; " +
	"observational verbs (screenshot, record_*, logs, state reads) always succeed"

// handleReservationStatus reports reservation observability for one
// device (🎯T116): whether it is held, by whom, whether the calling
// owner currently holds it (and so would pass authorize()), and which
// verbs a foreign hold gates. Read-only; never gated itself.
func (h *Handler) handleReservationStatus(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return toolErr("reservation_status: %v", err)
	}
	owner := optString(args, "owner")

	out := map[string]any{
		"device":       dev,
		"caller_owner": owner,
		"reserved":     false,
		"caller_holds": false,
		"would_gate":   false,
		"gated_verbs":  reservationGatedVerbs,
		"policy":       reservationPolicy,
	}
	if h.reservations == nil {
		out["note"] = "reservations not configured on this server — nothing is gated"
		return toolJSON(out)
	}
	r, ok := h.reservations.Get(dev)
	if !ok {
		return toolJSON(out)
	}
	out["reserved"] = true
	out["holder"] = r.Owner
	out["expires_at"] = r.ExpiresAt.Format(time.RFC3339)
	if r.Note != "" {
		out["note"] = r.Note
	}
	out["caller_holds"] = owner != "" && r.Owner == owner
	out["would_gate"] = r.Owner != owner
	return toolJSON(out)
}

// --- run-artefact tools --------------------------------------------

func (h *Handler) handleRunsList(_ map[string]any) (*mcpgo.CallToolResult, error) {
	if h.runs == nil {
		return toolJSON([]runs.Run{})
	}
	list, err := h.runs.List()
	if err != nil {
		return toolErr("%v", err)
	}
	if list == nil {
		list = []runs.Run{}
	}
	return toolJSON(list)
}

func (h *Handler) handleRunsShow(args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.runs == nil {
		return toolErr("runs store not configured on this server")
	}
	id, err := requireString(args, "run_id")
	if err != nil {
		return nil, err
	}
	r, err := h.runs.Get(id)
	if err != nil {
		return toolErr("%v", err)
	}
	return toolJSON(r)
}

// optNumber extracts a float64-coerced integer-ish value. MCP
// arguments arrive as map[string]any where JSON numbers decode to
// float64; we cast to int64 seconds for time.Duration.
func optNumber(args map[string]any, key string) int64 {
	switch v := args[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

// resolveAdapter maps a user-provided device reference (alias or raw UUID)
// to the platform adapter, the platform name ("ios" | "android"), and the
// platform-specific identifier it expects. Raw identifiers not in the
// inventory are classified by format (iOS UDID vs. Android serial) via
// inventory.ClassifyRaw.
func (h *Handler) resolveAdapter(ref string) (device.Adapter, string, string, error) {
	entry, ok, err := h.inventory.Resolve(ref)
	if err != nil {
		// One entry's alias is another's hardware id: the reference
		// names two devices, and acting on either would be a guess.
		return nil, "", "", err
	}
	if !ok && h.sim != nil && h.isSimulator(ref) {
		// A leased or booted simulator: simctl, not go-ios (🎯T188).
		h.touchSim(ref)
		return h.sim, "ios", ref, nil
	}
	if !ok {
		classified := inventory.ClassifyRaw(ref)
		if classified.Platform == "android" {
			return h.resolveUninventoried(ref)
		}
		return h.ios, "ios", ref, nil
	}
	switch entry.Platform {
	case "ios":
		id := entry.IOSUUID
		if id == "" {
			id = entry.IOSCoreDevice
		}
		return h.ios, "ios", id, nil
	case "android":
		if entry.AndroidSerial != "" && !inventory.StableAndroidID(entry.AndroidSerial) {
			return nil, "", "", fmt.Errorf("inventory entry %q uses a wireless address; set its Android hardware serial and connect USB once", ref)
		}
		return h.android, "android", entry.AndroidSerial, nil
	case "desktop":
		// The executable path is the desktop "device id" (🎯T85).
		return h.desktop, "desktop", entry.ExecutablePath, nil
	default:
		return nil, "", "", fmt.Errorf("inventory entry %q has unknown platform %q", ref, entry.Platform)
	}
}

// connectedListTimeout bounds the connected-device census on an inventory
// miss; resolveAdapter callers hold h.mu.
var connectedListTimeout = 4 * time.Second

// resolveUninventoried resolves a ref that is neither an inventory entry nor
// an iOS identifier (🎯T176). It used to be handed to adb unconditionally,
// so a daemon with a fresh SPYDER_DATA_DIR ran `adb reverse` for an iPhone
// named by alias. Now: an adb transport address (emulator-N, host:port) →
// Android; a connected adb serial → Android; a connected iOS device whose
// name (or UDID) matches → iOS; anything else is refused.
func (h *Handler) resolveUninventoried(ref string) (device.Adapter, string, string, error) {
	if isADBTransportAddress(ref) {
		return h.android, "android", ref, nil
	}
	if h.android != nil {
		for _, d := range listWithTimeout(h.android, connectedListTimeout) {
			if d.UUID == ref {
				return h.android, "android", ref, nil
			}
		}
	}
	if h.ios != nil {
		want := strings.ReplaceAll(ref, "-", "")
		for _, d := range listWithTimeout(h.ios, connectedListTimeout) {
			if strings.EqualFold(strings.TrimSpace(d.Name), strings.TrimSpace(ref)) ||
				strings.EqualFold(strings.ReplaceAll(d.UUID, "-", ""), want) {
				return h.ios, "ios", d.UUID, nil
			}
		}
	}
	return nil, "", "", fmt.Errorf("unknown device %q: not an inventory alias (%s), a connected iOS device name, or a connected adb serial", ref, paths.InventoryPath())
}

// isADBTransportAddress matches adb serials that may legitimately be absent
// from `adb devices` until adb connects: emulators and TCP transports.
func isADBTransportAddress(ref string) bool {
	if strings.HasPrefix(ref, "emulator-") {
		return true
	}
	if appchannel.IsDialInDevice(ref) {
		return false // tailnet:<node> would otherwise parse as host:port
	}
	host, port, err := net.SplitHostPort(ref)
	if err != nil || host == "" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n <= 65535
}

func listWithTimeout(a device.Adapter, d time.Duration) []device.Info {
	ch := make(chan []device.Info, 1)
	go func() {
		// Callers only match ids and names. Reading an Android phone's
		// model and version for that wakes it over Wi-Fi, and the idle
		// sweep asks every minute while a stale launch record lingers.
		if an, ok := a.(*device.AndroidAdapter); ok {
			infos, _ := an.ListUnread(func(string) bool { return true })
			ch <- infos
			return
		}
		infos, _ := a.List()
		ch <- infos
	}()
	select {
	case infos := <-ch:
		return infos
	case <-time.After(d):
		return nil
	}
}

// --------------------------------------------------------------------------
// iOS simulator tools
// --------------------------------------------------------------------------

// handleSimList lists all iOS simulators known to simctl, optionally
// filtered by state ("Booted", "Shutdown", etc.). Also includes
// available device types and runtimes when requested.
func (h *Handler) handleSimList(args map[string]any) (*mcpgo.CallToolResult, error) {
	state := optString(args, "state")
	devices, err := simemu.SimList()
	if err != nil {
		return toolErr("sim_list: %v", err)
	}
	if state != "" {
		filtered := devices[:0]
		for _, d := range devices {
			if d.State == state {
				filtered = append(filtered, d)
			}
		}
		devices = filtered
	}
	if devices == nil {
		devices = []simemu.SimDevice{}
	}
	return toolJSON(devices)
}

func (h *Handler) handleSimCreate(args map[string]any) (*mcpgo.CallToolResult, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return nil, err
	}
	deviceTypeID, err := requireString(args, "device_type_id")
	if err != nil {
		return nil, err
	}
	runtimeID, err := requireString(args, "runtime_id")
	if err != nil {
		return nil, err
	}
	udid, err := simemu.SimCreate(name, deviceTypeID, runtimeID)
	if err != nil {
		return toolErr("sim_create: %v", err)
	}
	return toolJSON(map[string]string{"udid": udid, "name": name})
}

func (h *Handler) handleSimBoot(args map[string]any) (*mcpgo.CallToolResult, error) {
	udid, err := requireString(args, "udid")
	if err != nil {
		return nil, err
	}
	if err := simemu.SimBoot(udid); err != nil {
		return toolErr("sim_boot: %v", err)
	}
	return toolText(fmt.Sprintf("simulator %s booted", udid))
}

func (h *Handler) handleSimShutdown(args map[string]any) (*mcpgo.CallToolResult, error) {
	udid, err := requireString(args, "udid")
	if err != nil {
		return nil, err
	}
	if err := simemu.SimShutdown(udid); err != nil {
		return toolErr("sim_shutdown: %v", err)
	}
	return toolText(fmt.Sprintf("simulator %s shut down", udid))
}

func (h *Handler) handleSimDelete(args map[string]any) (*mcpgo.CallToolResult, error) {
	udid, err := requireString(args, "udid")
	if err != nil {
		return nil, err
	}
	if err := simemu.SimDelete(udid); err != nil {
		return toolErr("sim_delete: %v", err)
	}
	return toolText(fmt.Sprintf("simulator %s deleted", udid))
}

// --------------------------------------------------------------------------
// Android emulator tools
// --------------------------------------------------------------------------

func (h *Handler) handleEmuList(_ map[string]any) (*mcpgo.CallToolResult, error) {
	avds, err := simemu.AVDList()
	if err != nil {
		return toolErr("emu_list: %v", err)
	}
	if avds == nil {
		avds = []simemu.AVD{}
	}
	return toolJSON(avds)
}

func (h *Handler) handleEmuCreate(args map[string]any) (*mcpgo.CallToolResult, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return nil, err
	}
	systemImage, err := requireString(args, "system_image")
	if err != nil {
		return nil, err
	}
	deviceProfile, err := requireString(args, "device_profile")
	if err != nil {
		return nil, err
	}
	if err := simemu.AVDCreate(name, systemImage, deviceProfile); err != nil {
		return toolErr("emu_create: %v", err)
	}
	return toolText(fmt.Sprintf("AVD %q created", name))
}

// emuFuncs are the emulator operations emu_boot and emu_shutdown use;
// tests replace them so no emulator is ever started or stopped.
type emuFuncs struct {
	boot     func(name string) (string, int, error)
	avdName  func(serial string) string
	shutdown func(serial string) error
}

func (h *Handler) emuOps() emuFuncs {
	if h.emu != nil {
		return *h.emu
	}
	return emuFuncs{boot: simemu.AVDBootPID, avdName: simemu.AVDNameForSerial, shutdown: simemu.AVDShutdown}
}

func (h *Handler) handleEmuBoot(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleEmuBootContext(context.Background(), args)
}

// handleEmuBootContext starts the emulator and, when simulator leases
// are configured, records who started it (🎯T307). The record is
// descriptive; the idle-halt watcher (🎯T308) reads it to say who
// started an emulator it halts.
func (h *Handler) handleEmuBootContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return nil, err
	}
	msg, pid, err := h.emuOps().boot(name)
	if err != nil {
		return toolErr("emu_boot: %v", err)
	}
	h.mu.Lock()
	m := h.simLeases
	h.mu.Unlock()
	if m != nil {
		owner := optString(args, "owner")
		if owner == "" {
			owner = "unknown"
		}
		m.RecordEmulatorBoot(simlease.EmulatorBoot{
			AVD: name, PID: pid, Owner: owner, Project: optString(args, "project"),
			Requester: requester.Resolve(ctx, h.requesterHost()),
		})
	}
	return toolText(msg)
}

func (h *Handler) handleEmuShutdown(args map[string]any) (*mcpgo.CallToolResult, error) {
	serial, err := requireString(args, "serial")
	if err != nil {
		return nil, err
	}
	// Ask the emulator which AVD it is before it goes, to drop its boot
	// record; if that fails the record is dropped when its pid is gone.
	avd := h.emuOps().avdName(serial)
	if err := h.emuOps().shutdown(serial); err != nil {
		return toolErr("emu_shutdown: %v", err)
	}
	h.mu.Lock()
	m := h.simLeases
	h.mu.Unlock()
	if m != nil && avd != "" {
		m.ForgetEmulator(avd)
	}
	return toolText(fmt.Sprintf("emulator %s shut down", serial))
}

func (h *Handler) handleEmuDelete(args map[string]any) (*mcpgo.CallToolResult, error) {
	name, err := requireString(args, "name")
	if err != nil {
		return nil, err
	}
	if err := simemu.AVDDelete(name); err != nil {
		return toolErr("emu_delete: %v", err)
	}
	return toolText(fmt.Sprintf("AVD %q deleted", name))
}

func (h *Handler) handleRotate(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	orientation, err := requireString(args, "orientation")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")

	h.mu.Lock()
	defer h.mu.Unlock()

	if res := h.authorize(dev, owner); res != nil {
		return res, nil
	}
	adapter, _, id, err := h.resolveAdapter(dev)
	if err != nil {
		return toolErr("%v", err)
	}
	if err := adapter.Rotate(id, orientation); err != nil {
		return toolErr("rotate %s on %s: %v", orientation, dev, err)
	}
	return toolText(fmt.Sprintf("rotated %s to %s", dev, orientation))
}

// handleCrashes fetches crash reports from a device. Read-only; not
// reservation-gated (same pattern as device_state). Optionally archives
// reports into the active run when an owner is provided.
func (h *Handler) handleCrashes(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")

	sinceArg := optString(args, "since")
	process := optString(args, "process")
	bundleArg := optString(args, "bundle_id")
	if process != "" && bundleArg != "" {
		return toolErr("process and bundle_id are mutually exclusive — pass one or the other")
	}
	if sinceArg == "launch" && bundleArg == "" {
		return toolErr("since=launch requires bundle_id")
	}

	var since time.Time
	if sinceArg != "" && sinceArg != "launch" {
		t, err := parseTimeArg(sinceArg)
		if err != nil {
			return toolErr("since: %v", err)
		}
		since = t
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	adapter, _, id, err := h.resolveAdapter(dev)
	if err != nil {
		return toolErr("%v", err)
	}

	if bundleArg != "" {
		exe, installed, rerr := adapter.ResolveExecutable(id, bundleArg)
		if rerr != nil {
			return toolErr("bundle_id %s on %s: %v", bundleArg, dev, rerr)
		}
		if !installed {
			return toolErr("bundle_id %s not installed on %s", bundleArg, dev)
		}
		process = exe
	}

	if sinceArg == "launch" {
		t, ok := h.launchTimes[launchKey{deviceID: id, bundleID: bundleArg}]
		if !ok {
			return toolErr("since=launch: no launch_app call recorded for %s on %s in this daemon's lifetime", bundleArg, dev)
		}
		since = t
	}

	reports, err := adapter.Crashes(id, since, process)
	if err != nil {
		return toolErr("crashes on %s: %v", dev, err)
	}

	// Optionally archive each pulled .ips report into the active run.
	if h.runs != nil && owner != "" {
		for _, r := range reports {
			if r.Raw == "" {
				continue
			}
			h.archiveArtefact(dev, owner, "crashes", "application/x-apple-crashreport", ".ips", []byte(r.Raw))
		}
	}

	return toolJSON(reports)
}

// --- recording tools ---------------------------------------------------

// handleRecordStart begins a screen recording on the device. The recording
// runs asynchronously; the caller must invoke record_stop to finalise.
func (h *Handler) handleRecordStart(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")

	h.mu.Lock()
	defer h.mu.Unlock()

	adapter, _, id, err := h.resolveAdapter(dev)
	if err != nil {
		return toolErr("%v", err)
	}

	canonical := h.canonicalDevice(dev)

	// Conflict check: only one active recorder per device.
	if existing := h.recordings.ForDevice(canonical); existing != nil {
		return toolErr("record_start: device %q is already being recorded by owner %q — call record_stop first", dev, existing.Owner)
	}

	// Build output path in the temp/run dir.
	dir := h.runsBaseDir
	if dir == "" {
		dir = os.TempDir()
	}
	ts := time.Now().UTC().Format("20060102-150405")
	dest := filepath.Join(dir, fmt.Sprintf("recording-%s-%s.mp4", sanitizeFilename(canonical), ts))

	stopFn, pid, err := adapter.StartRecording(id, dest)
	if err != nil {
		return toolErr("record_start on %s: %v", dev, err)
	}

	doneCh := make(chan struct{})
	wrappedStop := func() error {
		defer close(doneCh)
		return stopFn()
	}

	if _, err := h.recordings.Start(canonical, owner, dest, wrappedStop, doneCh); err != nil {
		// Should not happen because we checked ForDevice above, but be safe.
		return toolErr("record_start: %v", err)
	}

	slog.Info("recording started", "device", canonical, "owner", owner, "pid", pid, "dest", dest)
	return toolText(fmt.Sprintf("recording started on %s (pid %d); call record_stop to finalise → %s", dev, pid, dest))
}

// handleRecordStop signals the active recorder to stop, waits for the
// mp4 to be finalised, and returns the output path.
func (h *Handler) handleRecordStop(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")

	h.mu.Lock()

	canonical := h.canonicalDevice(dev)

	// Only the session that started the recording may stop it.
	if active := h.recordings.ForDevice(canonical); active != nil && active.Owner != owner {
		h.mu.Unlock()
		return toolErr("record_stop on %s: recording is owned by %q; pass owner=%q to stop it", dev, active.Owner, active.Owner)
	}

	session, stopErr := h.recordings.Stop(canonical)
	h.mu.Unlock()

	if stopErr != nil {
		return toolErr("record_stop on %s: %v", dev, stopErr)
	}

	// Wait for the subprocess to exit and the file to be written.
	select {
	case <-session.Done():
	case <-time.After(device.RecordStopBudget):
		return toolErr("record_stop on %s: timed out waiting for recorder to exit", dev)
	}

	slog.Info("recording stopped", "device", canonical, "output", session.OutputPath)
	return toolText(fmt.Sprintf("recording saved to %s", session.OutputPath))
}

// stopRecordingForOwner stops any active recording on device owned by owner.
// Called from handleRelease to clean up before releasing the reservation.
// Best-effort: errors are logged but not returned.
func (h *Handler) stopRecordingForOwner(canonical, owner string) {
	session := h.recordings.ForDevice(canonical)
	if session == nil || session.Owner != owner {
		return
	}
	s, err := h.recordings.Stop(canonical)
	if err != nil {
		slog.Error("recording cleanup on release failed", "device", canonical, "owner", owner, "error", err)
		return
	}
	// Wait briefly for clean shutdown.
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		slog.Error("recording cleanup timed out", "device", canonical, "owner", owner)
	}
}

// sanitizeFilename replaces characters that are unsafe in file names.
func sanitizeFilename(s string) string {
	out := make([]byte, len(s))
	for i := range len(s) {
		c := s[i]
		if c == '/' || c == '\\' || c == ':' || c == '*' || c == '?' || c == '"' || c == '<' || c == '>' || c == '|' {
			out[i] = '_'
		} else {
			out[i] = c
		}
	}
	return string(out)
}

// Compile-time check: recording.IsConflict must be callable.
var _ = recording.IsConflict

// resolveOutputPath expands a leading ~ and makes the path absolute.
// Unlike validateAppPath the destination need not exist and ".." is
// permitted: the caller is explicitly choosing where to save, so there
// is no intended directory to escape. Parent directories are created at
// write time by writeOutputFile.
func resolveOutputPath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expanding ~: %w", err)
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving path %q: %w", path, err)
	}
	return abs, nil
}

// writeOutputFile writes data to an absolute path, creating any missing
// parent directories. What it writes is a device's screen or an app's
// frame, which can show anything the owner was looking at, so the file
// and the directories it creates are the owner's alone (0o600, 0o700). A
// file or directory that already exists keeps its mode.
func writeOutputFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating directory: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("writing %q: %w", path, err)
	}
	return nil
}

// validateAppPath rejects paths with ".." traversal components and
// paths that do not exist. Returns the cleaned absolute path.
func validateAppPath(path string) (string, error) {
	if strings.Contains(path, "..") {
		return "", fmt.Errorf("path must not contain '..': %q", path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving path: %w", err)
	}
	if _, err := os.Stat(abs); err != nil {
		return "", fmt.Errorf("path does not exist: %q", abs)
	}
	return abs, nil
}

func (h *Handler) handleInstallApp(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleInstallAppContext(device.WithInteractive(context.Background()), args)
}

func (h *Handler) handleInstallAppContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	path, err := requireString(args, "path")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")

	path, err = validateAppPath(path)
	if err != nil {
		return toolErr("%v", err)
	}
	parts, err := validateParts(optStringList(args, "parts"))
	if err != nil {
		return toolErr("%v", err)
	}

	h.mu.Lock()

	if res := h.authorize(dev, owner); res != nil {
		h.mu.Unlock()
		return res, nil
	}
	adapter, _, id, err := h.resolveArgs(args, dev)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	if optBoolArg(args, "allow_downgrade", false) {
		ctx = device.WithAPKDowngrade(ctx)
	}
	installed, err := h.installOn(ctx, &installArgs{Adapter: adapter, ID: id, Path: path, Parts: parts})
	if err != nil {
		return toolErr("install_app on %s: %v", dev, err)
	}
	return toolText(fmt.Sprintf("installed %s on %s", strings.Join(installed, ", "), dev))
}

func (h *Handler) handleUninstallApp(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	bundleID, err := requireString(args, "bundle_id")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")

	h.mu.Lock()

	if res := h.authorize(dev, owner); res != nil {
		h.mu.Unlock()
		return res, nil
	}
	adapter, _, id, err := h.resolveArgs(args, dev)
	h.mu.Unlock()
	if err != nil {
		return toolErr("%v", err)
	}
	if err := adapter.UninstallApp(id, bundleID); err != nil {
		return toolErr("uninstall_app on %s: %v", dev, err)
	}
	return toolText(fmt.Sprintf("uninstalled %s from %s", bundleID, dev))
}

// deployResult is the JSON payload returned by deploy_app on success
// (🎯T121). Replaced reports whether the install overwrote a build that
// was already on the device. SessionID/ChannelPort are populated when
// the app dials back and completes the app-channel handshake within the
// post-launch wait, so scripts can branch without a second
// app_channel_list call.
type deployResult struct {
	BundleID string `json:"bundle_id"`
	PID      int    `json:"pid"`
	Replaced bool   `json:"replaced"`
	// Parts lists everything installed: the app artifact, then each
	// OBB as its device path (🎯T197).
	Parts       []string `json:"parts,omitempty"`
	SessionID   string   `json:"session_id,omitempty"`
	ChannelPort int      `json:"channel_port,omitempty"`
	launchedAt  time.Time
	pidErr      error
}

// handleDeployApp is the public deploy_app tool. It refuses the spyder stream
// player package — that must go through launch_player so STREAM_ADDR / server
// name are injected (plain deploy leaves the glass with no relay address).
func (h *Handler) handleDeployApp(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.deployApp(args, false /*allowPlayer*/)
}

// deployApp runs terminate → install → launch → verify-pid, then waits
// briefly for the app-channel handshake so the result can carry the
// session id (🎯T121). allowPlayer is true only for launch_player's
// internal call — the player doesn't use the app channel, so that path
// skips the session wait.
func (h *Handler) deployApp(args map[string]any, allowPlayer bool) (*mcpgo.CallToolResult, error) {
	return h.deployAppContext(device.WithInteractive(context.Background()), args, allowPlayer)
}

func (h *Handler) deployAppContext(ctx context.Context, args map[string]any, allowPlayer bool) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	path, err := requireString(args, "path")
	if err != nil {
		return nil, err
	}
	bundleID := optString(args, "bundle_id")
	owner := optString(args, "owner")
	env := optStringMap(args, "env")

	path, err = validateAppPath(path)
	if err != nil {
		return toolErr("%v", err)
	}
	parts, err := validateParts(optStringList(args, "parts"))
	if err != nil {
		return toolErr("%v", err)
	}

	out, deviceID, errRes := h.deployAppLockedContext(ctx, args, dev, path, parts, bundleID, owner, env, allowPlayer)
	if errRes != nil {
		return errRes, nil
	}
	if !allowPlayer {
		wait := postLaunchSessionWait
		if out.pidErr != nil && wait < 5*time.Second {
			wait = 5 * time.Second
		}
		if s, ok := h.waitForChannelSessionContext(ctx, appchannel.AppKey{DeviceID: deviceID, BundleID: out.BundleID}, out.launchedAt, wait); ok {
			out.SessionID = s.ID
			out.ChannelPort = s.Port
		}
		if ctx.Err() != nil {
			return toolErr("deploy_app cancelled: %v", ctx.Err())
		}
		if out.pidErr != nil && out.SessionID == "" {
			return toolErr("deploy_app: verify pid for %s on %s: %v; no fresh app-channel session connected", out.BundleID, dev, out.pidErr)
		}
	}
	return toolJSON(out)
}

// deployAppLocked resolves/authorizes under h.mu, then runs the provider
// pipeline without blocking unrelated devices on the shared state lock.
func (h *Handler) deployAppLocked(dev, path, bundleID, owner string, env map[string]string, allowPlayer bool) (deployResult, string, *mcpgo.CallToolResult) {
	return h.deployAppLockedContext(device.WithInteractive(context.Background()), nil, dev, path, nil, bundleID, owner, env, allowPlayer)
}

// args is the verb's argument map when there is one: inside the device's
// gate it carries the resolution the gate was taken for (resolveArgs).
func (h *Handler) deployAppLockedContext(ctx context.Context, args map[string]any, dev, path string, parts []string, bundleID, owner string, env map[string]string, allowPlayer bool) (deployResult, string, *mcpgo.CallToolResult) {
	h.mu.Lock()

	fail := func(format string, a ...any) (deployResult, string, *mcpgo.CallToolResult) {
		res, _ := toolErr(format, a...)
		return deployResult{}, "", res
	}

	if res := h.authorize(dev, owner); res != nil {
		h.mu.Unlock()
		return deployResult{}, "", res
	}
	adapter, platform, id, err := h.resolveArgs(args, dev)
	h.mu.Unlock()
	if err != nil {
		return fail("%v", err)
	}

	// Derive bundle id from the path if not supplied.
	if bundleID == "" {
		var deriveErr error
		bundleID, deriveErr = deriveBundleID(platform, path)
		if deriveErr != nil {
			return fail("cannot derive bundle_id from %q: %v — pass --bundle-id explicitly", path, deriveErr)
		}
	}

	if !allowPlayer && isSpyderPlayerTarget(bundleID, path) {
		return fail(
			"deploy_app: refusing the spyder stream player (%s) — use launch_player "+
				"or `spyder launch-player <device> [--server NAME]` so STREAM_ADDR and "+
				"server name are injected; plain deploy leaves the glass with no relay address",
			bundleID)
	}

	if optBoolArg(args, "allow_downgrade", false) {
		ctx = device.WithAPKDowngrade(ctx)
	}
	install := &installArgs{Adapter: adapter, ID: id, Path: path, BundleID: bundleID, Parts: parts}
	check, err := androidInstallCheck(ctx, install)
	if err == nil && check != nil {
		err = check(ctx)
		install.APKCheck = check
	}
	if err != nil {
		return fail("deploy_app: %v", err)
	}

	// replaced: best-effort pre-install presence check (🎯T121). A
	// ListApps failure must not fail the deploy — it only degrades the
	// replaced signal to false.
	replaced := false
	if apps, listErr := device.ListAppsContext(ctx, adapter, id); listErr == nil {
		for _, app := range apps {
			if app.BundleID == bundleID {
				replaced = true
				break
			}
		}
	}

	// Step 1: prefer a clean app-channel quit (flush → quit) so the process
	// can run destructors (Audio, GPU) and exit 0. Hard terminate is only a
	// backstop — SIGKILL mid-frame was showing up as yourworld SIGABRT
	// crash reports during redeploy.
	h.softQuitRunningAppContext(ctx, id, bundleID)
	h.waitUntilNotRunningContext(ctx, adapter, id, bundleID, 2*time.Second)
	if termErr := device.TerminateAppContext(ctx, adapter, id, bundleID); termErr != nil {
		switch {
		case errors.Is(termErr, device.ErrStillRunning), device.PIDUnknown(termErr, 0):
			// An install replaces a running app, and the new pid is
			// verified below: a launcher or keyboard that restarts as
			// soon as it is stopped can still be deployed.
			slog.Warn("deploy_app: app survived the stop; installing over it", "device", id, "bundle", bundleID, "error", termErr)
		case !isNotRunningError(termErr):
			return fail("deploy_app: terminate %s on %s: %v", bundleID, dev, termErr)
		}
	}

	if err := ctx.Err(); err != nil {
		return fail("deploy_app cancelled: %v", err)
	}
	// Step 2: install (fail fast on error).
	installed, err := h.installOn(ctx, install)
	if err != nil {
		return fail("deploy_app: install %s on %s: %v", filepath.Base(path), dev, err)
	}

	if err := ctx.Err(); err != nil {
		return fail("deploy_app cancelled: %v", err)
	}
	// Step 3: launch.
	env, err = h.ensureAppChannelEnv(ctx, env, platform, id, bundleID)
	if err != nil {
		return fail("deploy_app: launch %s on %s: %v", bundleID, dev, err)
	}
	if err := ctx.Err(); err != nil {
		return fail("deploy_app cancelled: %v", err)
	}
	grantPlayerPermissions(ctx, adapter, id, bundleID)
	launchedAt := time.Now()
	if err := device.LaunchAppContext(ctx, adapter, id, bundleID, env); err != nil {
		return fail("deploy_app: launch %s on %s: %v", bundleID, dev, err)
	}

	// Step 4: verify new PID. Android (and cold iOS launches) can take a
	// beat after am start / appservice launch before pidof / ListProcesses
	// sees the process — poll briefly so deploy does not false-fail.
	pid, err := waitForAppPIDContext(ctx, adapter, id, bundleID, 3*time.Second)
	if err != nil {
		if allowPlayer {
			return fail("deploy_app: verify pid for %s on %s: %v", bundleID, dev, err)
		}
		return deployResult{BundleID: bundleID, Replaced: replaced, Parts: installed, launchedAt: launchedAt, pidErr: err}, id, nil
	}

	return deployResult{BundleID: bundleID, PID: pid, Replaced: replaced, Parts: installed, launchedAt: launchedAt}, id, nil
}

// isSpyderPlayerTarget reports whether a deploy targets the stream glass
// (com.spyder.player and orientation variants, or known player artifact paths).
func isSpyderPlayerTarget(bundleID, path string) bool {
	if bundleID == playerBundleID || strings.HasPrefix(bundleID, playerBundleID+".") {
		return true
	}
	base := filepath.Base(path)
	switch base {
	case "Player.app", "PlayerLand.app", "PlayerPort.app":
		return true
	}
	// Android debug/release APKs under the player tree.
	if strings.HasSuffix(base, ".apk") {
		norm := filepath.ToSlash(path)
		if strings.Contains(norm, "/player/android/") ||
			strings.Contains(norm, "/player/android") {
			return true
		}
	}
	return false
}

// waitForAppPID polls adapter.AppPID until a positive pid appears or
// deadline elapses. Returns the last error if still not running.
func waitForAppPID(adapter device.Adapter, id, bundleID string, timeout time.Duration) (int, error) {
	return waitForAppPIDContext(context.Background(), adapter, id, bundleID, timeout)
}

func waitForAppPIDContext(ctx context.Context, adapter device.Adapter, id, bundleID string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	var last error
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		pid, err := device.AppPIDContext(ctx, adapter, id, bundleID)
		if err == nil && pid > 0 {
			return pid, nil
		}
		last = err
		if time.Now().After(deadline) {
			if last == nil {
				last = fmt.Errorf("app not running: %s", bundleID)
			}
			return 0, last
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// softQuitRunningApp asks a live app-channel session to flush + quit so the
// process can tear down cleanly (SDL_QUIT → exit 0). Best-effort: any failure
// is ignored; the caller must still hard-terminate as a backstop.
func (h *Handler) softQuitRunningApp(deviceID, bundleID string) {
	h.softQuitRunningAppContext(context.Background(), deviceID, bundleID)
}

func (h *Handler) softQuitRunningAppContext(ctx context.Context, deviceID, bundleID string) {
	if h.appChannel == nil || deviceID == "" || bundleID == "" {
		return
	}
	l, ok := h.appChannel.LookupKeyed(appchannel.AppKey{DeviceID: deviceID, BundleID: bundleID})
	if !ok {
		return
	}
	var s *appchannel.Session
	for _, sess := range l.Sessions() {
		if sess.HelloInfo() != nil {
			s = sess
			break
		}
	}
	if s == nil || !s.Supports(appchannel.MethodQuit) {
		return
	}
	if s.Supports(appchannel.MethodFlush) {
		_, _ = s.Call(ctx, appchannel.MethodFlush, nil, 2*time.Second)
	}
	_, _ = s.Call(ctx, appchannel.MethodQuit, nil, 3*time.Second)
}

// waitUntilNotRunning polls AppPID until the process is gone or timeout.
func (h *Handler) waitUntilNotRunning(adapter device.Adapter, deviceID, bundleID string, timeout time.Duration) {
	_ = h.waitUntilNotRunningContext(context.Background(), adapter, deviceID, bundleID, timeout)
}

func (h *Handler) waitUntilNotRunningContext(ctx context.Context, adapter device.Adapter, deviceID, bundleID string, timeout time.Duration) error {
	if adapter == nil || timeout <= 0 {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := device.AppPIDContext(ctx, adapter, deviceID, bundleID); err != nil {
			return nil
		}
		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// isNotRunningError returns true for "app not running" / "not installed"
// errors from TerminateApp. These are safe to ignore during a deploy.
// appGone reports that a pid lookup or terminate found no running
// process, in any adapter's wording.
// appGone reports whether err is an adapter's "this app is not running"
// answer: "app not running: <bundle>" (iOS, Android, desktop) or
// "<bundle> is not running" (simulator). It is deliberately narrow so a
// real failure that merely mentions "not running" (a tunnel, a runner)
// still fails.
func appGone(err error, bundleID string) bool {
	return !device.PIDUnknown(err, 0) && appReadsGone(err, bundleID)
}

// appReadsGone is appGone's wording test alone, for a caller that holds
// the PID and asks device.PIDUnknown about that process.
func appReadsGone(err error, bundleID string) bool {
	// A stop that was sent and not confirmed, and a probe that failed,
	// may both carry those words.
	if err == nil || errors.Is(err, device.ErrStillRunning) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "app not running") || strings.Contains(msg, bundleID+" is not running")
}

func isNotRunningError(err error) bool {
	if err == nil || errors.Is(err, device.ErrStillRunning) || device.PIDUnknown(err, 0) {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "not running") ||
		strings.Contains(s, "app not running") ||
		strings.Contains(s, "not installed") ||
		strings.Contains(s, "not found")
}

// deriveBundleID extracts the CFBundleIdentifier from an iOS .app bundle's
// Info.plist, or the package name from an Android .apk via aapt (with a
// --bundle-id fallback message when aapt is absent).
func deriveBundleID(platform, path string) (string, error) {
	switch platform {
	case "ios":
		return iosBundleIDFromApp(path)
	case "android":
		return androidBundleIDFromAPK(path)
	default:
		return "", fmt.Errorf("unsupported platform %q", platform)
	}
}

// iosBundleIDFromApp reads CFBundleIdentifier from <path>/Info.plist.
// The plist is expected in its JSON-serialised form as produced by
// xcrun plutil or after xcrun devicectl install; for raw binary plists
// we shell out to plutil -convert json.
func iosBundleIDFromApp(appPath string) (string, error) {
	plistPath := filepath.Join(appPath, "Info.plist")
	if _, err := os.Stat(plistPath); err != nil {
		return "", fmt.Errorf("Info.plist not found in %q", appPath)
	}
	// Convert to JSON then parse — handles both binary and XML plists.
	var outBuf, errBuf bytes.Buffer
	cmd := exec.Command("plutil", "-convert", "json", "-o", "-", plistPath)
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("plutil convert Info.plist: %w", err)
	}
	var plist struct {
		CFBundleIdentifier string `json:"CFBundleIdentifier"`
	}
	if err := json.Unmarshal(outBuf.Bytes(), &plist); err != nil {
		return "", fmt.Errorf("parse Info.plist JSON: %w", err)
	}
	if plist.CFBundleIdentifier == "" {
		return "", fmt.Errorf("CFBundleIdentifier not set in Info.plist")
	}
	return plist.CFBundleIdentifier, nil
}

// iosBundleVersionFromApp reads CFBundleVersion from <path>/Info.plist,
// or "" when it cannot.
func iosBundleVersionFromApp(appPath string) string {
	out, err := exec.Command("plutil", "-extract", "CFBundleVersion", "raw", "-o", "-", filepath.Join(appPath, "Info.plist")).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// androidBundleIDFromAPK extracts the package name from an APK via
// aapt. Returns a clear error when aapt is absent.
func androidBundleIDFromAPK(apkPath string) (string, error) {
	ident, err := device.ReadAPKIdentity(apkPath)
	if err != nil {
		return "", err
	}
	return ident.Package, nil
}

// Compile-time assertion that errors package is imported (for build).
var _ = errors.New

// --------------------------------------------------------------------------
// Pool tools (🎯T24)
// --------------------------------------------------------------------------

func (h *Handler) handlePoolList(_ map[string]any) (*mcpgo.CallToolResult, error) {
	if h.poolMgr == nil {
		return toolErr("pool not configured — create ~/.spyder/pool.yaml and restart the daemon")
	}
	return toolJSON(h.poolMgr.PoolStatus())
}

func (h *Handler) handlePoolWarm(args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.poolMgr == nil {
		return toolErr("pool not configured — create ~/.spyder/pool.yaml and restart the daemon")
	}
	tmpl, err := requireString(args, "template")
	if err != nil {
		return nil, err
	}
	countRaw, _ := args["count"].(float64)
	count := int(countRaw)
	if count <= 0 {
		return toolErr("count must be a positive integer")
	}
	if err := h.poolMgr.PoolWarm(tmpl, count); err != nil {
		return toolErr("pool warm %q: %v", tmpl, err)
	}
	return toolText(fmt.Sprintf("warming %d instance(s) for template %q", count, tmpl))
}

func (h *Handler) handlePoolDrain(args map[string]any) (*mcpgo.CallToolResult, error) {
	if h.poolMgr == nil {
		return toolErr("pool not configured — create ~/.spyder/pool.yaml and restart the daemon")
	}
	tmpl, err := requireString(args, "template")
	if err != nil {
		return nil, err
	}
	if err := h.poolMgr.PoolDrain(tmpl); err != nil {
		return toolErr("pool drain %q: %v", tmpl, err)
	}
	return toolText(fmt.Sprintf("drained all idle instances for template %q", tmpl))
}

func (h *Handler) handlePoolGC(_ map[string]any) (*mcpgo.CallToolResult, error) {
	if h.poolMgr == nil {
		return toolErr("pool not configured — create ~/.spyder/pool.yaml and restart the daemon")
	}
	return toolJSON(h.poolMgr.PoolGC())
}

// appendBootedSims adds booted simulators not already listed (🎯T188).
func appendBootedSims(devices, sims []device.Info) []device.Info {
	seen := map[string]bool{}
	for _, d := range devices {
		seen[strings.ToUpper(d.UUID)] = true
	}
	for _, s := range sims {
		if !seen[strings.ToUpper(s.UUID)] {
			devices = append(devices, s)
		}
	}
	return devices
}

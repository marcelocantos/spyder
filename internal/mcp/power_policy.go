// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/battery"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/notify"
)

// Lab power policy (🎯T194).
//
// Heavy loads are allowed to outrun a hub port. spyder steps in only
// when a device is heading for empty: at battery.DrainFloor and still
// falling, it stops the device's apps and holds it out of new leases and
// launches until it is back to battery.DrainResume. Separately, apps
// spyder launched are stopped when their lease ends or after
// idleStopAfter without a lease or a verb naming the device. spyder never
// sends sleep, power or lock input.

// idleStopAfter is how long a device with apps spyder launched may go
// without a lease or a verb naming it before those apps are stopped.
const idleStopAfter = 10 * time.Minute

// stopAppsTimeout bounds one stop pass over a device.
const stopAppsTimeout = 45 * time.Second

// heldLaunchVerbs start or restart an app. They are refused on a device
// held for recharge unless the caller passes force=true.
var heldLaunchVerbs = map[string]bool{
	"launch_app":     true,
	"ensure_session": true,
	"app_spawn":      true,
	"deploy_app":     true,
	"launch_player":  true,
}

// SetLaunchRegistryPath makes the launch registry persistent. The daemon
// calls it once before serving.
func (h *Handler) SetLaunchRegistryPath(path string) {
	h.launched = newLaunchRegistry(path)
}

// claimPIDWait is how long a launch may take to show its process.
const claimPIDWait = 2 * time.Second

// launchClaim decides whether a launch's process is spyder's to stop
// later: only if this launch started it. Launching an app that is already
// running brings someone else's instance forward.
type launchClaim struct {
	// ctx is what the launch is made under, so that it can say which
	// process it started.
	ctx context.Context
	// readBefore notes what is running. Call it after the launch's own
	// preparation and as close to the launch as possible: an app opened
	// by hand meanwhile must be seen.
	readBefore func(context.Context)
	// launched is called once the launch has succeeded. It also notes
	// the launch for since=launch log queries.
	launched func()
}

// claimLaunch starts a claim. Call it before preparing the launch.
func (h *Handler) claimLaunch(ctx context.Context, adapter device.Adapter, id, bundleID string) *launchClaim {
	var before int
	beforeErr := errors.New("the app was not looked for before the launch")
	// The lease of the request: whoever takes the device while the app
	// is opening did not launch it.
	held := h.currentLease(id)
	ctx, started := device.WithLaunchedPID(ctx)
	readBefore := func(ctx context.Context) {
		if !desktopTarget(id) {
			before, beforeErr = device.AppPIDContext(ctx, adapter, id, bundleID)
		}
	}
	return &launchClaim{ctx: ctx, readBefore: readBefore, launched: func() {
		now := time.Now()
		h.mu.Lock()
		h.launchTimes[launchKey{deviceID: id, bundleID: bundleID}] = now
		h.mu.Unlock()
		if desktopTarget(id) {
			return
		}
		pid, err := waitForAppPIDContext(ctx, adapter, id, bundleID, claimPIDWait)
		prior := h.launched.tracked(id, bundleID)
		// "Not running" before the launch counts only if that answer
		// also rules out the process now seen.
		if appReadsGone(beforeErr, bundleID) && !device.PIDUnknown(beforeErr, pid) {
			before, beforeErr = 0, nil
		}
		// "" where the platform has no boot id, and where it could not
		// be read. The latter is never stopped: see stopTracked.
		boot, bootErr := bootID(ctx, adapter, id)
		if bootErr != nil {
			slog.Info("power: no boot id for launch", "device", id, "bundle", bundleID, "error", bootErr)
		}
		// The earlier claim is the same process only if it was made on
		// this boot: a PID is reused after a reboot.
		// A claim made without a boot id therefore does not carry over
		// to a launch that can read one.
		claimed := pid == prior.PID && prior.Boot == boot
		var why string
		switch {
		case err != nil || pid <= 0:
			why = "no process was seen after the launch"
		case started.Load() > 0 && int64(pid) != started.Load():
			why = "the process seen is not the one the launch started"
		case pid == prior.PID && pid == before && boot == "" && prior.Boot != "":
			// The boot id cannot be read just now. The earlier record
			// stays as it was: its stop checks the boot.
			return
		case claimed && held.is(prior.lease()):
		case claimed:
			// Left over from an earlier lease. Its record stays with no
			// holder: bringing it forward does not make it this one's.
			return
		case beforeErr != nil:
			why = "cannot tell whether it was running before the launch: " + beforeErr.Error()
		case pid == before:
			why = "it was already running before the launch"
		}
		if why != "" {
			h.launched.Forget(id, bundleID)
			slog.Info("power: will not stop this app when idle", "device", id, "bundle", bundleID, "reason", why)
			return
		}
		h.launched.Note(id, bundleID, launchEntry{LaunchedAt: now, PID: pid, Boot: boot, Holder: held.Owner, LeaseAt: held.Since})
	}}
}

// currentLease is the lease on the device, or the zero lease. A settling
// hold is spyder cleaning up, not a holder.
func (h *Handler) currentLease(id string) lease {
	if h.reservations == nil {
		return lease{}
	}
	if r, ok := h.reservations.Get(h.canonicalDevice(id)); ok && !r.IsSettling() {
		return lease{Owner: r.Owner, Since: r.CreatedAt}
	}
	return lease{}
}

// deviceIDForRef maps an alias or id to the platform id the adapters
// and the battery sampler use.
func (h *Handler) deviceIDForRef(ref string) string {
	if h.inventory == nil {
		return ref
	}
	entry, ok := h.inventory.Lookup(ref)
	if !ok {
		return ref
	}
	switch {
	case entry.AndroidSerial != "":
		return entry.AndroidSerial
	case entry.IOSUUID != "":
		return entry.IOSUUID
	}
	return ref
}

// beforeVerb runs ahead of every verb, from MCP/REST and from scripts.
// It marks the named device as in use and refuses app launches on a
// device held for recharge.
func (h *Handler) beforeVerb(name string, args map[string]any) *mcpgo.CallToolResult {
	h.noteVdevUse(name, args)
	dev := deviceArg(args)
	if dev == "" {
		return nil
	}
	id := h.deviceIDForRef(dev)
	h.launched.Touch(id, time.Now())
	if !heldLaunchVerbs[name] || optBoolArg(args, "force", false) {
		return nil
	}
	if tr := h.trend(id); tr.Held() {
		res, _ := toolErr("needs_setup: %s is held for recharge: battery %s. Pass force=true to launch anyway.", dev, tr.Reason)
		return res
	}
	return nil
}

func (h *Handler) trend(id string) *device.PowerTrend {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	return h.trends[id]
}

// leaseRefusal says why a device should not be leased now, or "".
func (h *Handler) leaseRefusal(id string) string {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	tr := h.trends[id]
	if tr.Held() {
		return "battery " + tr.Reason
	}
	r, ok := h.lastPower[id]
	if !ok || time.Since(r.at) > powerFresh {
		return ""
	}
	var why []string
	for _, issue := range r.power.Issues {
		switch {
		case strings.HasPrefix(issue, device.PowerLockedSecure+":"),
			strings.HasPrefix(issue, device.PowerOffline+":"):
			why = append(why, issue)
		case strings.HasPrefix(issue, device.PowerNotPowered+":") && tr != nil && tr.Level < battery.DrainResume:
			why = append(why, fmt.Sprintf("%s (battery at %d%%)", issue, tr.Level))
		}
	}
	return strings.Join(why, "; ")
}

// afterBatteryTick updates each sampled device's drain trend, publishes
// changes, steps in on devices that turned critical, and runs the idle
// policy. It runs on the battery sampler's goroutine once a minute.
func (h *Handler) afterBatteryTick(now time.Time, samples []battery.Sample) {
	h.seedLevels(now)

	type change struct {
		id, from, to string
		trend        *device.PowerTrend
		healthFrom   string
		health       *device.Power
	}
	var changes []change
	h.powerMu.Lock()
	for _, sm := range samples {
		p, ok := battery.PointFromSample(sm)
		if !ok {
			continue
		}
		pts := append(h.levels[sm.DeviceID], p)
		cut := 0
		for cut < len(pts) && now.Sub(pts[cut].TS) > battery.DrainLookback {
			cut++
		}
		pts = pts[cut:]
		h.levels[sm.DeviceID] = pts
		tr := battery.Assess(pts, now)
		prev := h.trends[sm.DeviceID]
		h.trends[sm.DeviceID] = tr
		if r, ok := h.lastPower[sm.DeviceID]; ok && tr != nil {
			r.power.Trend = tr
			h.lastPower[sm.DeviceID] = r
		}
		c := change{id: sm.DeviceID, trend: tr}
		if tr != nil && (prev == nil || prev.State != tr.State) {
			c.from, c.to = device.DrainOK, tr.State
			if prev != nil {
				c.from = prev.State
			}
		}
		if sm.Power != nil && h.lastHealth[sm.DeviceID] != sm.Power.Health {
			c.healthFrom = h.lastHealth[sm.DeviceID]
			c.health = sm.Power
			h.lastHealth[sm.DeviceID] = sm.Power.Health
		}
		if c.to != "" || c.health != nil {
			changes = append(changes, c)
		}
	}
	h.powerMu.Unlock()

	for _, c := range changes {
		// A first sighting in the ok state is not news.
		if c.to != "" && !(c.from == device.DrainOK && c.to == device.DrainOK) {
			slog.Info("power: drain state changed", "device", c.id, "from", c.from, "state", c.to, "level", c.trend.Level, "reason", c.trend.Reason)
			h.publishNotification(notify.Event{Event: "power.changed", DeviceID: c.id, Data: map[string]string{
				"from": c.from, "state": c.to, "level": strconv.Itoa(c.trend.Level), "reason": c.trend.Reason,
			}})
		}
		if c.to == device.DrainCritical {
			go h.stopApps(c.id, h.launched.OnDevice(c.id), "battery "+c.trend.Reason, true)
		}
		if c.health != nil && !(c.healthFrom == "" && c.health.Health == device.PowerOK) {
			slog.Info("power: health changed", "device", c.id, "from", c.healthFrom, "state", c.health.Health, "issues", c.health.Issues)
			h.publishNotification(notify.Event{Event: "power.health", DeviceID: c.id, Data: map[string]string{
				"from": c.healthFrom, "state": c.health.Health, "issues": strings.Join(c.health.Issues, "; "),
			}})
		}
	}
	h.sweepIdle(now, samples)
}

// seedLevels loads recent history once, so a restarted daemon remembers
// holds and trends.
func (h *Handler) seedLevels(now time.Time) {
	h.powerMu.Lock()
	if h.levels != nil {
		h.powerMu.Unlock()
		return
	}
	h.levels = map[string][]battery.Point{}
	if h.trends == nil {
		h.trends = map[string]*device.PowerTrend{}
	}
	if h.lastHealth == nil {
		h.lastHealth = map[string]string{}
	}
	h.powerMu.Unlock()

	h.mu.Lock()
	store := h.batteryStore
	h.mu.Unlock()
	if store == nil {
		return
	}
	samples, err := store.Query(battery.Query{Since: now.Add(-battery.DrainLookback), Until: now})
	if err != nil {
		slog.Warn("power: history seed failed", "error", err)
		return
	}
	sort.SliceStable(samples, func(i, j int) bool { return samples[i].TS.Before(samples[j].TS) })
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	for _, sm := range samples {
		if p, ok := battery.PointFromSample(sm); ok {
			h.levels[sm.DeviceID] = append(h.levels[sm.DeviceID], p)
		}
	}
}

// sweepIdle stops apps spyder launched on devices nobody has leased or
// named for idleStopAfter (🎯T194.2).
func (h *Handler) sweepIdle(now time.Time, samples []battery.Sample) {
	if h.reservations != nil {
		for _, r := range h.reservations.List() {
			h.launched.Touch(h.deviceIDForRef(r.Device), now)
		}
	}
	h.launched.DropDesktop()
	view := &idleSweepView{h: h, samples: samples}
	byDevice := map[string][]launchedApp{}
	for _, a := range h.launched.Idle(now, idleStopAfter) {
		byDevice[a.DeviceID] = append(byDevice[a.DeviceID], a)
	}
	for id, bundles := range byDevice {
		switch view.classify(id) {
		case idleGone:
			// A deleted simulator, or a desktop executable recorded
			// before desktop launches were kept out of the registry.
			slog.Info("power: idle sweep: forgetting apps on a device that no longer exists", "device", id)
			h.launched.ForgetDevice(id)
			continue
		case idleSkip:
			// Absent for now. Keep the record so the apps are
			// stopped when the device is back.
			continue
		}
		// A stale launch record is not a reason to wake a personal device.
		// Wait for it to appear in the wired battery sweep again.
		if h.isPersonal(id) && !slices.ContainsFunc(samples, func(s battery.Sample) bool { return s.DeviceID == id }) {
			continue
		}
		// A stop has a shorter deadline than one sweep interval. Keep
		// the original activity stamp through the final guard.
		args := &stopArgs{ID: id, Apps: bundles, Reason: fmt.Sprintf("idle: no lease or spyder use for %s", idleStopAfter)}
		go func() { _ = h.stopTracked(args) }()
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/installdeadline"
	"github.com/marcelocantos/spyder/internal/telemetry"
)

// Tool-class deadlines (🎯T99.1). Tunable vars so tests can shorten them.
// Zero means no extra timeout beyond the caller's context.
var (
	// DeadlineFastRead covers catalogue/read tools (devices, resolve, status, …).
	DeadlineFastRead = 15 * time.Second
	// DeadlineDeviceOp covers typical device mutations (launch, screenshot, …).
	DeadlineDeviceOp = 60 * time.Second
	// DeadlineInstall covers install/deploy (zipconduit + cold tunnel).
	DeadlineInstall = 5 * time.Minute
	// DeadlinePerfFPS covers perf_fps: max window_sec is 120, plus margin
	// for gfxinfo reset/dump and adb RTT (🎯T111). Must stay ≥ max window
	// + DeadlinePerfFPSMargin or long windows time out mid-measure.
	DeadlinePerfFPS       = 150 * time.Second
	DeadlinePerfFPSMargin = 30 * time.Second
	// DeadlineWaitState covers wait_state: max timeout_ms is 120s plus
	// a poll/fetch margin so a last attempt is not killed by dispatch.
	DeadlineWaitState       = 150 * time.Second
	DeadlineWaitStateMargin = 30 * time.Second
	// DeadlineSystemAlertTap covers system_alert_tap: an optional wait for
	// the alert, then the XCUITest alert runner (🎯T154).
	DeadlineSystemAlertTap = 5 * time.Minute
)

// toolDeadlineByName lists explicit deadline classes. Unlisted verbs use
// DeadlineDeviceOp via toolDeadlineClass. Keys must stay ⊆ toolHandlers()
// (TestDeadlineNamesSubsetOfHandlers, ENT-005).
var toolDeadlineByName = func() map[string]func() time.Duration {
	m := map[string]func() time.Duration{}
	add := func(d func() time.Duration, names ...string) {
		for _, n := range names {
			m[n] = d
		}
	}
	// ensure_session / launch_player may install on the deploy path
	// (🎯T103: a cold emulator adb install must fit under this class).
	add(func() time.Duration { return DeadlineInstall }, "install_app", "deploy_app", "ensure_session", "launch_player")
	// A first boot of a new simulator can take minutes (🎯T188).
	add(func() time.Duration { return DeadlineInstall }, "sim_acquire")
	// Deleting runtimes (gigabytes each) and many simulators is slow (🎯T189).
	add(func() time.Duration { return DeadlineInstall }, "sim_prune", "sim_prune_runtimes")
	// Explicit class: window_sec max 120 must fit under this bound.
	add(func() time.Duration { return DeadlinePerfFPS }, "perf_fps")
	add(func() time.Duration { return DeadlineWaitState }, "wait_state", "wait_app_session")
	// Owner gates and long shell graphs; no extra wall-clock cap.
	add(func() time.Duration { return 0 }, "verify")
	// Every step of a checklist twice, on a phone, with no cap of its own; it
	// ends when its caller goes away, with the app put back.
	add(func() time.Duration { return 0 }, "review_prove")
	// review_close waits for a pass to put the app back, and review_start for
	// a close that is under way; check, status and
	// look ask an app that may be slow to answer.
	add(func() time.Duration { return 5 * time.Minute }, "review_close", "review_check", "review_status", "review_look", "review_start")
	add(func() time.Duration { return reviewWatchMax + 30*time.Second }, "review_watch")
	add(func() time.Duration { return DeadlineDeviceOp }, "review_begin", "review_read", "review_press")
	// Optional wait for the alert, then the XCUITest runner (🎯T154).
	// agent_ensure may install and start the resident runner (🎯T163).
	add(func() time.Duration { return DeadlineSystemAlertTap }, "system_alert_tap")
	add(func() time.Duration { return 5 * time.Minute }, "agent_ensure", "agent_retry")
	add(func() time.Duration { return DeadlineDeviceOp }, "system_alert")
	// pair_player dials the pigeon relay, retrying stalled dials (🎯T93.2).
	add(func() time.Duration { return DeadlineDeviceOp }, "pair_player")
	add(func() time.Duration { return DeadlineFastRead },
		"verify_status", "verify_answer", "verify_abort", "verify_dismiss", "verify_detail",
		"verify_review", "verify_report", "verify_now")
	// Outer dispatch must not undercut max_duration_ms (default 30s,
	// ceiling maxExecDuration). FastRead (15s) was killing multi-step
	// device recipes that correctly request 60–120s budgets.
	add(func() time.Duration { return maxExecDuration + 5*time.Second }, "app_exec", "run_script", "list_scripts")
	// telemetry_query may run for its own ceiling (30s); the dispatch
	// deadline must not undercut a timeout_s the verb accepts.
	add(func() time.Duration { return telemetry.MaxTimeout + 5*time.Second }, "telemetry_query")
	// lan_check probes up to lanProbeParallel devices at a time;
	// wifi_reconnect waits for Wi-Fi to come back, then probes (🎯T260).
	add(func() time.Duration { return 90 * time.Second }, "lan_check", "wifi_reconnect")
	add(func() time.Duration { return DeadlineFastRead },
		"devices", "resolve", "device_state", "battery_history", "device_history", "list_apps", "installed_version", "is_running",
		"notify_when_connected", "notifications", "notification_cancel",
		"notification_subscribe", "notification_events", "event_publish",
		"pending_add", "pending", "pending_cancel", "order_add", "orders", "order_remove",
		"reservations", "reservation_queue", "runs_list", "runs_show",
		"pair_status", "pair_confirm", "pairings", "pairing_revoke",
		"app_channel_list", "app_channel_diagnose", "agent_status", "idle_halt")
	// record_stop waits for the recorder to exit and the file to be
	// pulled (up to five minutes over a slow link); the tool's own wait
	// is RecordStopBudget, so the dispatch deadline must not cut it at 60 s.
	add(func() time.Duration { return device.RecordStopBudget + 5*time.Second }, "record_stop")
	add(func() time.Duration { return DeadlineDeviceOp },
		"screenshot", "launch_app", "terminate_app", "uninstall_app",
		"rotate", "posture", "network", "record_start",
		"port_forward_start", "port_forward_stop", "input_tap", "input_swipe",
		"input_key", "notification_shade", "notification_tap_first",
		"input_text", "ui_tree", "ui_tap", "screen_secure",
		"crashes", "logs", "baseline_update", "diff",
		"reserve", "release", "renew",
		"sim_list", "sim_create", "sim_boot", "sim_shutdown",
		"sim_release", "sim_renew", "sim_leases",
		"sim_inventory", "sim_claim", "sim_unclaim",
		"app_channel_stop",
		"app_screenshot", "app_input", "app_pause", "app_step",
		"app_tweak_list", "app_tweak_get", "app_tweak_set", "app_tweak_reset",
		"app_log_get", "app_spawn", "app_quit", "app_ping", "app_flush",
		"app_background", "app_foreground", "app_state",
		"agent_idle")
	return m
}()

// toolDeadlineExplicitNames returns every tool name with a non-default entry
// in toolDeadlineByName.
func toolDeadlineExplicitNames() []string {
	names := make([]string, 0, len(toolDeadlineByName))
	for n := range toolDeadlineByName {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// toolDeadlineClass returns the wall-clock bound for a tool name.
func toolDeadlineClass(name string) time.Duration {
	if get, ok := toolDeadlineByName[name]; ok {
		return get()
	}
	return DeadlineDeviceOp
}

// InFlightOp is one tool call still running (🎯T99.5).
type InFlightOp struct {
	Tool      string    `json:"tool"`
	Device    string    `json:"device,omitempty"`
	Started   time.Time `json:"started"`
	ElapsedMs int64     `json:"elapsed_ms"` // filled on snapshot
}

// opRegistry tracks in-flight dispatches for spyder status / health.
type opRegistry struct {
	mu   sync.Mutex
	next uint64
	ops  map[uint64]inFlightEntry
}

type inFlightEntry struct {
	tool       string
	device     string
	started    time.Time
	installing bool
}

func newOpRegistry() *opRegistry {
	return &opRegistry{ops: map[uint64]inFlightEntry{}}
}

func (r *opRegistry) begin(tool, device string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	id := r.next
	r.ops[id] = inFlightEntry{tool: tool, device: device, started: time.Now()}
	return id
}

func (r *opRegistry) end(id uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.ops, id)
}

func (r *opRegistry) setInstalling(id uint64, installing bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.ops[id]
	if !ok {
		return
	}
	e.installing = installing
	r.ops[id] = e
}

func (r *opRegistry) isInstalling(id uint64) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.ops[id]
	return ok && e.installing
}

func (r *opRegistry) snapshot() []InFlightOp {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	out := make([]InFlightOp, 0, len(r.ops))
	for _, e := range r.ops {
		out = append(out, InFlightOp{
			Tool:      e.tool,
			Device:    e.device,
			Started:   e.started,
			ElapsedMs: now.Sub(e.started).Milliseconds(),
		})
	}
	return out
}

var installScaledTools = map[string]bool{
	"install_app":    true,
	"deploy_app":     true,
	"ensure_session": true,
	"launch_player":  true,
}

// dispatchDeadline returns the wall-clock budget for one dispatch, including
// artifact/USB scaling for install-class tools (🎯T172).
func dispatchDeadline(ctx context.Context, name string, args map[string]any, usbSpeedLabel string) time.Duration {
	d := toolDeadlineClass(name)
	if installScaledTools[name] {
		if path, ok := args["path"].(string); ok && path != "" {
			deploy := name == "deploy_app" || name == "launch_player"
			all := append([]string{path}, optStringList(args, "parts")...)
			if scaled := installdeadline.BudgetAll(all, usbSpeedLabel, deploy); scaled > d {
				d = scaled
			}
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		remain := time.Until(dl)
		if remain > 0 && remain > d {
			d = remain
		}
	}
	return d
}

// withDispatchDeadline derives a child context with the computed dispatch budget.
func withDispatchDeadline(ctx context.Context, name string, args map[string]any, usbSpeedLabel string) (context.Context, context.CancelFunc) {
	d := dispatchDeadline(ctx, name, args, usbSpeedLabel)
	if d <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// withToolDeadline derives a child context with the tool-class timeout, or
// returns ctx unchanged when the class deadline is zero.
func withToolDeadline(ctx context.Context, name string) (context.Context, context.CancelFunc) {
	return withDispatchDeadline(ctx, name, nil, "")
}

// formatTimeoutError builds the structured agent-visible timeout message.
func formatTimeoutError(tool, device string, elapsed time.Duration, installInFlight bool) string {
	base := fmt.Sprintf("tool timeout: %s after %s", tool, elapsed.Round(time.Millisecond))
	if device != "" {
		base = fmt.Sprintf("tool timeout: %s on %s after %s", tool, device, elapsed.Round(time.Millisecond))
	}
	switch tool {
	case "install_app", "deploy_app", "ensure_session", "launch_player":
		if installInFlight {
			return base + "; install transfer may still be running on the device (spyder stopped waiting; transfer was not cancelled)"
		}
		return base + "; install step was not in flight at timeout (this call likely did not leave a partial install)"
	default:
		return base
	}
}

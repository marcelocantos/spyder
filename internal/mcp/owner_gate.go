// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// The owner gate: reaching the daemon's port is not the same as being its
// owner. Apps on an Android device behind `adb reverse`, emulator guests
// (10.0.2.2), sandboxed apps and other accounts on this Mac can all reach
// a loopback port. Only a process that can read the owner's 0600
// credential file (internal/localauth) can show the credential.
//
// The gate is default-deny. Every verb is in verbRules, either open or
// owner, and a verb not in it is refused. A caller without the credential
// may call only the open verbs, which are the dashboard's reads, and not
// even those with an argument that names a host file, a URL, an
// environment or a query (openVerbArgs, ownerArgsAnyVerb).
//
// One table, applied to REST and MCP calls (Dispatch), to every verb a
// script calls (scriptVerbs) and to the REST routes that are not verbs
// (log_stream, the verify report). TestOwnerGateClassifiesEveryVerb fails
// when a verb is missing from the table or an open verb gains an argument
// that looks like a path, URL, environment or query.

package mcp

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/localauth"
)

// OwnerGateEnv turns the gate off when set to "off". It is for recovering
// a machine whose clients cannot send the credential; the daemon warns at
// every start while it is set, and health and doctor show it.
const OwnerGateEnv = "SPYDER_OWNER_GATE"

// verbRule classifies one verb. why says, for an open verb, why a caller
// without the credential needs it; for an owner verb, what it does, for
// the refusal.
type verbRule struct {
	open bool
	why  string
}

func openVerb(why string) verbRule  { return verbRule{open: true, why: why} }
func ownerVerb(why string) verbRule { return verbRule{why: why} }

// Reasons shared by many owner verbs.
const (
	ownReads    = "reads device, app or lab state"
	ownDrives   = "drives a device (input, settings, power, connections)"
	ownApp      = "acts on a running app through its app channel"
	ownAppRead  = "reads a running app's state, logs or metrics"
	ownLease    = "reserves, leases or releases devices, simulators or emulators"
	ownSim      = "creates, boots or stops simulators or emulators"
	ownDestroy  = "deletes simulators, emulators, runtimes or apps"
	ownHost     = "runs programs or reads and writes files on this Mac"
	ownInstall  = "puts an app on a device"
	ownNotify   = "makes spyder act or call out later by itself"
	ownVerify   = "drives or reads a verification run, its gates and its evidence"
	ownReview   = "opens, drives or reads the owner's review of an app"
	ownPairing  = "pairs or unpairs a stream player with this Mac"
	ownSettings = "changes how spyder manages the lab"
)

// LogStreamVerb names the REST log stream (POST /api/v1/log_stream) in
// verbRules. It is a route, not a verb, but it is gated the same way.
const LogStreamVerb = "log_stream"

// VerifyFeedRoute names the verify live feed (WebSocket /ws/verify), which
// pushes what verify_status returns.
const VerifyFeedRoute = "verify_feed_ws"

// StreamStatsRoute and StreamSessionsRoute name GET /stream/stats and GET
// /stream/sessions: the stream_stats verb's data and the relay's per-peer
// hop telemetry (peer addresses).
const (
	StreamStatsRoute    = "stream_stats_http"
	StreamSessionsRoute = "stream_sessions_http"
)

// VerifyReportRoute names the verify report route (GET
// /verify/runs/<id>/report.json) in verbRules, gated like verify_report.
const VerifyReportRoute = "verify_report_http"

// The dashboard's own routes for getting unlocked: PasskeyRegisterRoute adds
// a passkey (POST /auth/register and its challenge), PasskeyKeysRoute lists
// and removes them, and DashboardTicketRoute gives `spyder dashboard` the
// one-time code its page swaps for a session.
const (
	PasskeyRegisterRoute = "passkey_register_http"
	PasskeyKeysRoute     = "passkey_keys_http"
	DashboardTicketRoute = "dashboard_ticket_http"
)

// gateAlways are the routes that need the owner even with the gate off:
// what they hand out would outlive the switch.
var gateAlways = map[string]bool{
	PasskeyRegisterRoute: true,
	PasskeyKeysRoute:     true,
	DashboardTicketRoute: true,
}

// verbRules is every verb and gated route. A name not here is refused to
// a caller without the credential.
var verbRules = map[string]verbRule{
	// --- open: the dashboard's reads ---
	"devices":          openVerb("the dashboard's device and network tabs list devices"),
	"battery_history":  openVerb("the dashboard's battery tab"),
	"app_channel_list": openVerb("the dashboard's app list"),
	"app_state_slices": openVerb("the dashboard's app panel lists state slices"),
	"app_state":        openVerb("the dashboard's app panel shows state"),
	"app_tweak_list":   openVerb("the dashboard's app panel lists tweaks"),
	"app_screenshot":   openVerb("the dashboard's app panel shows the app's screen (inline only: without inline=true it saves a file on this Mac)"),

	// --- owner: everything else ---
	"agent_ensure":            ownerVerb(ownDrives),
	"agent_idle":              ownerVerb(ownDrives),
	"agent_retry":             ownerVerb(ownDrives),
	"agent_status":            ownerVerb(ownReads),
	"app_acquire":             ownerVerb(ownLease),
	"app_background":          ownerVerb(ownApp),
	"app_call":                ownerVerb(ownApp),
	"app_calls_batch":         ownerVerb(ownApp),
	"app_channel_diagnose":    ownerVerb(ownReads),
	"app_channel_stop":        ownerVerb(ownApp),
	"app_exec":                ownerVerb("runs a script of verbs (each verb in it is checked again)"),
	"app_flush":               ownerVerb(ownApp),
	"app_foreground":          ownerVerb(ownApp),
	"app_input":               ownerVerb(ownApp),
	"app_log_get":             ownerVerb("drains the app's log buffer: a read by one caller takes the lines from the next"),
	"app_low_memory":          ownerVerb(ownApp),
	"app_methods":             ownerVerb(ownAppRead),
	"app_metrics_arm":         ownerVerb(ownApp),
	"app_metrics_disarm":      ownerVerb(ownApp),
	"app_metrics_dump":        ownerVerb(ownAppRead),
	"app_metrics_list":        ownerVerb(ownAppRead),
	"app_metrics_status":      ownerVerb(ownAppRead),
	"app_pause":               ownerVerb(ownApp),
	"app_perf_get":            ownerVerb(ownAppRead),
	"app_ping":                ownerVerb(ownAppRead),
	"app_quit":                ownerVerb(ownApp),
	"app_release":             ownerVerb(ownLease),
	"app_restore_state":       ownerVerb(ownApp),
	"app_resume":              ownerVerb(ownApp),
	"app_save_state":          ownerVerb(ownApp),
	"app_sensor_set":          ownerVerb(ownApp),
	"app_sensor_status":       ownerVerb(ownAppRead),
	"app_sensor_suppress":     ownerVerb(ownApp),
	"app_sensor_unsuppress":   ownerVerb(ownApp),
	"app_spawn":               ownerVerb("starts an app with the environment the caller gives"),
	"app_speed":               ownerVerb(ownApp),
	"app_state_capture_get":   ownerVerb(ownAppRead),
	"app_state_capture_list":  ownerVerb(ownAppRead),
	"app_state_capture_start": ownerVerb(ownApp),
	"app_state_capture_stop":  ownerVerb(ownApp),
	"app_state_describe":      ownerVerb(ownAppRead),
	"app_step":                ownerVerb(ownApp),
	"app_tweak_get":           ownerVerb(ownAppRead),
	"app_tweak_reset":         ownerVerb(ownApp),
	"app_tweak_set":           ownerVerb(ownApp),
	"baseline_update":         ownerVerb("writes a baseline image on this Mac"),
	"baselines_list":          ownerVerb(ownReads),
	"crashes":                 ownerVerb(ownReads),
	"deploy_app":              ownerVerb(ownInstall),
	"dev_policy":              ownerVerb(ownSettings),
	"device_history":          ownerVerb(ownReads),
	"device_setting":          ownerVerb(ownDrives),
	"device_state":            ownerVerb(ownReads),
	"diff":                    ownerVerb("compares an image the caller gives with a baseline"),
	"emu_boot":                ownerVerb(ownSim),
	"emu_create":              ownerVerb(ownSim),
	"emu_delete":              ownerVerb(ownDestroy),
	"emu_list":                ownerVerb(ownReads),
	"emu_shutdown":            ownerVerb(ownSim),
	"ensure_session":          ownerVerb("installs and starts an app with the environment the caller gives"),
	"event_publish":           ownerVerb(ownNotify),
	"games":                   ownerVerb(ownReads),
	"idle_halt":               ownerVerb(ownSettings),
	"input_key":               ownerVerb(ownDrives),
	"input_swipe":             ownerVerb(ownDrives),
	"input_tap":               ownerVerb(ownDrives),
	"input_text":              ownerVerb(ownDrives),
	"install_app":             ownerVerb(ownInstall),
	"installed_version":       ownerVerb(ownReads),
	"is_running":              ownerVerb(ownReads),
	"lan_check":               ownerVerb("probes devices over the network"),
	"launch_app":              ownerVerb("starts an app with the environment the caller gives"),
	"launch_player":           ownerVerb(ownInstall),
	"list_apps":               ownerVerb(ownReads),
	"list_scripts":            ownerVerb(ownReads),
	"log_capture_get":         ownerVerb(ownReads),
	"log_capture_list":        ownerVerb(ownReads),
	"log_capture_start":       ownerVerb(ownReads),
	"log_capture_stop":        ownerVerb(ownReads),
	"logs":                    ownerVerb(ownReads),
	"network":                 ownerVerb(ownDrives),
	"notification_cancel":     ownerVerb(ownNotify),
	"notification_events":     ownerVerb(ownReads),
	"notification_shade":      ownerVerb(ownDrives),
	"notification_subscribe":  ownerVerb(ownNotify),
	"notification_tap_first":  ownerVerb(ownDrives),
	"notifications":           ownerVerb(ownReads),
	"notify_when_connected":   ownerVerb(ownNotify),
	"order_add":               ownerVerb("makes spyder install builds on a device by itself"),
	"order_remove":            ownerVerb(ownNotify),
	"orders":                  ownerVerb(ownReads),
	"pair_confirm":            ownerVerb(ownPairing),
	"pair_player":             ownerVerb(ownPairing),
	"pair_status":             ownerVerb(ownPairing),
	"pairing_revoke":          ownerVerb(ownPairing),
	"pairings":                ownerVerb(ownPairing),
	"pending":                 ownerVerb(ownReads),
	"pending_add":             ownerVerb("makes spyder install or launch an app by itself"),
	"pending_cancel":          ownerVerb(ownNotify),
	"perf_fps":                ownerVerb(ownReads),
	"pool_drain":              ownerVerb(ownSim),
	"pool_gc":                 ownerVerb(ownDestroy),
	"pool_list":               ownerVerb(ownReads),
	"pool_warm":               ownerVerb(ownSim),
	"port_forward_list":       ownerVerb(ownReads),
	"port_forward_start":      ownerVerb("maps ports between this Mac and a device"),
	"port_forward_stop":       ownerVerb("maps ports between this Mac and a device"),
	"posture":                 ownerVerb(ownDrives),
	"pull_parity_frame":       ownerVerb("copies a file out of an app's container onto this Mac"),
	"record_start":            ownerVerb(ownDrives),
	"record_stop":             ownerVerb(ownDrives),
	"release":                 ownerVerb(ownLease),
	"renew":                   ownerVerb(ownLease),
	"reservation_queue":       ownerVerb(ownReads),
	"reservation_status":      ownerVerb(ownReads),
	"reservations":            ownerVerb(ownReads),
	"reserve":                 ownerVerb(ownLease + ", and reads the git state of the directory its script_path names"),
	"resolve":                 ownerVerb(ownReads),
	"rotate":                  ownerVerb(ownDrives),
	"run_script":              ownerVerb("runs a script of verbs (each verb in it is checked again)"),
	"runs_list":               ownerVerb(ownReads),
	"runs_show":               ownerVerb(ownReads),
	"screen_secure":           ownerVerb(ownReads),
	"screenshot":              ownerVerb("captures a device's screen"),
	"sim_acquire":             ownerVerb(ownLease),
	"sim_boot":                ownerVerb(ownSim),
	"sim_claim":               ownerVerb(ownLease),
	"sim_create":              ownerVerb(ownSim),
	"sim_delete":              ownerVerb(ownDestroy),
	"sim_inventory":           ownerVerb(ownReads),
	"sim_leases":              ownerVerb(ownReads),
	"sim_list":                ownerVerb(ownReads),
	"sim_prune":               ownerVerb(ownDestroy),
	"sim_prune_runtimes":      ownerVerb(ownDestroy),
	"sim_release":             ownerVerb(ownLease),
	"sim_renew":               ownerVerb(ownLease),
	"sim_shutdown":            ownerVerb(ownSim),
	"sim_unclaim":             ownerVerb(ownLease),
	"state_query":             ownerVerb(ownAppRead),
	"stream_stats":            ownerVerb(ownReads),
	"system_alert":            ownerVerb(ownReads),
	"system_alert_tap":        ownerVerb(ownDrives),
	"telemetry_query":         ownerVerb("runs a query on spyder's telemetry database"),
	"terminate_app":           ownerVerb(ownDrives),
	"ui_tap":                  ownerVerb(ownDrives),
	"ui_tree":                 ownerVerb(ownReads),
	"uninstall_app":           ownerVerb(ownDestroy),
	"review_begin":            ownerVerb(ownReview),
	"review_check":            ownerVerb(ownReview),
	"review_close":            ownerVerb(ownReview),
	"review_look":             ownerVerb(ownReview),
	"review_press":            ownerVerb(ownReview),
	"review_prove":            ownerVerb(ownReview),
	"review_read":             ownerVerb(ownReview),
	"review_start":            ownerVerb(ownReview),
	"review_status":           ownerVerb(ownReview),
	"review_watch":            ownerVerb(ownReview),
	"verify":                  ownerVerb(ownHost),
	"verify_abort":            ownerVerb(ownVerify),
	"verify_answer":           ownerVerb("answers a human gate in the owner's name"),
	"verify_detail":           ownerVerb(ownVerify),
	"verify_dismiss":          ownerVerb(ownVerify),
	"verify_now":              ownerVerb("re-runs a run's staging scripts on this Mac"),
	"verify_report":           ownerVerb(ownVerify),
	"verify_review":           ownerVerb(ownVerify),
	"verify_status":           ownerVerb(ownVerify),
	"wait_app_session":        ownerVerb(ownReads),
	"wait_state":              ownerVerb(ownAppRead),
	"wifi_reconnect":          ownerVerb(ownDrives),
	"wifi_resume":             ownerVerb(ownDrives),

	// --- routes that are not verbs ---
	LogStreamVerb:        ownerVerb("streams a device's log"),
	VerifyReportRoute:    ownerVerb(ownVerify),
	VerifyFeedRoute:      ownerVerb(ownVerify),
	StreamStatsRoute:     ownerVerb(ownReads),
	StreamSessionsRoute:  ownerVerb("lists the network addresses of stream peers"),
	PasskeyRegisterRoute: ownerVerb("registers a key that unlocks every owner action"),
	PasskeyKeysRoute:     ownerVerb("lists or removes the keys that unlock every owner action"),
	DashboardTicketRoute: ownerVerb("opens a dashboard session that can take every owner action"),
}

// openVerbArgs are arguments that make an open verb need the credential.
var openVerbArgs = map[string]map[string]string{
	"app_screenshot":  {"path": "writes a file on this Mac"},
	"battery_history": {"sample": "probes every attached device now and writes the sample to spyder's telemetry database"},
}

// openVerbMustBe are arguments an open verb must carry, with the value, for
// a caller without the credential: the call's default does something an
// open call may not.
var openVerbMustBe = map[string]map[string]bool{
	// Without inline the screenshot is saved to a file on this Mac.
	"app_screenshot": {"inline": true},
}

// ownerArgsAnyVerb need the credential on every verb, open or not.
var ownerArgsAnyVerb = map[string]string{
	"t3_thread":   "writes into an agent's thread",
	"webhook_url": "makes spyder call a URL",
	"env":         "sets a program's environment",
	"select":      "runs a query program inside spyder",
}

// ownerOnly says why calling name with args needs the owner's credential,
// or "" when it does not.
func ownerOnly(name string, args map[string]any) string {
	rule, known := verbRules[name]
	if !known {
		return name + " is not a verb spyder knows, and an unknown verb needs the credential"
	}
	if !rule.open {
		return name + " " + rule.why
	}
	present := func(arg string) bool {
		v, ok := args[arg]
		if !ok || v == nil {
			return false
		}
		if s, isString := v.(string); isString {
			return strings.TrimSpace(s) != ""
		}
		return true
	}
	for arg, want := range openVerbMustBe[name] {
		if got, _ := args[arg].(bool); got != want {
			return fmt.Sprintf("%s without %s=%v does something that needs the credential (see its description)", name, arg, want)
		}
	}
	// Sorted so the same call is always refused for the same reason.
	for _, arg := range sortedKeys(openVerbArgs[name]) {
		if present(arg) {
			return fmt.Sprintf("%s with %s %s", name, arg, openVerbArgs[name][arg])
		}
	}
	for _, arg := range sortedKeys(ownerArgsAnyVerb) {
		if present(arg) {
			return fmt.Sprintf("%s with %s %s", name, arg, ownerArgsAnyVerb[arg])
		}
	}
	return ""
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// IsOwnerRoute reports whether name is an owner entry in the gate's table,
// which a route that is not a verb names to be gated.
func IsOwnerRoute(name string) bool {
	rule, ok := verbRules[name]
	return ok && !rule.open
}

// OwnerGateOff reports whether the owner has switched the gate off.
func OwnerGateOff() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(OwnerGateEnv)), "off")
}

// ownerGateState is "off" or "on", for the health surface.
func ownerGateState() string {
	if OwnerGateOff() {
		return "off"
	}
	return "on"
}

// WarnIfOwnerGateOff logs, at daemon start, that the gate is off.
func WarnIfOwnerGateOff() {
	if OwnerGateOff() {
		slog.Warn("the owner gate is OFF: any process, emulator or attached device that can reach this port can run programs on this Mac and install apps; unset "+OwnerGateEnv+" to restore it",
			"env", OwnerGateEnv)
	}
}

// OwnerRefusal is the refusal for a call of name with args from a caller
// whose context is ctx, or "" when the call may go on. REST routes that
// are not verbs use it directly.
func OwnerRefusal(ctx context.Context, name string, args map[string]any) string {
	why := ownerOnly(name, args)
	if why == "" || localauth.Trusted(ctx) || (OwnerGateOff() && !gateAlways[name]) {
		return ""
	}
	slog.Warn("owner gate: refused a call without the local credential", "tool", name, "reason", why)
	// The refusal names the file by its place under spyder's directory, not
	// by its absolute path: whoever is refused learns nothing about this
	// Mac's accounts.
	return fmt.Sprintf("owner_credential_required: %s, so it is only for this Mac's owner. "+
		"The spyder CLI sends the credential by itself (`spyder %s ...`, `spyder exec`), "+
		"and `spyder dashboard` opens an unlocked dashboard. "+
		"An MCP or REST client must send the header %s with the contents of spyder's local-auth file: "+
		"`spyder local-auth` prints how to set that up for each client.",
		why, strings.ReplaceAll(name, "_", "-"), localauth.Header)
}

// ownerGate refuses a gated call from a caller that did not show the
// local credential. nil means the call may go on.
func ownerGate(ctx context.Context, name string, args map[string]any) *mcpgo.CallToolResult {
	msg := OwnerRefusal(ctx, name, args)
	if msg == "" {
		return nil
	}
	res, _ := toolErr("%s", msg)
	return res
}

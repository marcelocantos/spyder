// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/clidaemon"
	"github.com/marcelocantos/spyder/internal/cliexit"
	"github.com/marcelocantos/spyder/internal/clitimeout"
	"github.com/marcelocantos/spyder/internal/installdeadline"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/requester"
	"github.com/marcelocantos/spyder/internal/rest"
	"github.com/marcelocantos/spyder/internal/selector"
	"github.com/marcelocantos/spyder/internal/verify"
)

// daemonURLEnv overrides the REST base URL for `spyder <tool>`
// subcommands. Default is http://127.0.0.1:3030.
const daemonURLEnv = "SPYDER_DAEMON_URL"

// defaultDaemonURL points at the CLI subcommands' REST target.
const defaultDaemonURL = "http://" + defaultAddr

// cliCommand is a single CLI subcommand definition. run receives the
// post-subcommand arguments (everything after `spyder <name>`).
type cliCommand struct {
	name  string
	usage string
	run   func(args []string)
}

// cliCommands lists all the device-tool CLI subcommands that proxy to
// the local daemon's REST surface. Populated in init() to break the
// init cycle caused by run*() helpers calling fatalUsage → lookupCLI.
var cliCommands []cliCommand

func init() {
	cliCommands = []cliCommand{
		{"devices", "spyder devices [--platform ios|android|all] [--json]", runDevices},
		{"agent", "spyder agent retry <device> [--json]  (attended iOS automation retry; hold the unlocked device, then tap Allow within 60 s)", runAgent},
		{"notify", "spyder notify subscribe EVENTS --webhook-url URL|- [--match FIELD=VALUE]... [--recurring] [--ttl 24h] | connected DEVICE --webhook-url URL|- [--platform ios|android] | events | publish custom.NAME [--data FIELD=VALUE]... [--device DEVICE] | list | cancel ID", runNotify},
		{"pending", "spyder pending add DEVICE [--when usable|idle|connected] [--install PATH] [--launch BUNDLE] [--check is_running|crashes|logs]... [--bundle-id BUNDLE] [--note TEXT] [--t3-thread ID] [--webhook-url URL|-] [--ttl 24h] | list | cancel ID", runPending},
		{"order", "spyder order add --bundle-id ID --device ALIAS [--device ALIAS]... --glob PATTERN [--when idle|usable] [--launch true|false] [--adopt] [--name TEXT] [--t3-thread ID] [--webhook-url URL|-] | list | remove ID", runOrder},
		{"resolve", "spyder resolve (<name>|--on PREDICATE) [--json]", runResolve},
		{"device-state", "spyder device-state <device> [--json]", runDeviceState},
		{"battery-history", "spyder battery-history [--since -24h] [--until now] [--device ALIAS] [--bucket-s N] [--sample] [--json]", runBatteryHistory},
		{"device-history", "spyder device-history [--device ALIAS] [--since -24h] [--until now] [--kind KIND] [--limit N] [--flaps] [--json]  (connects, drops, transport, port and speed changes; flaky ports flagged)", runDeviceHistory},
		{"telemetry-query", "spyder telemetry-query \"SELECT ...\" [--max-rows N] [--timeout-s N] [--json]  (read-only SQL over ~/.spyder/telemetry.db)", runTelemetryQuery},
		{"screenshot", "spyder screenshot <device> [--output FILE] [--display ID] [--as OWNER]", runScreenshot},
		{"list-apps", "spyder list-apps <device> [--json]", runListApps},
		{"dev-policy", "spyder dev-policy <show|set FILE|clear> [--bundle-id ID] [--as OWNER]", runDevPolicy},
		{"launch-app", "spyder launch-app <device> <bundle-id> [--as OWNER]", runLaunchApp},
		{"terminate-app", "spyder terminate-app <device> <bundle-id> [--as OWNER]", runTerminateApp},
		{"installed-version", "spyder installed-version <device> <bundle-id> [--json]", runInstalledVersion},
		{"is-running", "spyder is-running <device> <bundle-id> [--json]", runIsRunning},
		{"install", "spyder install (<device>|--all-physical) <path> [part...] [--as OWNER] [--allow-downgrade]  (an APK takes its OBB files along)", runInstall},
		{"uninstall", "spyder uninstall <device> <bundle-id> [--as OWNER]", runUninstall},
		{"deploy", "spyder deploy (<device>|--all-physical) <path> [part...] [--bundle-id ID] [--as OWNER] [--allow-downgrade]  (an APK takes its OBB files along; refuses stream player — use launch-player)", runDeploy},
		{"launch-player", "spyder launch-player <device> [--server NAME] [--path PATH] [--as OWNER]", runLaunchPlayer},
		{"reserve", "spyder reserve (<device>|--on PREDICATE|--selector JSON|--platform PLATFORM [--model FAMILY] [--tag TAG]...) [--as OWNER] [--ttl SECONDS] [--note TEXT] [--wait DURATION]", runReserve},
		{"release", "spyder release <device> [--as OWNER]", runRelease},
		{"renew", "spyder renew <device> [--as OWNER] [--ttl SECONDS]", runRenew},
		{"reservations", "spyder reservations [--json]", runReservations},
		{"runs", "spyder runs <list|show|artefacts> [args...]", runRuns},
		{"rotate", "spyder rotate <device> --to <orientation> [--as OWNER]", runRotate},
		{"idle-halt", "spyder idle-halt [status | keep <device> [--for 2h] [--reason TEXT] | unkeep <device>] [--json]  (🎯T308: idle emulators and simulators)", runIdleHalt},
		{"posture", "spyder posture <device> [folded|unfolded|half_open] [--as OWNER] [--json]  (no state: report it)", runPosture},
		{"crashes", "spyder crashes <device> [--since RFC3339|-15m|-1h|launch] [--bundle-id ID | --process NAME] [--as OWNER] [--json]", runCrashes},
		{"diff", "spyder diff <suite>/<case> <screenshot> [<manifest>] [--variant V] [--tolerance F] [--json]", runDiff},
		{"baseline", "spyder baseline update <suite>/<case> <screenshot> [<manifest>] [--variant V]", runBaseline},
		{"sim", "spyder sim <acquire|release|renew|leases|inventory|prune|prune-runtimes|claim|unclaim|list|create|boot|shutdown|delete> [args...]", runSim},
		{"emu", "spyder emu <list|create|boot|shutdown|delete> [args...]", runEmu},
		{"record", "spyder record <device> --start | --stop [--as OWNER]", runRecord},
		{"net", "spyder net <device> [--profile NAME | --clear] [--as OWNER]", runNet},
		{"perf-fps", "spyder perf-fps <device> --package PKG [--window-sec N] [--as OWNER] [--json]", runPerfFPS},
		{"port-forward", "spyder port-forward <device> start --device-port P [--local-port P] | stop --local-port P | list [--as OWNER] [--json]", runPortForward},
		{"input-tap", "spyder input-tap <device> --x N --y N [--as OWNER]", runInputTap},
		{"system-alert", "spyder system-alert <device> [--tap LABEL [--title-contains TEXT] [--wait-ms N]] [--as OWNER] [--json]", runSystemAlert},
		{"input-text", "spyder input-text <device> --text TEXT|- [--secret] [--mode auto|text|keys] [--as OWNER]  (--text - reads stdin; use it for secrets)", runInputText},
		{"input-key", "spyder input-key <device> <key|KEYCODE> [--repeat N] [--as OWNER]  (enter, back, delete, tab, home, ...)", runInputKey},
		{"ui-tree", "spyder ui-tree <device> [--compact] [--json]  (Android uiautomator tree)", runUITree},
		{"ui-tap", "spyder ui-tap <device> (--text T | --id RID | --desc D) [--contains] [--index N] [--as OWNER]", runUITap},
		{"screen-secure", "spyder screen-secure <device> [--no-screenshot] [--json]  (Android FLAG_SECURE probe)", runScreenSecure},
		{"input-swipe", "spyder input-swipe <device> --x1 N --y1 N --x2 N --y2 N [--duration-ms N] [--as OWNER]", runInputSwipe},
		{"app-perf-get", "spyder app-perf-get [--session-id ID] [--json]  (app-channel perfEmit counters)", runAppPerfGet},
		{"wait-state", "spyder wait-state [--session-id ID | --device D --bundle-id B] --slice S [--select JQ] [--timeout-ms N] [--poll-ms N] [--json]", runWaitState},
		{"device-setting", "spyder device-setting <device> set|restore|get --key refresh_rate [--value N] [--as OWNER] [--json]", runDeviceSetting},
		{"log", "spyder log <device> [--bundle-id ID | --process P] [--subsystem S] [--tag T] [--regex R] [--since TS|-2m|now|launch] [--until TS|now] [--follow | --capture [--ttl-sec N] [--max-bytes N] [--max-lines N] [--marker TEXT] [--marker-tag TAG] [--as OWNER] | --capture-get SID | --capture-stop SID | --capture-list] | spyder log parse --platform android|ios [--channels]", runLog},
		{"pool", "spyder pool <list|warm|drain> [args...]", runPool},
		{"list-scripts", "spyder list-scripts [--json]", runListScripts},
		{"exec", "spyder exec (FILE.star | - | --script TEXT) [--params K=V]... [--max-duration-ms N] [--json]  (runs an app_exec script: the MCP tool, from the shell)", runExec},
		{"run-script", "spyder run-script <name|path> [--param k=v]... [--max-duration-ms N] [--json]", runRunScript},
		{"review", reviewUsage, runReview},
		{"verify", "spyder verify <workflow.yaml> [--set k=v] [--device NAME] [--answer GATE=CHOICE] [--defer-human-gates|--review-deferred] [--cwd DIR] [--as OWNER] [--validate] [--json]", runVerify},
		{"verify-answer", "spyder verify-answer --run ID --gate ID --choice ID [--comment TEXT]", runVerifyAnswer},
		{"verify-dismiss", "spyder verify-dismiss --run ID [--as OWNER]", runVerifyDismiss},
		{"verify-report", "spyder verify-report --run ID", runVerifyReport},
		{"verify-status", "spyder verify-status [--json]", runVerifyStatus},
		{"pair", "spyder pair [--auto-confirm] [--json]  (bind a stream player over pigeon: QR + token, then the 6-digit code)", runPair},
		{"stream", "spyder stream stats [SERVER] [--device D] [--samples] [--json]  (stream bandwidth: Mbit/s, frame sizes; --device adds the player's view)", runStream},
		{"pairings", "spyder pairings [--revoke PEER_ID] [--json]  (players bound over pigeon)", runPairings},
		{"local-auth", "spyder local-auth [headers|path|check]  (the credential owner verbs ask for; how MCP and REST clients send it)", runLocalAuth},
		{"dashboard", "spyder dashboard  (open the dashboard in the browser as this Mac's owner)", runDashboard},
	}
}

// lookupCLI returns the cliCommand for name, or nil.
func lookupCLI(name string) *cliCommand {
	for i := range cliCommands {
		if cliCommands[i].name == name {
			return &cliCommands[i]
		}
	}
	return nil
}

// daemonBaseURL returns the REST base URL (scheme://host:port) from
// env or default.
func daemonBaseURL() string {
	if v := os.Getenv(daemonURLEnv); v != "" {
		return loopbackIP(strings.TrimRight(v, "/"))
	}
	return defaultDaemonURL
}

// toolResultContent is the portion of mcp.CallToolResult we consume:
// a stream of text/image blocks plus an isError flag.
type toolResultContent struct {
	Content []struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		Data     string `json:"data,omitempty"`
		MIMEType string `json:"mimeType,omitempty"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

// daemonError is the structured failure the CLI surfaces from postTool
// when the daemon returns an HTTP error or the transport blows up. It
// carries the bits cliexit.MapDaemonError needs to pick a specific
// exit code (statusCode, errorCode, errorMessage), wrapped in an
// error type so it round-trips through the standard error-return path.
type daemonError struct {
	StatusCode   int    // 0 means transport-level (connection refused, deadline, etc.)
	ErrorCode    string // daemon-side machine code (e.g. "device_not_paired"); "" when the daemon didn't return JSON
	ErrorMessage string // human-readable message (transport text or daemon's "message" field)
}

func (e *daemonError) Error() string { return e.ErrorMessage }

// asDaemonError extracts the *daemonError if err is one (directly or
// wrapped). Returns (nil, false) for plain errors.
func asDaemonError(err error) (*daemonError, bool) {
	return errors.AsType[*daemonError](err)
}

// postTool POSTs args to /api/v1/<tool> on the local daemon and
// returns the parsed result or a *daemonError. Tool errors
// (result.isError=true) are returned in the result; callers decide
// how to surface them. If the first call fails with ECONNREFUSED
// *and* the CLI is targeting the default loopback daemon, it tries
// to spawn a detached `spyder serve` and retry once. Users who set
// SPYDER_DAEMON_URL to a remote daemon get a plain transport error.
func postTool(ctx context.Context, tool string, args map[string]any) (*toolResultContent, error) {
	return postToolHeader(ctx, tool, args, nil)
}

// postToolHeader is postTool with extra request headers (the local-auth
// credential for `spyder pair --auto-confirm`, 🎯T286).
func postToolHeader(ctx context.Context, tool string, args map[string]any, hdr http.Header) (*toolResultContent, error) {
	args = mergePassthrough(tool, args)
	body, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("encode args: %w", err)
	}
	// Every call shows the daemon that this is its owner's CLI. Without the
	// credential the call still goes out, and the daemon names what it
	// refused and why.
	if auth, aerr := localAuthHeader(); aerr == nil {
		merged := auth
		for k, v := range hdr {
			merged[k] = v
		}
		hdr = merged
	}
	base := daemonBaseURL()
	url := base + rest.Prefix + tool
	resp, err := postWithAutostart(ctx, url, body, hdr)
	if err != nil {
		if strings.Contains(err.Error(), "auto-start failed") {
			return nil, &daemonError{ErrorMessage: err.Error()}
		}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &daemonError{ErrorMessage: fmt.Sprintf("request timed out: %v", err)}
		}
		if isConnRefused(err) {
			return nil, &daemonError{
				ErrorMessage: fmt.Sprintf("daemon not reachable at %s — start it with `brew services start spyder` or `spyder serve`",
					base),
			}
		}
		return nil, &daemonError{ErrorMessage: err.Error()}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		// Daemon's REST error body is `{"error":"<code>","message":"<text>"}`.
		// Decode it so the exit-code mapper can branch on the structured code.
		var body struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &body)
		msg := body.Message
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		return nil, &daemonError{
			StatusCode:   resp.StatusCode,
			ErrorCode:    body.Error,
			ErrorMessage: msg,
		}
	}
	var out toolResultContent
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &daemonError{ErrorMessage: fmt.Sprintf("parse daemon response: %v (body: %s)", err, raw)}
	}
	return &out, nil
}

// postWithAutostart POSTs to the daemon, waiting out a supervised restart
// when ~/.spyder already has a persisted listen address, then optionally
// auto-starts a detached serve on the loopback default only (🎯T173).
func postWithAutostart(ctx context.Context, url string, body []byte, hdr http.Header) (*http.Response, error) {
	resp, err := postWithCtx(ctx, url, body, hdr)
	if err == nil || !isConnRefused(err) || daemonBaseURL() != defaultDaemonURL {
		return resp, err
	}
	if clidaemon.ExistingInstall(paths.ListenAddrPath()) {
		waitErr := clidaemon.PollWhileConnRefused(ctx, clidaemon.RestartWait, clidaemon.RestartPoll, func() (bool, error) {
			resp, err = postWithCtx(ctx, url, body, hdr)
			if err == nil {
				return false, nil
			}
			return isConnRefused(err), err
		})
		if waitErr != nil && !isConnRefused(waitErr) {
			return resp, waitErr
		}
		if err == nil || !isConnRefused(err) {
			return resp, err
		}
	}
	if spawnErr := autoStartDaemon(); spawnErr != nil {
		return nil, fmt.Errorf("daemon not reachable at %s and auto-start failed: %v — try `brew services start spyder`",
			defaultDaemonURL, spawnErr)
	}
	return postWithCtx(ctx, url, body, hdr)
}

// postWithCtx is http.Post with a context. Extracted so the retry path
// can share the same helper.
func postWithCtx(ctx context.Context, url string, body []byte, hdr http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	return http.DefaultClient.Do(req)
}

// autoStartDaemon spawns a detached `spyder serve --addr <default>` process,
// logs its output to ~/.spyder/daemon.log, and polls the listener until
// it's reachable or a short timeout expires. Refuses to spawn when the
// default HTTP port or the iOS tunnel port already has a TCP listener
// (ENT-008 / 🎯T132.8, 🎯T173).
// autoStartServeArgv is the argv slice for a CLI auto-spawned serve child.
// Tests pin the default bind (🎯T173).
var autoStartServeArgv = []string{"serve", "--addr", defaultAddr}

func autoStartDaemon() error {
	if err := clidaemon.AutoStartPreflight(); err != nil {
		return err
	}
	logPath := filepath.Join(paths.Base(), "daemon.log")
	if err := os.MkdirAll(paths.Base(), 0o755); err != nil {
		return fmt.Errorf("prepare %s: %w", paths.Base(), err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open %s: %w", logPath, err)
	}

	self, err := os.Executable()
	if err != nil {
		logFile.Close()
		return fmt.Errorf("resolve self path: %w", err)
	}
	cmd := exec.Command(self, autoStartServeArgv...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("spawn: %w", err)
	}
	// Release the file handle in the parent; the child keeps its copy.
	logFile.Close()
	// Detach so we don't zombie the child after exit.
	go func() { _ = cmd.Wait() }()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		// A zero-length POST to a nonexistent tool gets either 404
		// (daemon up) or ECONNREFUSED (still coming up). Anything
		// other than ECONNREFUSED means the listener is live.
		resp, probeErr := http.Post(defaultDaemonURL+rest.Prefix+"__probe__",
			"application/json", nil)
		if probeErr == nil {
			resp.Body.Close()
			return nil
		}
		if !isConnRefused(probeErr) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("daemon did not become ready within 4s (check %s)", logPath)
}

// isConnRefused returns true when err is an ECONNREFUSED, regardless
// of the wrapper depth net/http buried it under.
func isConnRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}

// setupCommand is the shared boilerplate every CLI subcommand runs
// before dispatch:
//
//   - injects a `--timeout DURATION` flag on top of the caller-supplied
//     stringFlags list, defaulting to defaultTimeout;
//   - injects `-v` and `--verbose` bool flags on top of the caller-
//     supplied boolFlags list (consumed by mutating commands to gate
//     post-success output — see verbose() and dispatchAndExit's
//     quietOnSuccess parameter);
//   - parses argv via parseFlags, exiting with cliexit.ExitUsage on
//     malformed flags (so callers don't have to repeat `if err != nil
//     { fatalUsage(...) }`);
//   - parses the resolved --timeout value (or default);
//   - returns a context bounded by that timeout (or context.Background
//     for timeout == 0), plus its cancel function — caller defers cancel.
//
// 🎯T37.1 + 🎯T37.3 + 🎯T37.5: every subcommand goes through this so
// the --timeout, --verbose/-v flags, the per-command default, and the
// timeout exit-code path are uniform across the surface.
func setupCommand(
	name string,
	args []string,
	stringFlags, boolFlags []string,
	defaultTimeout time.Duration,
) (parsedFlags, context.Context, context.CancelFunc) {
	stringFlags = append(stringFlags, "--timeout")
	boolFlags = append(boolFlags, "-v", "--verbose")
	own := map[string]bool{}
	for _, f := range append(append([]string{}, stringFlags...), boolFlags...) {
		own[f] = true
	}
	args, err := extractPassthrough(name, args, own)
	if err != nil {
		fatalUsage(name, err)
	}
	pf, err := parseFlags(args, stringFlags, boolFlags)
	if err != nil {
		fatalUsage(name, err)
	}
	timeout := defaultTimeout
	if v := pf.flags["--timeout"]; v != "" {
		d, perr := time.ParseDuration(v)
		if perr != nil {
			fatalUsage(name, fmt.Errorf("--timeout: %v", perr))
		}
		timeout = d
	}
	ctx, cancel := clitimeout.Context(timeout)
	return pf, ctx, cancel
}

// verbose returns true when the user passed -v or --verbose on this
// invocation. Used by mutating commands to decide whether to surface
// the daemon's confirmation text on success (default: silent).

// artifactInstallTimeout raises the CLI request budget when a path is present
// and the user did not pass an explicit --timeout (🎯T172).
func artifactInstallTimeout(pf parsedFlags, defaultTimeout time.Duration, artifactPaths []string, deploy bool) time.Duration {
	if pf.flags["--timeout"] != "" {
		return defaultTimeout
	}
	if len(artifactPaths) == 0 {
		return defaultTimeout
	}
	scaled := installdeadline.BudgetAll(artifactPaths, "", deploy)
	if scaled > defaultTimeout {
		return scaled
	}
	return defaultTimeout
}

func verbose(pf parsedFlags) bool {
	return pf.bools["-v"] || pf.bools["--verbose"]
}

// firstText returns the first text content block's text, or "".
func (r *toolResultContent) firstText() string {
	for _, c := range r.Content {
		if c.Type == "text" {
			return c.Text
		}
	}
	return ""
}

// allText returns every text content block, newline-joined. Most handlers
// return a single block, but a Starlark run (run_script / app_exec) returns
// one per emit() plus a trailing error block when the script fails — so
// firstText() alone would hide every result after the first, and mask the
// failure reason behind an emit.
func (r *toolResultContent) allText() string {
	var texts []string
	for _, c := range r.Content {
		if c.Type == "text" {
			texts = append(texts, c.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// firstImage returns the decoded bytes + MIME type of the first image
// content block, or (nil, "", false) when none is present.
func (r *toolResultContent) firstImage() ([]byte, string, bool) {
	for _, c := range r.Content {
		if c.Type == "image" {
			b, err := base64.StdEncoding.DecodeString(c.Data)
			if err != nil {
				return nil, "", false
			}
			return b, c.MIMEType, true
		}
	}
	return nil, "", false
}

// renderResult prints result text to stdout and exits non-zero on
// tool error. `jsonMode` prints the first text block verbatim (handlers
// that return structured data already produce JSON). `quietOnSuccess`
// suppresses non-error output entirely — used by mutating commands so
// the script-friendly default is "silent on success, exit 0".
//
// On a tool error the daemon's structured error code lives inside the
// text block (best-effort prose match via cliexit.MapDaemonError); the
// HTTP status is 200 even for tool errors because the JSON-RPC layer
// wraps them. So we pass statusCode=0 to MapDaemonError and let the
// prose path classify. Errors always print regardless of
// quietOnSuccess.
func renderResult(r *toolResultContent, jsonMode, quietOnSuccess bool) {
	text := r.allText()
	if r.IsError {
		code := cliexit.MapDaemonError(0, "", text)
		cliexit.Errorf(code, "%s", text)
	}
	if quietOnSuccess {
		return
	}
	if jsonMode {
		fmt.Println(text)
		return
	}
	// In non-JSON mode, try pretty-print. For JSON payloads (devices,
	// resolve, reservations) we keep the indented text as-is — it's
	// already readable. For plain confirmations we print unchanged.
	fmt.Println(text)
}

// parseFlags is a tiny argv parser for the CLI subcommands. Returns
// positional args + a map of string flags + a map of bool flags. It
// stops at the first non-flag token; all subsequent tokens are
// positional.
// Repeatable string flags (e.g. `--param k=v --param k2=v2`) land in
// repeats keyed by flag name, in argv order; flags keeps the last value
// so single-valued callers are unaffected.
type parsedFlags struct {
	positional []string
	flags      map[string]string
	bools      map[string]bool
	repeats    map[string][]string
}

func parseFlags(args []string, stringFlags, boolFlags []string) (parsedFlags, error) {
	isString := map[string]bool{}
	for _, f := range stringFlags {
		isString[f] = true
	}
	isBool := map[string]bool{}
	for _, f := range boolFlags {
		isBool[f] = true
	}

	out := parsedFlags{flags: map[string]string{}, bools: map[string]bool{}, repeats: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" { // a lone - is stdin
			out.positional = append(out.positional, a)
			continue
		}
		if isBool[a] {
			out.bools[a] = true
			continue
		}
		if isString[a] {
			if i+1 >= len(args) {
				return parsedFlags{}, fmt.Errorf("%s requires a value", a)
			}
			out.flags[a] = args[i+1]
			out.repeats[a] = append(out.repeats[a], args[i+1])
			i++
			continue
		}
		return parsedFlags{}, fmt.Errorf("unknown flag %q", a)
	}
	return out, nil
}

// requirePositional extracts exactly n positional args or exits with a
// usage error.
func requirePositional(name string, pf parsedFlags, n int) {
	if len(pf.positional) != n {
		cmd := lookupCLI(name)
		msg := fmt.Sprintf("%s: expected %d positional arg(s), got %d", name, n, len(pf.positional))
		if cmd != nil {
			msg += "\n" + cmd.usage
		}
		cliexit.Errorf(cliexit.ExitUsage, "%s", msg)
	}
}

// dispatchAndExit runs postTool, prints the result, and exits. Failure
// modes route through cliexit:
//
//   - daemonError → cliexit.MapDaemonError picks a code from the
//     structured fields (ExitDeviceNotConnected, ExitAppNotInstalled,
//     ExitTimeout, …);
//   - plain error → ExitGeneric.
//   - tool-error result → renderResult does the same mapping over the
//     prose body.
//
// quietOnSuccess gates post-success output. Pass false for read
// commands (the response IS the data the caller asked for); pass
// !verbose(pf) for mutating commands so success defaults to silent
// and -v restores the daemon's confirmation text.
func dispatchAndExit(ctx context.Context, tool string, args map[string]any, jsonMode, quietOnSuccess bool) {
	res, err := postTool(ctx, tool, args)
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder %s: %v", tool, err)
	}
	renderResult(res, jsonMode, quietOnSuccess)
}

// fanOutDevice is the subset of device.Info this CLI needs to decide
// which attached devices are "physical" for --all-physical fan-out
// (🎯T98). Duplicated here (rather than importing internal/device)
// because cli.go only talks to the daemon over its REST/JSON surface.
type fanOutDevice struct {
	UUID     string `json:"uuid"`
	Platform string `json:"platform"`
	Alias    string `json:"alias,omitempty"`
	Model    string `json:"model,omitempty"`
}

// looksLikeFanOutSimOrEmu mirrors internal/mcp/tools.go's
// isSimulatorOrEmulator heuristic: iOS simulator UDIDs are standard
// 8-4-4-4-12 UUIDs (physical iOS hardware UDIDs are 8+16 hex with a
// single separator); Android emulator serials start with "emulator-".
func looksLikeFanOutSimOrEmu(d fanOutDevice) bool {
	switch strings.ToLower(d.Platform) {
	case "ios":
		return len(d.UUID) == 36 && strings.Count(d.UUID, "-") == 4
	case "android":
		return strings.HasPrefix(strings.ToLower(d.UUID), "emulator-")
	}
	return false
}

// fanOutPhysical runs `<mcpTool>` (install_app / deploy_app) against
// every attached physical iOS/Android device (🎯T98 acceptance: "A
// multi-device install/deploy CLI surface ... reports per-device
// success/failure"). Simulators, emulators, and the desktop pseudo-device
// are excluded — only USB/Wi-Fi-attached hardware is a fan-out target.
// Exits 0 only if every targeted device succeeded; exits ExitGeneric
// (printing each device's outcome first) if any failed, and if no
// physical device is attached at all so a silent no-op is never mistaken
// for success.
func fanOutPhysical(ctx context.Context, cmdName, mcpTool, path, owner string, extra map[string]any) {
	devRes, err := postTool(ctx, "devices", map[string]any{"platform": "all"})
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder %s --all-physical: list devices: %v", cmdName, err)
	}
	if devRes.IsError {
		cliexit.Errorf(cliexit.MapDaemonError(0, "", devRes.firstText()), "spyder %s --all-physical: %s", cmdName, devRes.firstText())
	}
	var parsed struct {
		Devices []fanOutDevice `json:"devices"`
	}
	text := devRes.firstText()
	if err := json.Unmarshal([]byte(text), &parsed.Devices); err != nil {
		// handleDevices wraps in {"devices":[...],"errors":[...]} only
		// when platform=all hit a partial adapter error; try that shape too.
		if err2 := json.Unmarshal([]byte(text), &parsed); err2 != nil {
			cliexit.Errorf(cliexit.ExitGeneric, "spyder %s --all-physical: parse devices response: %v", cmdName, err)
		}
	}
	var physical []fanOutDevice
	for _, d := range parsed.Devices {
		if strings.ToLower(d.Platform) != "ios" && strings.ToLower(d.Platform) != "android" {
			continue
		}
		if looksLikeFanOutSimOrEmu(d) {
			continue
		}
		physical = append(physical, d)
	}
	if len(physical) == 0 {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder %s --all-physical: no attached physical device found", cmdName)
	}
	failed := 0
	for _, d := range physical {
		ref := d.UUID
		if d.Alias != "" {
			ref = d.Alias
		}
		a := map[string]any{
			"device": d.UUID,
			"path":   path,
			"owner":  owner,
		}
		for k, v := range extra {
			a[k] = v
		}
		res, err := postTool(ctx, mcpTool, a)
		switch {
		case err != nil:
			failed++
			fmt.Printf("%s: FAIL %v\n", ref, err)
		case res.IsError:
			failed++
			fmt.Printf("%s: FAIL %s\n", ref, res.firstText())
		default:
			fmt.Printf("%s: OK\n", ref)
		}
	}
	if failed > 0 {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder %s --all-physical: %d/%d device(s) failed", cmdName, failed, len(physical))
	}
}

// daemonExitCode maps a postTool error to a cliexit code. *daemonError
// goes through cliexit.MapDaemonError; everything else is generic.
func daemonExitCode(err error) int {
	if de, ok := asDaemonError(err); ok {
		return cliexit.MapDaemonError(de.StatusCode, de.ErrorCode, de.ErrorMessage)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return cliexit.ExitTimeout
	}
	return cliexit.ExitGeneric
}

// reserveViaDaemon parses an --on predicate, posts to /api/v1/reserve so
// the daemon resolves+acquires atomically, and returns the canonical
// alias from the response. Used by `spyder run --on PREDICATE` to close
// the resolve→release→re-acquire race window in the previous workaround
// pattern (🎯T38).
func reserveViaDaemon(predicate, owner string) (string, error) {
	sel, perr := selector.ParseSelectorString(predicate)
	if perr != nil {
		return "", fmt.Errorf("parse selector: %w", perr)
	}
	selBytes, merr := json.Marshal(sel)
	if merr != nil {
		return "", fmt.Errorf("marshal selector: %w", merr)
	}
	args := map[string]any{
		"selector": string(selBytes),
		"owner":    owner,
		"note":     "spyder run --on",
	}
	ctx, cancel := clitimeout.Context(clitimeout.DefaultReserve)
	defer cancel()
	res, err := postTool(ctx, "reserve", args)
	if err != nil {
		return "", err
	}
	if res.IsError {
		return "", errors.New(res.firstText())
	}
	var reservation struct {
		Device string `json:"device"`
	}
	if err := json.Unmarshal([]byte(res.firstText()), &reservation); err != nil {
		return "", fmt.Errorf("parse reserve response: %w", err)
	}
	if reservation.Device == "" {
		return "", errors.New("daemon returned empty device alias")
	}
	return reservation.Device, nil
}

// --- subcommand implementations -------------------------------------

func runDevices(args []string) {
	pf, ctx, cancel := setupCommand("devices", args, []string{"--platform"}, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	a := map[string]any{}
	if p := pf.flags["--platform"]; p != "" {
		a["platform"] = p
	}
	dispatchAndExit(ctx, "devices", a, pf.bools["--json"], false)
}

func runResolve(args []string) {
	pf, ctx, cancel := setupCommand("resolve", args, []string{"--on"}, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()

	onPredicate := pf.flags["--on"]
	switch {
	case onPredicate != "" && len(pf.positional) > 0:
		fatalUsage("resolve", fmt.Errorf("supply either a positional name or --on PREDICATE, not both"))
	case onPredicate != "":
		sel, perr := selector.ParseSelectorString(onPredicate)
		if perr != nil {
			cliexit.Errorf(cliexit.ExitSelectorNotSupported,
				"spyder resolve: --on: %v", perr)
		}
		selBytes, merr := json.Marshal(sel)
		if merr != nil {
			cliexit.Errorf(cliexit.ExitGeneric,
				"spyder resolve: marshal selector: %v", merr)
		}
		dispatchAndExit(ctx, "resolve",
			map[string]any{"selector": string(selBytes)},
			pf.bools["--json"], false)
	case len(pf.positional) == 1:
		name := pf.positional[0]
		// 🎯T38.3: distinguish three cases:
		//  1. Known alias (or raw UUID matching a known device) → daemon
		//     resolve with `name`, return inventory entry, exit 0.
		//  2. Predicate (contains '=' or other selector grammar) → parse;
		//     resolve via daemon's selector path, exit 0 on match. Bad
		//     parse → exit 15.
		//  3. Neither alias nor parseable predicate → exit 15. Distinct
		//     from exit 1 so scripts can fall through to platform-specific
		//     tooling rather than retrying. The previous echo-back behavior
		//     (synthetic android-serial classification) silently
		//     misclassified arbitrary strings; that path is gone for the
		//     CLI surface (the MCP `resolve` tool retains it for legacy
		//     callers — see STABILITY.md).
		invStore := inventory.New()
		if _, ok := invStore.Lookup(name); ok {
			dispatchAndExit(ctx, "resolve",
				map[string]any{"name": name},
				pf.bools["--json"], false)
			return
		}
		if looksLikeSelector(name) {
			sel, perr := selector.ParseSelectorString(name)
			if perr != nil {
				cliexit.Errorf(cliexit.ExitSelectorNotSupported,
					"spyder resolve: %q is not a known alias and not a parseable selector predicate: %v",
					name, perr)
			}
			selBytes, merr := json.Marshal(sel)
			if merr != nil {
				cliexit.Errorf(cliexit.ExitGeneric,
					"spyder resolve: marshal selector: %v", merr)
			}
			dispatchAndExit(ctx, "resolve",
				map[string]any{"selector": string(selBytes)},
				pf.bools["--json"], false)
			return
		}
		cliexit.Errorf(cliexit.ExitSelectorNotSupported,
			"spyder resolve: %q is not a known alias and not a parseable selector predicate (no '=' found)",
			name)
	default:
		fatalUsage("resolve", fmt.Errorf("supply a name (positional) or --on PREDICATE"))
	}
}

// looksLikeSelector returns true when s contains a selector-grammar
// separator ('=' or comma between key/value tokens). Aliases are
// short identifiers with no '=' so this heuristic doesn't false-match.
func looksLikeSelector(s string) bool {
	return strings.ContainsAny(s, "=")
}

func runAgent(args []string) {
	budget := clitimeout.DefaultInstall + verbTimeoutMargin
	if v := lookupVerb("agent_retry"); v != nil && v.Deadline > 0 {
		budget = v.Deadline + verbTimeoutMargin
	}
	pf, ctx, cancel := setupCommand("agent", args, nil, []string{"--json"}, budget)
	defer cancel()
	if len(pf.positional) < 2 || pf.positional[0] != "retry" {
		fatalUsage("agent", fmt.Errorf("usage: spyder agent retry <device>"))
	}
	dispatchAndExit(ctx, "agent_retry",
		map[string]any{"device": strings.Join(pf.positional[1:], " ")},
		pf.bools["--json"], false)
}

func runDeviceState(args []string) {
	pf, ctx, cancel := setupCommand("device-state", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	requirePositional("device-state", pf, 1)
	dispatchAndExit(ctx, "device_state",
		map[string]any{"device": pf.positional[0]},
		pf.bools["--json"], false)
}

func runBatteryHistory(args []string) {
	pf, ctx, cancel := setupCommand("battery-history", args,
		[]string{"--since", "--until", "--device", "--bucket-s"},
		[]string{"--json", "--sample"}, clitimeout.DefaultRead)
	defer cancel()
	a := map[string]any{}
	if s := pf.flags["--since"]; s != "" {
		a["since"] = s
	}
	if u := pf.flags["--until"]; u != "" {
		a["until"] = u
	}
	if d := pf.flags["--device"]; d != "" {
		a["device"] = d
	}
	if b := pf.flags["--bucket-s"]; b != "" {
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil {
			fatalUsage("battery-history", fmt.Errorf("--bucket-s: %v", err))
		}
		a["bucket_s"] = n
	}
	if pf.bools["--sample"] {
		a["sample"] = true
	}
	dispatchAndExit(ctx, "battery_history", a, pf.bools["--json"], false)
}

func runScreenshot(args []string) {
	pf, ctx, cancel := setupCommand("screenshot", args, []string{"--output", "--display", "--as"}, nil, clitimeout.DefaultScreenshot)
	defer cancel()
	requirePositional("screenshot", pf, 1)
	dev := pf.positional[0]
	// inline: the CLI writes the file itself (possibly on a different
	// host than the daemon), so it needs the image bytes, not the
	// daemon-side path the tool returns by default (🎯T114).
	a := map[string]any{"device": dev, "inline": true}
	if d := pf.flags["--display"]; d != "" {
		a["display"] = d
	}
	if o := pf.flags["--as"]; o != "" {
		a["owner"] = o
	} else {
		a["owner"] = deriveOwner("")
	}

	res, err := postTool(ctx, "screenshot", a)
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder screenshot: %v", err)
	}
	if res.IsError {
		text := res.firstText()
		cliexit.Errorf(cliexit.MapDaemonError(0, "", text), "%s", text)
	}
	png, mime, ok := res.firstImage()
	if !ok {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder screenshot: no image in response")
	}
	output := pf.flags["--output"]
	if output == "" {
		output = fmt.Sprintf("%s-%s.png",
			sanitizeFilenameComponent(dev),
			time.Now().Format("20060102-150405"))
	}
	if err := os.WriteFile(output, png, 0o644); err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder screenshot: writing %s: %v", output, err)
	}
	// Screenshot's true output is the file. Print the path on stdout
	// so scripts can capture it (`OUT=$(spyder screenshot iPad)`); the
	// human-readable size+mime line goes to stderr only under -v.
	fmt.Println(output)
	if verbose(pf) {
		fmt.Fprintf(os.Stderr, "wrote %s (%d bytes, %s)\n", output, len(png), mime)
	}
}

func runListApps(args []string) {
	pf, ctx, cancel := setupCommand("list-apps", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	requirePositional("list-apps", pf, 1)
	dispatchAndExit(ctx, "list_apps",
		map[string]any{"device": pf.positional[0]},
		pf.bools["--json"], false)
}

func runLaunchApp(args []string) {
	pf, ctx, cancel := setupCommand("launch-app", args, []string{"--as"}, nil, clitimeout.DefaultLaunch)
	defer cancel()
	requirePositional("launch-app", pf, 2)
	a := map[string]any{
		"device":    pf.positional[0],
		"bundle_id": pf.positional[1],
	}
	if o := pf.flags["--as"]; o != "" {
		a["owner"] = o
	} else {
		a["owner"] = deriveOwner("")
	}
	dispatchAndExit(ctx, "launch_app", a, false, !verbose(pf))
}

func runInstalledVersion(args []string) {
	pf, ctx, cancel := setupCommand("installed-version", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	requirePositional("installed-version", pf, 2)
	dispatchAndExit(ctx, "installed_version", map[string]any{"device": pf.positional[0], "bundle_id": pf.positional[1]}, true, false)
}

func runIsRunning(args []string) {
	pf, ctx, cancel := setupCommand("is-running", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	requirePositional("is-running", pf, 2)

	res, err := postTool(ctx, "is_running", map[string]any{
		"device":    pf.positional[0],
		"bundle_id": pf.positional[1],
	})
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder is-running: %v", err)
	}
	text := res.firstText()
	if res.IsError {
		cliexit.Errorf(cliexit.MapDaemonError(0, "", text), "%s", text)
	}

	var out struct {
		State string `json:"state"`
		PID   int    `json:"pid,omitempty"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder is-running: parse: %v", err)
	}

	if pf.bools["--json"] {
		fmt.Println(text)
	}

	switch out.State {
	case "running":
		if !pf.bools["--json"] {
			fmt.Printf("running pid=%d\n", out.PID)
		}
		os.Exit(cliexit.ExitOK)
	case "not_running":
		if !pf.bools["--json"] {
			fmt.Println("not running")
		}
		os.Exit(cliexit.ExitAppNotRunning)
	case "not_installed":
		if !pf.bools["--json"] {
			fmt.Println("not installed")
		}
		os.Exit(cliexit.ExitAppNotInstalled)
	default:
		cliexit.Errorf(cliexit.ExitGeneric, "spyder is-running: unexpected state %q", out.State)
	}
}

func runTerminateApp(args []string) {
	pf, ctx, cancel := setupCommand("terminate-app", args, []string{"--as"}, nil, clitimeout.DefaultLaunch)
	defer cancel()
	requirePositional("terminate-app", pf, 2)
	a := map[string]any{
		"device":    pf.positional[0],
		"bundle_id": pf.positional[1],
	}
	if o := pf.flags["--as"]; o != "" {
		a["owner"] = o
	} else {
		a["owner"] = deriveOwner("")
	}
	dispatchAndExit(ctx, "terminate_app", a, false, !verbose(pf))
}

func runInstall(args []string) {
	pf, ctx, cancel := setupCommand("install", args, []string{"--as"}, []string{"--all-physical", "--allow-downgrade"}, clitimeout.DefaultInstall)
	defer cancel()
	device, files := splitDeviceAndFiles("install", pf)
	if d := artifactInstallTimeout(pf, clitimeout.DefaultInstall, files, false); d != clitimeout.DefaultInstall {
		cancel()
		ctx, cancel = clitimeout.Context(d)
		defer cancel()
	}
	owner := pf.flags["--as"]
	if owner == "" {
		owner = deriveOwner("")
	}
	extra := map[string]any{}
	if pf.bools["--allow-downgrade"] {
		extra["allow_downgrade"] = true
	}
	if len(files) > 1 {
		extra["parts"] = files[1:]
	}
	if pf.bools["--all-physical"] {
		fanOutPhysical(ctx, "install", "install_app", files[0], owner, extra)
		return
	}
	a := map[string]any{
		"device": device,
		"path":   files[0],
		"owner":  owner,
	}
	for k, v := range extra {
		a[k] = v
	}
	dispatchAndExit(ctx, "install_app", a, false, !verbose(pf))
}

// splitDeviceAndFiles reads `<device> <app> [part...]`, or
// `<app> [part...]` under --all-physical, and makes the file paths
// absolute: the daemon resolves relative paths against its own working
// directory, not the caller's. Extra parts are an app's OBB files
// (🎯T197); without them the daemon finds the ones beside the APK.
func splitDeviceAndFiles(name string, pf parsedFlags) (string, []string) {
	pos := pf.positional
	device := ""
	if !pf.bools["--all-physical"] {
		if len(pos) < 2 {
			requirePositional(name, pf, 2)
		}
		device, pos = pos[0], pos[1:]
	} else if len(pos) < 1 {
		requirePositional(name, pf, 1)
	}
	files := make([]string, 0, len(pos))
	for _, p := range pos {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		files = append(files, p)
	}
	return device, files
}

func runUninstall(args []string) {
	pf, ctx, cancel := setupCommand("uninstall", args, []string{"--as"}, nil, clitimeout.DefaultInstall)
	defer cancel()
	requirePositional("uninstall", pf, 2)
	a := map[string]any{
		"device":    pf.positional[0],
		"bundle_id": pf.positional[1],
	}
	if o := pf.flags["--as"]; o != "" {
		a["owner"] = o
	} else {
		a["owner"] = deriveOwner("")
	}
	dispatchAndExit(ctx, "uninstall_app", a, false, !verbose(pf))
}

func runDeploy(args []string) {
	pf, ctx, cancel := setupCommand("deploy", args, []string{"--as", "--bundle-id"}, []string{"--all-physical", "--allow-downgrade"}, clitimeout.DefaultDeploy)
	defer cancel()
	device, files := splitDeviceAndFiles("deploy", pf)
	if d := artifactInstallTimeout(pf, clitimeout.DefaultDeploy, files, true); d != clitimeout.DefaultDeploy {
		cancel()
		ctx, cancel = clitimeout.Context(d)
		defer cancel()
	}
	owner := pf.flags["--as"]
	if owner == "" {
		owner = deriveOwner("")
	}
	extra := map[string]any{}
	if pf.bools["--allow-downgrade"] {
		extra["allow_downgrade"] = true
	}
	if bid := pf.flags["--bundle-id"]; bid != "" {
		extra["bundle_id"] = bid
	}
	if len(files) > 1 {
		extra["parts"] = files[1:]
	}
	if pf.bools["--all-physical"] {
		fanOutPhysical(ctx, "deploy", "deploy_app", files[0], owner, extra)
		return
	}
	a := map[string]any{
		"device": device,
		"path":   files[0],
		"owner":  owner,
	}
	for k, v := range extra {
		a[k] = v
	}
	dispatchAndExit(ctx, "deploy_app", a, false, !verbose(pf))
}

func runLaunchPlayer(args []string) {
	pf, ctx, cancel := setupCommand("launch-player", args, []string{"--as", "--server", "--path"}, nil, clitimeout.DefaultDeploy)
	defer cancel()
	requirePositional("launch-player", pf, 1)
	a := map[string]any{
		"device": pf.positional[0],
	}
	if o := pf.flags["--as"]; o != "" {
		a["owner"] = o
	} else {
		a["owner"] = deriveOwner("")
	}
	if s := pf.flags["--server"]; s != "" {
		a["server"] = s
	}
	if p := pf.flags["--path"]; p != "" {
		a["path"] = p
	}
	dispatchAndExit(ctx, "launch_player", a, true, false)
}

func runReserve(args []string) {
	// --tag may be repeated; parseFlags only handles single-value flags, so
	// we pre-scan for --tag values before passing to parseFlags.
	var tagValues []string
	filteredArgs := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--tag" {
			if i+1 >= len(args) {
				fatalUsage("reserve", fmt.Errorf("--tag requires a value"))
			}
			tagValues = append(tagValues, args[i+1])
			i++
			continue
		}
		filteredArgs = append(filteredArgs, args[i])
	}

	pf, ctx, cancel := setupCommand("reserve", filteredArgs,
		[]string{"--as", "--ttl", "--note", "--selector", "--on", "--platform", "--model", "--wait"},
		nil,
		clitimeout.DefaultReserve,
	)
	defer cancel()

	a := map[string]any{}
	a["owner"] = deriveOwner(pf.flags["--as"])

	// Determine reservation target: positional device, --on PREDICATE,
	// --selector JSON, or shorthand flags. Mutually exclusive.
	selectorJSON := pf.flags["--selector"]
	onPredicate := pf.flags["--on"]
	platform := pf.flags["--platform"]
	model := pf.flags["--model"]

	literalDevice := ""
	if len(pf.positional) > 0 {
		literalDevice = pf.positional[0]
	}

	hasShorthand := platform != "" || len(tagValues) > 0 || model != ""
	hasSelectorish := selectorJSON != "" || onPredicate != "" || hasShorthand

	switch {
	case literalDevice != "" && hasSelectorish:
		fatalUsage("reserve", fmt.Errorf("supply either a positional device or selector flags, not both"))

	case selectorJSON != "" && (onPredicate != "" || hasShorthand):
		fatalUsage("reserve", fmt.Errorf("--selector and other selector flags (--on, --platform, --model, --tag) are mutually exclusive"))

	case onPredicate != "" && hasShorthand:
		fatalUsage("reserve", fmt.Errorf("--on and shorthand flags (--platform, --model, --tag) are mutually exclusive"))

	case literalDevice != "":
		a["device"] = literalDevice

	case onPredicate != "":
		// 🎯T37.4: parse --on PREDICATE into a Selector and marshal as JSON.
		sel, perr := selector.ParseSelectorString(onPredicate)
		if perr != nil {
			fatalUsage("reserve", fmt.Errorf("--on: %v", perr))
		}
		selBytes, merr := json.Marshal(sel)
		if merr != nil {
			fatalUsage("reserve", fmt.Errorf("--on: marshal: %v", merr))
		}
		a["selector"] = string(selBytes)

	case selectorJSON != "":
		a["selector"] = selectorJSON

	case hasShorthand:
		if platform == "" {
			fatalUsage("reserve", fmt.Errorf("--platform is required when using selector shorthand flags"))
		}
		sel := map[string]any{"platform": platform}
		if model != "" {
			sel["model_family"] = model
		}
		if len(tagValues) > 0 {
			sel["tags"] = tagValues
		}
		selBytes, merr := json.Marshal(sel)
		if merr != nil {
			fatalUsage("reserve", fmt.Errorf("building selector: %v", merr))
		}
		a["selector"] = string(selBytes)

	default:
		fatalUsage("reserve", fmt.Errorf("supply a device (positional), --on PREDICATE, --selector JSON, or --platform/--model/--tag"))
	}

	if v := pf.flags["--ttl"]; v != "" {
		n, perr := parsePositiveInt(v)
		if perr != nil {
			fatalUsage("reserve", fmt.Errorf("--ttl: %v", perr))
		}
		a["ttl_seconds"] = n
	}
	if v := pf.flags["--note"]; v != "" {
		a["note"] = v
	}
	if v := pf.flags["--wait"]; v != "" {
		wait, perr := time.ParseDuration(v)
		if perr != nil || wait <= 0 {
			fatalUsage("reserve", fmt.Errorf("--wait: want a positive duration such as 45m, got %q", v))
		}
		cancel()
		reserveWaiting(a, wait, verbose(pf))
		return
	}
	dispatchAndExit(ctx, "reserve", a, false, !verbose(pf))
}

// reservePollTimeout bounds one reserve call while queued: the daemon
// holds each call up to 20s.
const reservePollTimeout = 45 * time.Second

// reserveWaiting queues for a device (first come, first served) and
// prints the caller's place on stderr whenever it changes, until the
// reservation is granted or wait runs out.
func reserveWaiting(a map[string]any, wait time.Duration, loud bool) {
	a["wait_seconds"] = int(wait.Seconds())
	last := ""
	for {
		ctx, cancel := clitimeout.Context(reservePollTimeout)
		res, err := postTool(ctx, "reserve", a)
		cancel()
		if err != nil {
			cliexit.Errorf(daemonExitCode(err), "spyder reserve: %v", err)
		}
		if res.IsError {
			renderResult(res, false, false)
			return
		}
		var st struct {
			Queued   bool   `json:"queued"`
			Ticket   string `json:"ticket"`
			Want     string `json:"want"`
			Position int    `json:"position"`
			Waiting  int    `json:"waiting"`
			Estimate *int   `json:"estimated_wait_seconds"`
			Blocked  string `json:"blocked"`
		}
		if json.Unmarshal([]byte(res.firstText()), &st) != nil || !st.Queued {
			if last != "" {
				fmt.Fprintln(os.Stderr, "spyder reserve: granted")
			}
			renderResult(res, false, !loud)
			return
		}
		a["ticket"] = st.Ticket
		line := fmt.Sprintf("queued for %s: position %d of %d", st.Want, st.Position, st.Waiting)
		if st.Estimate != nil {
			line += fmt.Sprintf(", about %s", (time.Duration(*st.Estimate) * time.Second).Round(time.Minute))
		}
		if st.Blocked != "" {
			line += " (" + st.Blocked + ")"
		}
		if line != last {
			fmt.Fprintln(os.Stderr, "spyder reserve: "+line)
			last = line
		}
	}
}

func runRelease(args []string) {
	pf, ctx, cancel := setupCommand("release", args, []string{"--as"}, nil, clitimeout.DefaultReserve)
	defer cancel()
	requirePositional("release", pf, 1)
	a := map[string]any{
		"device": pf.positional[0],
		"owner":  deriveOwner(pf.flags["--as"]),
	}
	dispatchAndExit(ctx, "release", a, false, !verbose(pf))
}

func runRenew(args []string) {
	pf, ctx, cancel := setupCommand("renew", args, []string{"--as", "--ttl"}, nil, clitimeout.DefaultReserve)
	defer cancel()
	requirePositional("renew", pf, 1)
	a := map[string]any{
		"device": pf.positional[0],
		"owner":  deriveOwner(pf.flags["--as"]),
	}
	if v := pf.flags["--ttl"]; v != "" {
		n, perr := parsePositiveInt(v)
		if perr != nil {
			fatalUsage("renew", fmt.Errorf("--ttl: %v", perr))
		}
		a["ttl_seconds"] = n
	}
	dispatchAndExit(ctx, "renew", a, false, !verbose(pf))
}

func runReservations(args []string) {
	pf, ctx, cancel := setupCommand("reservations", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	dispatchAndExit(ctx, "reservations", map[string]any{}, pf.bools["--json"], false)
}

// runRuns dispatches `spyder runs <subcommand>` — a two-level
// subcommand group for run-artefact inspection. Kept close to the
// flat-subcommand style above; each leaf is a tiny REST wrapper.
func runRuns(args []string) {
	if len(args) == 0 {
		fatalUsage("runs", fmt.Errorf("missing subcommand — expected list|show|artefacts"))
	}
	switch args[0] {
	case "list":
		runRunsList(args[1:])
	case "show":
		runRunsShow(args[1:])
	case "artefacts":
		runRunsArtefacts(args[1:])
	default:
		fatalUsage("runs", fmt.Errorf("unknown subcommand %q — expected list|show|artefacts", args[0]))
	}
}

func runRunsList(args []string) {
	pf, ctx, cancel := setupCommand("runs", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	dispatchAndExit(ctx, "runs_list", map[string]any{}, pf.bools["--json"], false)
}

func runRunsShow(args []string) {
	pf, ctx, cancel := setupCommand("runs", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("runs", fmt.Errorf("show expects one run-id"))
	}
	dispatchAndExit(ctx, "runs_show",
		map[string]any{"run_id": pf.positional[0]},
		pf.bools["--json"], false)
}

// runRunsArtefacts reuses runs_show and extracts just the artefacts
// array so scripts can pipe it. Defaults to a tabular render; --json
// emits the raw array.
func runRunsArtefacts(args []string) {
	pf, ctx, cancel := setupCommand("runs", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("runs", fmt.Errorf("artefacts expects one run-id"))
	}
	res, err := postTool(ctx, "runs_show", map[string]any{"run_id": pf.positional[0]})
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder runs artefacts: %v", err)
	}
	if res.IsError {
		text := res.firstText()
		cliexit.Errorf(cliexit.MapDaemonError(0, "", text), "%s", text)
	}
	var run struct {
		ID        string `json:"id"`
		Artefacts []struct {
			Name      string `json:"name"`
			Source    string `json:"source"`
			MIMEType  string `json:"mime_type"`
			Size      int64  `json:"size"`
			CreatedAt string `json:"created_at"`
		} `json:"artefacts"`
	}
	if err := json.Unmarshal([]byte(res.firstText()), &run); err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder runs artefacts: parse: %v", err)
	}
	if pf.bools["--json"] {
		data, _ := json.MarshalIndent(run.Artefacts, "", "  ")
		fmt.Println(string(data))
		return
	}
	if len(run.Artefacts) == 0 {
		fmt.Printf("no artefacts recorded for %s\n", run.ID)
		return
	}
	fmt.Printf("%-40s %-12s %-20s %10s %s\n", "NAME", "SOURCE", "MIME", "SIZE", "CREATED")
	for _, a := range run.Artefacts {
		fmt.Printf("%-40s %-12s %-20s %10d %s\n",
			a.Name, a.Source, a.MIMEType, a.Size, a.CreatedAt)
	}
}

func runRotate(args []string) {
	pf, ctx, cancel := setupCommand("rotate", args, []string{"--to", "--as"}, nil, clitimeout.DefaultLaunch)
	defer cancel()
	requirePositional("rotate", pf, 1)
	orientation := pf.flags["--to"]
	if orientation == "" {
		fatalUsage("rotate", fmt.Errorf("--to is required (portrait, landscape-left, landscape-right, portrait-upside-down)"))
	}
	a := map[string]any{
		"device":      pf.positional[0],
		"orientation": orientation,
	}
	if o := pf.flags["--as"]; o != "" {
		a["owner"] = o
	} else {
		a["owner"] = deriveOwner("")
	}
	dispatchAndExit(ctx, "rotate", a, false, !verbose(pf))
}

func runPosture(args []string) {
	pf, ctx, cancel := setupCommand("posture", args, []string{"--as"}, []string{"--json"}, clitimeout.DefaultLaunch)
	defer cancel()
	if n := len(pf.positional); n < 1 || n > 2 {
		cliexit.Errorf(cliexit.ExitUsage, "posture: expected <device> [state], got %d positional arg(s)\n%s", n, lookupCLI("posture").usage)
	}
	a := map[string]any{"device": pf.positional[0]}
	if len(pf.positional) > 1 {
		a["state"] = pf.positional[1]
		if o := pf.flags["--as"]; o != "" {
			a["owner"] = o
		} else {
			a["owner"] = deriveOwner("")
		}
	}
	dispatchAndExit(ctx, "posture", a, pf.bools["--json"], false)
}

func runIdleHalt(args []string) {
	pf, ctx, cancel := setupCommand("idle-halt", args, []string{"--for", "--reason", "--as"}, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	a := map[string]any{}
	switch {
	case len(pf.positional) == 0 || (len(pf.positional) == 1 && pf.positional[0] == "status"):
	case len(pf.positional) == 2 && (pf.positional[0] == "keep" || pf.positional[0] == "unkeep"):
		a["action"], a["device"] = pf.positional[0], pf.positional[1]
		if pf.positional[0] == "keep" {
			if v := pf.flags["--for"]; v != "" {
				a["for"] = v
			}
			if v := pf.flags["--reason"]; v != "" {
				a["reason"] = v
			}
			a["owner"] = deriveOwner(pf.flags["--as"])
		}
	default:
		cliexit.Errorf(cliexit.ExitUsage, "idle-halt: expected status, keep <device> or unkeep <device>\n%s", lookupCLI("idle-halt").usage)
	}
	dispatchAndExit(ctx, "idle_halt", a, true, false)
}

func runCrashes(args []string) {
	pf, ctx, cancel := setupCommand("crashes", args, []string{"--since", "--process", "--bundle-id", "--as"}, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	requirePositional("crashes", pf, 1)
	a := map[string]any{"device": pf.positional[0]}
	if s := pf.flags["--since"]; s != "" {
		a["since"] = s
	}
	if p := pf.flags["--process"]; p != "" {
		a["process"] = p
	}
	if b := pf.flags["--bundle-id"]; b != "" {
		a["bundle_id"] = b
	}
	if o := pf.flags["--as"]; o != "" {
		a["owner"] = o
	}
	dispatchAndExit(ctx, "crashes", a, pf.bools["--json"], false)
}

// --- sim subcommands ------------------------------------------------

// runSim dispatches `spyder sim <subcommand>` for iOS simulator lifecycle.
func runSim(args []string) {
	if len(args) == 0 {
		fatalUsage("sim", fmt.Errorf("missing subcommand — expected acquire|release|renew|leases|inventory|prune|prune-runtimes|claim|unclaim|list|create|boot|shutdown|delete"))
	}
	switch args[0] {
	case "acquire":
		runSimAcquire(args[1:])
	case "release":
		runSimLeaseRef("sim_release", args[1:])
	case "renew":
		runSimLeaseRef("sim_renew", args[1:])
	case "leases":
		pf, ctx, cancel := setupCommand("sim", args[1:], nil, []string{"--json"}, clitimeout.DefaultRead)
		defer cancel()
		dispatchAndExit(ctx, "sim_leases", map[string]any{}, pf.bools["--json"], false)
	case "inventory":
		pf, ctx, cancel := setupCommand("sim", args[1:], nil, []string{"--json"}, clitimeout.DefaultLaunch)
		defer cancel()
		dispatchAndExit(ctx, "sim_inventory", map[string]any{}, pf.bools["--json"], false)
	case "prune":
		runSimPrune("sim_prune", args[1:])
	case "prune-runtimes":
		runSimPrune("sim_prune_runtimes", args[1:])
	case "claim", "unclaim":
		runSimClaim(args[0], args[1:])
	case "list":
		runSimList(args[1:])
	case "create":
		runSimCreate(args[1:])
	case "boot":
		runSimBoot(args[1:])
	case "shutdown":
		runSimShutdown(args[1:])
	case "delete":
		runSimDelete(args[1:])
	default:
		fatalUsage("sim", fmt.Errorf("unknown subcommand %q — expected acquire|release|renew|leases|inventory|prune|prune-runtimes|claim|unclaim|list|create|boot|shutdown|delete", args[0]))
	}
}

// runSimAcquire leases a simulator (🎯T188):
// spyder sim acquire <device-type> [--runtime R] [--name N] [--ttl S] [--as OWNER] [--json]
func runSimAcquire(args []string) {
	pf, ctx, cancel := setupCommand("sim", args, []string{"--runtime", "--name", "--ttl", "--as", "--project"}, []string{"--json"}, clitimeout.DefaultInstall)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("sim", fmt.Errorf("acquire: expected <device-type> (identifier or name, e.g. \"iPhone 16 Pro\")"))
	}
	a := map[string]any{
		"device_type": pf.positional[0],
		"owner":       deriveOwner(pf.flags["--as"]),
		"project":     deriveProject(pf.flags["--project"]),
	}
	if v := pf.flags["--runtime"]; v != "" {
		a["runtime"] = v
	}
	if v := pf.flags["--name"]; v != "" {
		a["name"] = v
	}
	if v := pf.flags["--ttl"]; v != "" {
		n, err := parsePositiveInt(v)
		if err != nil {
			fatalUsage("sim", fmt.Errorf("acquire --ttl: %v", err))
		}
		a["ttl_s"] = n
	}
	// 🎯T307: tell the daemon who is asking. The requester is this CLI's
	// parent (the agent's shell or the agent), not the CLI itself.
	res, err := postToolHeader(ctx, "sim_acquire", a, requesterHeader())
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder sim_acquire: %v", err)
	}
	renderResult(res, pf.bools["--json"], false)
}

// requesterHeader tells the daemon who is asking (🎯T307): this CLI's
// parent process, not the CLI itself. Nil when nothing is known.
func requesterHeader() http.Header {
	who := requester.FromCLI(requester.System(), os.Getppid(), os.Getenv)
	if who == nil {
		return nil
	}
	return http.Header{requester.Header: {requester.Encode(*who)}}
}

// deriveProject is --project, else the git toplevel of the cwd, else
// the cwd: what sim_acquire records so disk use can be blamed (🎯T189).
func deriveProject(supplied string) string {
	if supplied != "" {
		return supplied
	}
	if out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output(); err == nil {
		if top := strings.TrimSpace(string(out)); top != "" {
			return top
		}
	}
	wd, _ := os.Getwd()
	return wd
}

// parseIdle reads --idle: "7d", "36h", or a bare number of days.
func parseIdle(v string) (float64, error) {
	if d, ok := strings.CutSuffix(v, "d"); ok {
		return strconv.ParseFloat(d, 64)
	}
	if strings.HasSuffix(v, "h") || strings.HasSuffix(v, "m") {
		dur, err := time.ParseDuration(v)
		if err != nil {
			return 0, err
		}
		return dur.Hours() / 24, nil
	}
	return strconv.ParseFloat(v, 64)
}

// runSimPrune handles `spyder sim prune --unowned [--idle 7d]` and
// `spyder sim prune-runtimes [--include-newest]`. Both list candidates
// unless --yes is given; --dry-run forces a listing.
func runSimPrune(verb string, args []string) {
	pf, ctx, cancel := setupCommand("sim", args, []string{"--idle", "--as"},
		[]string{"--unowned", "--dry-run", "--yes", "--include-newest", "--json"}, clitimeout.DefaultInstall)
	defer cancel()
	if len(pf.positional) != 0 {
		fatalUsage("sim", fmt.Errorf("%s takes no positional arguments", strings.TrimPrefix(verb, "sim_")))
	}
	a := map[string]any{"dry_run": pf.bools["--dry-run"] || !pf.bools["--yes"]}
	if pf.bools["--yes"] {
		a["owner"] = deriveOwner(pf.flags["--as"])
	}
	if verb == "sim_prune" {
		if !pf.bools["--unowned"] {
			fatalUsage("sim", fmt.Errorf("prune: --unowned is required (only unowned devices are pruned)"))
		}
		a["unowned"] = true
		if v := pf.flags["--idle"]; v != "" {
			days, err := parseIdle(v)
			if err != nil || days < 0 {
				fatalUsage("sim", fmt.Errorf("prune --idle %q: want e.g. 7d, 36h or 7", v))
			}
			a["idle_days"] = days
		}
	} else {
		a["include_newest"] = pf.bools["--include-newest"]
	}
	dispatchAndExit(ctx, verb, a, pf.bools["--json"], false)
}

// runSimClaim handles `spyder sim claim|unclaim <udid|avd> [--as OWNER]`.
func runSimClaim(sub string, args []string) {
	pf, ctx, cancel := setupCommand("sim", args, []string{"--as", "--project", "--note"}, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("sim", fmt.Errorf("%s: expected <udid|avd-name>", sub))
	}
	a := map[string]any{"id": pf.positional[0], "owner": deriveOwner(pf.flags["--as"])}
	if sub == "claim" {
		if v := pf.flags["--project"]; v != "" {
			a["project"] = v
		}
		if v := pf.flags["--note"]; v != "" {
			a["note"] = v
		}
	}
	dispatchAndExit(ctx, "sim_"+sub, a, pf.bools["--json"], false)
}

// runSimLeaseRef handles `spyder sim release|renew <lease-id|udid>`.
func runSimLeaseRef(verb string, args []string) {
	pf, ctx, cancel := setupCommand("sim", args, []string{"--as", "--ttl"}, []string{"--json"}, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("sim", fmt.Errorf("%s: expected <lease-id|udid>", strings.TrimPrefix(verb, "sim_")))
	}
	a := map[string]any{
		"lease_id": pf.positional[0],
		"owner":    deriveOwner(pf.flags["--as"]),
	}
	if v := pf.flags["--ttl"]; v != "" && verb == "sim_renew" {
		n, err := parsePositiveInt(v)
		if err != nil {
			fatalUsage("sim", fmt.Errorf("renew --ttl: %v", err))
		}
		a["ttl_s"] = n
	}
	dispatchAndExit(ctx, verb, a, pf.bools["--json"], false)
}

func runSimList(args []string) {
	pf, ctx, cancel := setupCommand("sim", args, []string{"--state"}, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	a := map[string]any{}
	if s := pf.flags["--state"]; s != "" {
		a["state"] = s
	}
	dispatchAndExit(ctx, "sim_list", a, pf.bools["--json"], false)
}

func runSimCreate(args []string) {
	pf, ctx, cancel := setupCommand("sim", args, []string{"--type", "--runtime"}, []string{"--json"}, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("sim", fmt.Errorf("create: expected <name> (with --type and --runtime flags)"))
	}
	deviceType := pf.flags["--type"]
	if deviceType == "" {
		fatalUsage("sim", fmt.Errorf("create: --type <device-type-id> is required"))
	}
	runtime := pf.flags["--runtime"]
	if runtime == "" {
		fatalUsage("sim", fmt.Errorf("create: --runtime <runtime-id> is required"))
	}
	dispatchAndExit(ctx, "sim_create", map[string]any{
		"name":           pf.positional[0],
		"device_type_id": deviceType,
		"runtime_id":     runtime,
	}, pf.bools["--json"], false)
}

func runSimBoot(args []string) {
	pf, ctx, cancel := setupCommand("sim", args, nil, nil, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("sim", fmt.Errorf("boot: expected <udid>"))
	}
	dispatchAndExit(ctx, "sim_boot", map[string]any{"udid": pf.positional[0]}, false, !verbose(pf))
}

func runSimShutdown(args []string) {
	pf, ctx, cancel := setupCommand("sim", args, nil, nil, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("sim", fmt.Errorf("shutdown: expected <udid>"))
	}
	dispatchAndExit(ctx, "sim_shutdown", map[string]any{"udid": pf.positional[0]}, false, !verbose(pf))
}

func runSimDelete(args []string) {
	pf, ctx, cancel := setupCommand("sim", args, nil, nil, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("sim", fmt.Errorf("delete: expected <udid>"))
	}
	dispatchAndExit(ctx, "sim_delete", map[string]any{"udid": pf.positional[0]}, false, !verbose(pf))
}

// --- emu subcommands ------------------------------------------------

// runEmu dispatches `spyder emu <subcommand>` for Android emulator lifecycle.
func runEmu(args []string) {
	if len(args) == 0 {
		fatalUsage("emu", fmt.Errorf("missing subcommand — expected list|create|boot|shutdown|delete"))
	}
	switch args[0] {
	case "list":
		runEmuList(args[1:])
	case "create":
		runEmuCreate(args[1:])
	case "boot":
		runEmuBoot(args[1:])
	case "shutdown":
		runEmuShutdown(args[1:])
	case "delete":
		runEmuDelete(args[1:])
	default:
		fatalUsage("emu", fmt.Errorf("unknown subcommand %q — expected list|create|boot|shutdown|delete", args[0]))
	}
}

func runEmuList(args []string) {
	pf, ctx, cancel := setupCommand("emu", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	dispatchAndExit(ctx, "emu_list", map[string]any{}, pf.bools["--json"], false)
}

func runEmuCreate(args []string) {
	pf, ctx, cancel := setupCommand("emu", args, []string{"--image", "--device"}, []string{"--json"}, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("emu", fmt.Errorf("create: expected <name> (with --image and --device flags)"))
	}
	image := pf.flags["--image"]
	if image == "" {
		fatalUsage("emu", fmt.Errorf("create: --image <system-image-package> is required"))
	}
	deviceProfile := pf.flags["--device"]
	if deviceProfile == "" {
		fatalUsage("emu", fmt.Errorf("create: --device <device-profile> is required"))
	}
	dispatchAndExit(ctx, "emu_create", map[string]any{
		"name":           pf.positional[0],
		"system_image":   image,
		"device_profile": deviceProfile,
	}, pf.bools["--json"], false)
}

func runEmuBoot(args []string) {
	pf, ctx, cancel := setupCommand("emu", args, []string{"--as"}, nil, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("emu", fmt.Errorf("boot: expected <avd-name>"))
	}
	a := map[string]any{
		"name":    pf.positional[0],
		"owner":   deriveOwner(pf.flags["--as"]),
		"project": deriveProject(""),
	}
	// 🎯T307: the daemon records who booted it in sim_leases.
	res, err := postToolHeader(ctx, "emu_boot", a, requesterHeader())
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder emu_boot: %v", err)
	}
	renderResult(res, false, !verbose(pf))
}

func runEmuShutdown(args []string) {
	pf, ctx, cancel := setupCommand("emu", args, nil, nil, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("emu", fmt.Errorf("shutdown: expected <serial> (e.g. emulator-5554)"))
	}
	dispatchAndExit(ctx, "emu_shutdown", map[string]any{"serial": pf.positional[0]}, false, !verbose(pf))
}

func runEmuDelete(args []string) {
	pf, ctx, cancel := setupCommand("emu", args, nil, nil, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("emu", fmt.Errorf("delete: expected <avd-name>"))
	}
	dispatchAndExit(ctx, "emu_delete", map[string]any{"name": pf.positional[0]}, false, !verbose(pf))
}

func runRecord(args []string) {
	pf, ctx, cancel := setupCommand("record", args, []string{"--as"}, []string{"--start", "--stop"}, clitimeout.DefaultRecord)
	defer cancel()
	requirePositional("record", pf, 1)
	dev := pf.positional[0]
	start := pf.bools["--start"]
	stop := pf.bools["--stop"]
	if start == stop {
		fatalUsage("record", fmt.Errorf("exactly one of --start or --stop is required"))
	}
	a := map[string]any{"device": dev}
	if o := pf.flags["--as"]; o != "" {
		a["owner"] = o
	} else {
		a["owner"] = deriveOwner("")
	}
	if start {
		dispatchAndExit(ctx, "record_start", a, false, !verbose(pf))
	} else {
		dispatchAndExit(ctx, "record_stop", a, false, !verbose(pf))
	}
}

func runNet(args []string) {
	pf, ctx, cancel := setupCommand("net", args, []string{"--profile", "--as"}, []string{"--clear"}, clitimeout.DefaultLaunch)
	defer cancel()
	requirePositional("net", pf, 1)
	dev := pf.positional[0]
	profile := pf.flags["--profile"]
	clear := pf.bools["--clear"]

	if profile == "" && !clear {
		fatalUsage("net", fmt.Errorf("supply --profile NAME or --clear"))
	}
	if profile != "" && clear {
		fatalUsage("net", fmt.Errorf("--profile and --clear are mutually exclusive"))
	}

	a := map[string]any{
		"device": dev,
		"owner":  deriveOwner(pf.flags["--as"]),
	}
	if clear {
		a["clear"] = true
	} else {
		a["profile"] = profile
	}
	dispatchAndExit(ctx, "network", a, false, !verbose(pf))
}

// 🎯T111 Android OS control CLI peers (REST → same handlers as MCP).

func runPerfFPS(args []string) {
	// Window can exceed DefaultLaunch; allow up to 3 minutes wall.
	pf, ctx, cancel := setupCommand("perf-fps", args,
		[]string{"--package", "--bundle-id", "--window-sec", "--as"}, []string{"--json"}, 3*time.Minute)
	defer cancel()
	requirePositional("perf-fps", pf, 1)
	pkg := pf.flags["--package"]
	if pkg == "" {
		pkg = pf.flags["--bundle-id"]
	}
	if pkg == "" {
		fatalUsage("perf-fps", fmt.Errorf("--package (or --bundle-id) is required"))
	}
	a := map[string]any{
		"device":  pf.positional[0],
		"package": pkg,
		"owner":   deriveOwner(pf.flags["--as"]),
	}
	if w := pf.flags["--window-sec"]; w != "" {
		if f, err := strconv.ParseFloat(w, 64); err == nil {
			a["window_sec"] = f
		}
	}
	// Data tools always print (JSON or pretty); never quietOnSuccess.
	// quiet would swallow --json local_port/fps payloads (🎯T111/T112).
	dispatchAndExit(ctx, "perf_fps", a, pf.bools["--json"], false)
}

func runPortForward(args []string) {
	if len(args) < 2 {
		fatalUsage("port-forward", fmt.Errorf("usage: spyder port-forward <device> start|stop|list ..."))
	}
	// device is first positional; action is second — parse manually after setup.
	pf, ctx, cancel := setupCommand("port-forward", args,
		[]string{"--device-port", "--local-port", "--as"}, []string{"--json"}, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) < 2 {
		fatalUsage("port-forward", fmt.Errorf("expected <device> start|stop|list"))
	}
	dev := pf.positional[0]
	action := pf.positional[1]
	owner := deriveOwner(pf.flags["--as"])
	jm := pf.bools["--json"]
	switch action {
	case "start":
		dp := pf.flags["--device-port"]
		if dp == "" {
			fatalUsage("port-forward", fmt.Errorf("start requires --device-port"))
		}
		dpi, err := strconv.Atoi(dp)
		if err != nil {
			fatalUsage("port-forward", fmt.Errorf("--device-port: %v", err))
		}
		a := map[string]any{"device": dev, "device_port": float64(dpi), "owner": owner}
		if lp := pf.flags["--local-port"]; lp != "" {
			lpi, err := strconv.Atoi(lp)
			if err != nil {
				fatalUsage("port-forward", fmt.Errorf("--local-port: %v", err))
			}
			a["local_port"] = float64(lpi)
		}
		// Always print: start/list return host_url/local_port JSON; stop confirms.
		dispatchAndExit(ctx, "port_forward_start", a, jm, false)
	case "stop":
		lp := pf.flags["--local-port"]
		if lp == "" {
			fatalUsage("port-forward", fmt.Errorf("stop requires --local-port"))
		}
		lpi, err := strconv.Atoi(lp)
		if err != nil {
			fatalUsage("port-forward", fmt.Errorf("--local-port: %v", err))
		}
		dispatchAndExit(ctx, "port_forward_stop", map[string]any{
			"device": dev, "local_port": float64(lpi), "owner": owner,
		}, jm, false)
	case "list":
		dispatchAndExit(ctx, "port_forward_list", map[string]any{
			"device": dev, "owner": owner,
		}, jm, false)
	default:
		fatalUsage("port-forward", fmt.Errorf("unknown action %q — expected start|stop|list", action))
	}
}

func runInputTap(args []string) {
	pf, ctx, cancel := setupCommand("input-tap", args,
		[]string{"--x", "--y", "--as"}, nil, clitimeout.DefaultLaunch)
	defer cancel()
	requirePositional("input-tap", pf, 1)
	x, y := pf.flags["--x"], pf.flags["--y"]
	if x == "" || y == "" {
		fatalUsage("input-tap", fmt.Errorf("--x and --y are required"))
	}
	xi, err := strconv.Atoi(x)
	if err != nil {
		fatalUsage("input-tap", fmt.Errorf("--x: %v", err))
	}
	yi, err := strconv.Atoi(y)
	if err != nil {
		fatalUsage("input-tap", fmt.Errorf("--y: %v", err))
	}
	dispatchAndExit(ctx, "input_tap", map[string]any{
		"device": pf.positional[0],
		"x":      float64(xi),
		"y":      float64(yi),
		"owner":  deriveOwner(pf.flags["--as"]),
	}, false, !verbose(pf))
}

// runSystemAlert reads the iOS system alert showing on a device, or taps one
// of its buttons with --tap (🎯T154).
func runSystemAlert(args []string) {
	pf, ctx, cancel := setupCommand("system-alert", args,
		[]string{"--tap", "--title-contains", "--wait-ms", "--as"}, []string{"--json"}, clitimeout.DefaultRun)
	defer cancel()
	requirePositional("system-alert", pf, 1)
	button := pf.flags["--tap"]
	if button == "" {
		if pf.flags["--wait-ms"] != "" || pf.flags["--title-contains"] != "" {
			fatalUsage("system-alert", fmt.Errorf("--wait-ms and --title-contains need --tap"))
		}
		dispatchAndExit(ctx, "system_alert", map[string]any{"device": pf.positional[0]}, pf.bools["--json"], false)
		return
	}
	a := map[string]any{"device": pf.positional[0], "button": button, "title_contains": pf.flags["--title-contains"], "owner": deriveOwner(pf.flags["--as"])}
	if w := pf.flags["--wait-ms"]; w != "" {
		ms, err := strconv.Atoi(w)
		if err != nil || ms < 0 {
			fatalUsage("system-alert", fmt.Errorf("--wait-ms: non-negative integer"))
		}
		a["wait_ms"] = float64(ms)
	}
	dispatchAndExit(ctx, "system_alert_tap", a, pf.bools["--json"], false)
}

func runInputSwipe(args []string) {
	pf, ctx, cancel := setupCommand("input-swipe", args,
		[]string{"--x1", "--y1", "--x2", "--y2", "--duration-ms", "--as"}, nil, clitimeout.DefaultLaunch)
	defer cancel()
	requirePositional("input-swipe", pf, 1)
	need := []string{"--x1", "--y1", "--x2", "--y2"}
	for _, k := range need {
		if pf.flags[k] == "" {
			fatalUsage("input-swipe", fmt.Errorf("%s is required", k))
		}
	}
	parse := func(k string) int {
		n, err := strconv.Atoi(pf.flags[k])
		if err != nil {
			fatalUsage("input-swipe", fmt.Errorf("%s: %v", k, err))
		}
		return n
	}
	a := map[string]any{
		"device": pf.positional[0],
		"x1":     float64(parse("--x1")),
		"y1":     float64(parse("--y1")),
		"x2":     float64(parse("--x2")),
		"y2":     float64(parse("--y2")),
		"owner":  deriveOwner(pf.flags["--as"]),
	}
	if d := pf.flags["--duration-ms"]; d != "" {
		di, err := strconv.Atoi(d)
		if err != nil {
			fatalUsage("input-swipe", fmt.Errorf("--duration-ms: %v", err))
		}
		a["duration_ms"] = float64(di)
	}
	dispatchAndExit(ctx, "input_swipe", a, false, !verbose(pf))
}

func runWaitState(args []string) {
	pf, ctx, cancel := setupCommand("wait-state", args,
		[]string{"--session-id", "--device", "--bundle-id", "--slice", "--select", "--timeout-ms", "--poll-ms"},
		[]string{"--json"}, 3*time.Minute)
	defer cancel()
	slice := pf.flags["--slice"]
	if slice == "" {
		fatalUsage("wait-state", fmt.Errorf("--slice is required"))
	}
	a := map[string]any{"slice": slice}
	if sid := pf.flags["--session-id"]; sid != "" {
		a["session_id"] = sid
	}
	if d := pf.flags["--device"]; d != "" {
		a["device"] = d
	}
	if b := pf.flags["--bundle-id"]; b != "" {
		a["bundle_id"] = b
	}
	if sel := pf.flags["--select"]; sel != "" {
		a["select"] = sel
	}
	if v := pf.flags["--timeout-ms"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			fatalUsage("wait-state", fmt.Errorf("--timeout-ms: %v", err))
		}
		a["timeout_ms"] = float64(n)
	}
	if v := pf.flags["--poll-ms"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			fatalUsage("wait-state", fmt.Errorf("--poll-ms: %v", err))
		}
		a["poll_ms"] = float64(n)
	}
	dispatchAndExit(ctx, "wait_state", a, pf.bools["--json"], false)
}

func runDeviceSetting(args []string) {
	pf, ctx, cancel := setupCommand("device-setting", args,
		[]string{"--key", "--value", "--as"}, []string{"--json"}, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) < 2 {
		fatalUsage("device-setting", fmt.Errorf("expected <device> set|restore|get"))
	}
	dev := pf.positional[0]
	action := pf.positional[1]
	key := pf.flags["--key"]
	if key == "" {
		fatalUsage("device-setting", fmt.Errorf("--key is required"))
	}
	a := map[string]any{
		"device": dev,
		"key":    key,
		"owner":  deriveOwner(pf.flags["--as"]),
	}
	switch action {
	case "set":
		if pf.flags["--value"] == "" {
			fatalUsage("device-setting", fmt.Errorf("set requires --value"))
		}
		a["value"] = pf.flags["--value"]
	case "restore":
		a["restore"] = true
	case "get":
		a["get"] = true
	default:
		fatalUsage("device-setting", fmt.Errorf("unknown action %q — expected set|restore|get", action))
	}
	dispatchAndExit(ctx, "device_setting", a, pf.bools["--json"], false)
}

func runAppPerfGet(args []string) {
	pf, ctx, cancel := setupCommand("app-perf-get", args,
		[]string{"--session-id"}, []string{"--json"}, clitimeout.DefaultLaunch)
	defer cancel()
	a := map[string]any{}
	if sid := pf.flags["--session-id"]; sid != "" {
		a["session_id"] = sid
	}
	dispatchAndExit(ctx, "app_perf_get", a, pf.bools["--json"], false)
}

func runLog(args []string) {
	if len(args) > 0 && args[0] == "parse" {
		runLogParse(args[1:])
		return
	}
	// `log` has multiple modes:
	//   - bounded range query (default; DefaultRead timeout)
	//   - live follow (--follow; DefaultLogStream = 0, no timeout)
	//   - managed capture sessions (--capture / --capture-get /
	//     --capture-stop / --capture-list; 🎯T60)
	// Pick the per-mode default after parsing — setupCommand only sets
	// one ceiling, and the user-supplied --timeout always wins anyway.
	pf, ctx, cancel := setupCommand("log", args,
		[]string{"--process", "--bundle-id", "--subsystem", "--tag", "--regex",
			"--since", "--until",
			"--capture-get", "--capture-stop",
			"--ttl-sec", "--max-bytes", "--max-lines", "--marker", "--marker-tag", "--as"},
		[]string{"--follow", "--json", "--capture", "--capture-list"},
		clitimeout.DefaultRead,
	)
	defer cancel()

	jsonMode := pf.bools["--json"]

	// log_capture_* dispatch — these don't require a positional device
	// because the session_id encodes the binding.
	if sid := pf.flags["--capture-get"]; sid != "" {
		dispatchAndExit(ctx, "log_capture_get", map[string]any{"session_id": sid}, jsonMode, false)
		return
	}
	if sid := pf.flags["--capture-stop"]; sid != "" {
		dispatchAndExit(ctx, "log_capture_stop", map[string]any{"session_id": sid}, jsonMode, false)
		return
	}
	if pf.bools["--capture-list"] {
		dispatchAndExit(ctx, "log_capture_list", map[string]any{}, jsonMode, false)
		return
	}

	requirePositional("log", pf, 1)
	dev := pf.positional[0]
	follow := pf.bools["--follow"]

	if pf.bools["--capture"] {
		a := map[string]any{"device": dev, "owner": deriveOwner(pf.flags["--as"])}
		for src, dst := range map[string]string{
			"--bundle-id":  "bundle_id",
			"--process":    "process",
			"--subsystem":  "subsystem",
			"--tag":        "tag",
			"--regex":      "regex",
			"--marker":     "marker",
			"--marker-tag": "marker_tag",
		} {
			if v := pf.flags[src]; v != "" {
				a[dst] = v
			}
		}
		for src, dst := range map[string]string{
			"--ttl-sec":   "ttl_sec",
			"--max-bytes": "max_bytes",
			"--max-lines": "max_lines",
		} {
			if v := pf.flags[src]; v != "" {
				n, err := strconv.Atoi(v)
				if err != nil {
					cliexit.Errorf(cliexit.ExitGeneric, "spyder log: %s: %v", src, err)
				}
				a[dst] = n
			}
		}
		dispatchAndExit(ctx, "log_capture_start", a, jsonMode, false)
		return
	}

	if follow {
		// Live follow: drop the read-timeout unless the user explicitly
		// passed --timeout. We can't tell from the parsed flags alone
		// whether --timeout was set, so re-derive: if the supplied flag
		// value is empty, restart with DefaultLogStream.
		if pf.flags["--timeout"] == "" {
			cancel()
			ctx, cancel = clitimeout.Context(clitimeout.DefaultLogStream)
			defer cancel()
		}
		// SSE live stream: POST to /api/v1/log_stream, print each event.
		body := map[string]any{"device": dev}
		if p := pf.flags["--process"]; p != "" {
			body["process"] = p
		}
		if b := pf.flags["--bundle-id"]; b != "" {
			body["bundle_id"] = b
		}
		if s := pf.flags["--subsystem"]; s != "" {
			body["subsystem"] = s
		}
		if t := pf.flags["--tag"]; t != "" {
			body["tag"] = t
		}
		if r := pf.flags["--regex"]; r != "" {
			body["regex"] = r
		}
		streamSSELog(ctx, body, jsonMode)
		return
	}

	// Bounded range query: POST to /api/v1/logs.
	a := map[string]any{"device": dev}
	for _, flag := range []string{"--process", "--subsystem", "--tag", "--regex", "--since", "--until"} {
		if v := pf.flags[flag]; v != "" {
			key := strings.TrimPrefix(flag, "--")
			a[key] = v
		}
	}
	if b := pf.flags["--bundle-id"]; b != "" {
		a["bundle_id"] = b
	}
	dispatchAndExit(ctx, "logs", a, jsonMode, false)
}

// streamSSELog POSTs to the SSE log_stream endpoint and prints each
// event line. Errors route through cliexit so live-stream failures use
// the same exit-code map as the rest of the CLI.
func streamSSELog(ctx context.Context, body map[string]any, jsonMode bool) {
	encoded, err := json.Marshal(body)
	if err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder log: encode: %v", err)
	}
	base := daemonBaseURL()
	url := base + rest.StreamPath
	// The log stream is for this Mac's owner, like every verb.
	hdr, _ := localAuthHeader()
	resp, err := postWithAutostart(ctx, url, encoded, hdr)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			cliexit.Errorf(cliexit.ExitTimeout, "spyder log: request timed out: %v", err)
		}
		if isConnRefused(err) {
			cliexit.Errorf(cliexit.ExitDaemonUnreachable, "spyder log: daemon not reachable at %s", base)
		}
		cliexit.Errorf(cliexit.ExitGeneric, "spyder log: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		var dbody struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &dbody)
		msg := dbody.Message
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		code := cliexit.MapDaemonError(resp.StatusCode, dbody.Error, msg)
		cliexit.Errorf(code, "spyder log: %s", msg)
	}

	// Read SSE events line by line. Each event ends with a blank line.
	// Lines starting with "data: " carry the JSON payload.
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if jsonMode {
			fmt.Println(data)
			continue
		}
		// Pretty-print the LogLine fields.
		var ll struct {
			Timestamp string `json:"timestamp"`
			Process   string `json:"process"`
			Level     string `json:"level"`
			Tag       string `json:"tag"`
			Message   string `json:"message"`
		}
		if err := json.Unmarshal([]byte(data), &ll); err != nil {
			fmt.Println(data)
			continue
		}
		parts := []string{ll.Timestamp}
		if ll.Process != "" {
			parts = append(parts, ll.Process)
		} else if ll.Tag != "" {
			parts = append(parts, ll.Tag)
		}
		if ll.Level != "" {
			parts = append(parts, "["+ll.Level+"]")
		}
		parts = append(parts, ll.Message)
		fmt.Println(strings.Join(parts, " "))
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder log: read: %v", err)
	}
}

// --- pool subcommands -----------------------------------------------

// runPool dispatches `spyder pool <subcommand>` for sim/emu pool management.
func runPool(args []string) {
	if len(args) == 0 {
		fatalUsage("pool", fmt.Errorf("missing subcommand — expected list|warm|drain"))
	}
	switch args[0] {
	case "list":
		runPoolList(args[1:])
	case "warm":
		runPoolWarm(args[1:])
	case "drain":
		runPoolDrain(args[1:])
	default:
		fatalUsage("pool", fmt.Errorf("unknown subcommand %q — expected list|warm|drain", args[0]))
	}
}

func runPoolList(args []string) {
	pf, ctx, cancel := setupCommand("pool", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	dispatchAndExit(ctx, "pool_list", map[string]any{}, pf.bools["--json"], false)
}

// runListScripts lists durable host Starlark library scripts (🎯T108).
func runListScripts(args []string) {
	pf, ctx, cancel := setupCommand("list-scripts", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	dispatchAndExit(ctx, "list_scripts", map[string]any{}, pf.bools["--json"], false)
}

// runRunScript executes a durable library script via the daemon (🎯T108).
func runRunScript(args []string) {
	pf, ctx, cancel := setupCommand("run-script", args, []string{"--param", "--max-duration-ms"}, []string{"--json"}, clitimeout.DefaultDeploy)
	defer cancel()
	if len(pf.positional) < 1 {
		fatalUsage("run-script", fmt.Errorf("missing script name or path"))
	}
	a := map[string]any{"path": pf.positional[0]}
	params := map[string]string{}
	// --param may appear multiple times; free-form k=v positionals after the
	// script name work too.
	for _, p := range pf.repeats["--param"] {
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			fatalUsage("run-script", fmt.Errorf("--param wants k=v, got %q", p))
		}
		params[k] = v
	}
	for _, extra := range pf.positional[1:] {
		k, v, ok := strings.Cut(extra, "=")
		if !ok {
			fatalUsage("run-script", fmt.Errorf("extra arg %q wants k=v", extra))
		}
		params[k] = v
	}
	if len(params) > 0 {
		// REST JSON wants map[string]any for flexible decode.
		pm := make(map[string]any, len(params))
		for k, v := range params {
			pm[k] = v
		}
		a["params"] = pm
	}
	if ms := pf.flags["--max-duration-ms"]; ms != "" {
		n, err := strconv.Atoi(ms)
		if err != nil || n <= 0 {
			fatalUsage("run-script", fmt.Errorf("--max-duration-ms: positive int"))
		}
		a["max_duration_ms"] = n
	}
	dispatchAndExit(ctx, "run_script", a, pf.bools["--json"], false)
}

func runVerify(args []string) {
	pf, ctx, cancel := setupCommand("verify", args,
		[]string{"--set", "--device", "--answer", "--comment", "--cwd", "--as"},
		[]string{"--json", "--validate", "--allow-waive", "--defer-human-gates", "--review-deferred"},
		clitimeout.DefaultRun)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("verify", fmt.Errorf("expected <workflow.yaml>"))
	}
	path := pf.positional[0]
	if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			cliexit.Errorf(cliexit.ExitGeneric, "verify: %v", err)
		}
		path = abs
	}
	if pf.bools["--validate"] {
		wf, err := verify.LoadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(verify.ExitError)
		}
		fmt.Printf("ok %s\n", wf.Name)
		os.Exit(verify.ExitPassed)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "verify: %v", err)
	}
	cwd := pf.flags["--cwd"]
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			cliexit.Errorf(cliexit.ExitGeneric, "verify: cwd: %v", err)
		}
	} else if !filepath.IsAbs(cwd) {
		cwd, err = filepath.Abs(cwd)
		if err != nil {
			cliexit.Errorf(cliexit.ExitGeneric, "verify: cwd: %v", err)
		}
	}
	params := map[string]any{}
	for _, item := range pf.repeats["--set"] {
		k, v, ok := strings.Cut(item, "=")
		if !ok || k == "" {
			fatalUsage("verify", fmt.Errorf("--set expects KEY=VALUE, got %q", item))
		}
		params[k] = v
	}
	if d := pf.flags["--device"]; d != "" {
		params["device"] = d
	}
	answers := map[string]any{}
	comments := map[string]string{}
	for _, item := range pf.repeats["--comment"] {
		k, v, ok := strings.Cut(item, "=")
		if !ok || k == "" {
			fatalUsage("verify", fmt.Errorf("--comment expects GATE=TEXT, got %q", item))
		}
		comments[k] = v
	}
	for _, item := range pf.repeats["--answer"] {
		k, v, ok := strings.Cut(item, "=")
		if !ok || k == "" {
			fatalUsage("verify", fmt.Errorf("--answer expects GATE=CHOICE, got %q", item))
		}
		answers[k] = map[string]any{"choice_id": v, "comment": comments[k]}
	}
	a := map[string]any{
		"workflow":          string(raw),
		"workflow_path":     path,
		"cwd":               cwd,
		"wait":              true,
		"allow_waive":       pf.bools["--allow-waive"],
		"defer_human_gates": pf.bools["--defer-human-gates"],
		"review_deferred":   pf.bools["--review-deferred"],
		"owner":             filepath.Base(cwd),
	}
	if owner := pf.flags["--as"]; owner != "" {
		a["owner"] = owner
	}
	if len(params) > 0 {
		a["params"] = params
	}
	if len(answers) > 0 {
		a["answers"] = answers
	}
	res, postErr := postTool(ctx, "verify", a)
	if postErr != nil {
		cliexit.Errorf(daemonExitCode(postErr), "spyder verify: %v", postErr)
	}
	if res.IsError {
		fmt.Fprintln(os.Stderr, res.allText())
		os.Exit(verify.ExitError)
	}
	if pf.bools["--json"] {
		fmt.Println(res.firstText())
		var body struct {
			ExitCode int `json:"exit_code"`
		}
		_ = json.Unmarshal([]byte(res.firstText()), &body)
		os.Exit(body.ExitCode)
	}
	var body struct {
		ExitCode    int    `json:"exit_code"`
		StatusBlock string `json:"status_block"`
		Status      string `json:"status"`
	}
	if err := json.Unmarshal([]byte(res.firstText()), &body); err != nil {
		fmt.Println(res.firstText())
		os.Exit(verify.ExitError)
	}
	if body.StatusBlock != "" {
		fmt.Println(body.StatusBlock)
	} else {
		fmt.Println(res.firstText())
	}
	os.Exit(body.ExitCode)
}

func runVerifyAnswer(args []string) {
	pf, ctx, cancel := setupCommand("verify-answer", args,
		[]string{"--run", "--gate", "--choice", "--comment"},
		[]string{"--json"},
		clitimeout.DefaultRead)
	defer cancel()
	if pf.flags["--run"] == "" || pf.flags["--gate"] == "" || pf.flags["--choice"] == "" {
		fatalUsage("verify-answer", fmt.Errorf("--run, --gate, and --choice are required"))
	}
	a := map[string]any{
		"run_id":    pf.flags["--run"],
		"gate_id":   pf.flags["--gate"],
		"choice_id": pf.flags["--choice"],
	}
	if c := pf.flags["--comment"]; c != "" {
		a["comment"] = c
	}
	dispatchAndExit(ctx, "verify_answer", a, pf.bools["--json"], false)
}

// runVerifyDismiss removes a finished run from the dashboard. Only the run's
// creator may: --as defaults to the basename of the cwd, as for `spyder verify`.
func runVerifyDismiss(args []string) {
	pf, ctx, cancel := setupCommand("verify-dismiss", args, []string{"--run", "--as"}, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	if pf.flags["--run"] == "" {
		fatalUsage("verify-dismiss", fmt.Errorf("--run is required"))
	}
	a := map[string]any{"run_id": pf.flags["--run"], "owner": deriveOwner(pf.flags["--as"])}
	dispatchAndExit(ctx, "verify_dismiss", a, pf.bools["--json"], false)
}

// runVerifyReport prints a run's full report, owner reviews included, as one
// JSON document.
func runVerifyReport(args []string) {
	pf, ctx, cancel := setupCommand("verify-report", args, []string{"--run"}, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	if pf.flags["--run"] == "" {
		fatalUsage("verify-report", fmt.Errorf("--run is required"))
	}
	dispatchAndExit(ctx, "verify_report", map[string]any{"run_id": pf.flags["--run"]}, true, false)
}

func runVerifyStatus(args []string) {
	pf, ctx, cancel := setupCommand("verify-status", args, nil, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	dispatchAndExit(ctx, "verify_status", map[string]any{}, pf.bools["--json"], false)
}

func runPoolWarm(args []string) {
	pf, ctx, cancel := setupCommand("pool", args, []string{"--count"}, nil, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("pool", fmt.Errorf("warm: expected <template>"))
	}
	a := map[string]any{"template": pf.positional[0]}
	countStr := pf.flags["--count"]
	if countStr == "" {
		countStr = "1"
	}
	n, perr := parsePositiveInt(countStr)
	if perr != nil {
		fatalUsage("pool", fmt.Errorf("--count: %v", perr))
	}
	a["count"] = n
	dispatchAndExit(ctx, "pool_warm", a, false, !verbose(pf))
}

func runPoolDrain(args []string) {
	pf, ctx, cancel := setupCommand("pool", args, nil, nil, clitimeout.DefaultLaunch)
	defer cancel()
	if len(pf.positional) != 1 {
		fatalUsage("pool", fmt.Errorf("drain: expected <template>"))
	}
	dispatchAndExit(ctx, "pool_drain", map[string]any{"template": pf.positional[0]}, false, !verbose(pf))
}

// --- helpers --------------------------------------------------------

func fatalUsage(cmd string, err error) {
	msg := fmt.Sprintf("spyder %s: %v", cmd, err)
	if c := lookupCLI(cmd); c != nil {
		msg += "\n" + c.usage
	}
	cliexit.Errorf(cliexit.ExitUsage, "%s", msg)
}

// parsePositiveInt parses a positive integer out of a string, failing
// on non-numeric or zero/negative values.
func parsePositiveInt(s string) (int, error) {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("not a positive integer: %q", s)
		}
		n = n*10 + int(r-'0')
	}
	if n == 0 {
		return 0, fmt.Errorf("must be positive: %q", s)
	}
	return n, nil
}

// sanitizeFilenameComponent replaces path separators in a device
// reference so screenshots land in CWD rather than some surprising
// subdirectory.
func sanitizeFilenameComponent(s string) string {
	s = filepath.Base(s)
	return strings.NewReplacer("/", "_", "\\", "_").Replace(s)
}

// runDevPolicy inspects or replaces the host-local scoped development policy.
func runDevPolicy(args []string) {
	pf, ctx, cancel := setupCommand("dev-policy", args, []string{"--as", "--bundle-id"}, nil, clitimeout.DefaultRead)
	defer cancel()
	if len(pf.positional) == 0 {
		fatalUsage("dev-policy", fmt.Errorf("expected show, set FILE, or clear"))
	}
	a := map[string]any{"op": "get"}
	switch pf.positional[0] {
	case "clear":
		if len(pf.positional) != 1 {
			fatalUsage("dev-policy", fmt.Errorf("clear takes no positional arguments"))
		}
		a["op"] = "clear"
		a["owner"] = deriveOwner(pf.flags["--as"])
	case "show":
		if len(pf.positional) != 1 {
			fatalUsage("dev-policy", fmt.Errorf("expected show, set FILE, or clear"))
		}
	case "set":
		if len(pf.positional) != 2 {
			fatalUsage("dev-policy", fmt.Errorf("expected show, set FILE, or clear"))
		}
		b, err := os.ReadFile(pf.positional[1])
		if err != nil {
			cliexit.Errorf(1, "dev-policy: %v", err)
		}
		var config map[string]any
		if err = json.Unmarshal(b, &config); err != nil {
			cliexit.Errorf(1, "dev-policy: %v", err)
		}
		a["op"] = "set"
		a["config"] = config
		a["owner"] = deriveOwner(pf.flags["--as"])
	default:
		fatalUsage("dev-policy", fmt.Errorf("expected show, set FILE, or clear"))
	}
	if id := pf.flags["--bundle-id"]; id != "" {
		a["bundle_id"] = id
	}
	dispatchAndExit(ctx, "dev_policy", a, true, false)
}

// loopbackIP names a daemon at "localhost" by 127.0.0.1, where it listens.
// A client that resolves localhost tries ::1 first, and a process that
// binds [::1] on the daemon's port would then receive the CLI's requests
// and the credential they carry.
func loopbackIP(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() != "localhost" {
		return base
	}
	if p := u.Port(); p != "" {
		u.Host = net.JoinHostPort("127.0.0.1", p)
	} else {
		u.Host = "127.0.0.1"
	}
	return u.String()
}

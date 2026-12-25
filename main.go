// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// spyder is an MCP server for cross-platform mobile development workflow
// orchestration — device inventory, wake/state management, session-aware
// prep/run/restore cycles around tests on real devices.
//
// Usage:
//
//	spyder serve [--addr :3030]  Start the HTTP MCP server
//	spyder run -- <cmd>          Run a command under a device reservation
//	spyder version               Print version and exit
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/marcelocantos/spyder/internal/daemon"
	"github.com/marcelocantos/spyder/internal/exitlog"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/listenaddr"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/pigeonback"
	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/runs"
	"github.com/marcelocantos/spyder/internal/scriptlib"
	"github.com/marcelocantos/spyder/internal/secretenv"
	"github.com/marcelocantos/spyder/internal/wedge"
)

//go:embed agents-guide.md
var agentsGuide string

// version is set by ldflags at build time.
var version = "dev"

// defaultAddr is the HTTP listen address when `spyder serve` is invoked
// without --addr. Binds to loopback only by default — the MCP endpoint
// exposes powerful tool surfaces (screenshots, app lifecycle, device
// reservation) with no auth, so a wildcard bind on shared Wi-Fi would
// let any LAN peer drive your devices. Pass --addr :3030 explicitly
// to expose externally.
const defaultAddr = "127.0.0.1:3030"

// defaultRunDevice is the device alias used when `spyder run` is invoked
// without --device. The inventory must contain an entry with this alias.
const defaultRunDevice = "iPad"

const usage = `Usage: spyder [command]

Commands:
  serve         Start the HTTP MCP server (default :3030, endpoints /mcp and /api/v1/)
  run           Run a command under an auto-acquired device reservation
  doctor        Diagnose iOS device-stack state (--fix to restart usbmuxd via the bundled helper)
  status        Print the daemon's live health model (--json for raw JSON)
  dial-in-address  Print host:port a dev build bakes in to dial this Mac's spyder over the tailnet
  app-channel-key  Print the public key a dev build bakes in beside it, to know this Mac's spyder by
  publish-build    Offer an Android dev build (APK) to the running copies of its app; they update themselves
  secret        Studio secrets (status|import|mint|missing) — keychain principal; no daemon
  fastlane      Exec fastlane with studio secrets injected into the child only
  ship-audit    List recent ship audit / unfilled reflection stubs
  version       Print version and exit
  help-agent    Print the usage above followed by the agent guide

Device tools (proxy to a running daemon; see SPYDER_DAEMON_URL):
  devices       List connected devices (--platform ios|android|all, --json)
  notify        Subscribe to lifecycle/custom events (subscribe|connected|events|publish|list|cancel)
  resolve       Resolve a device alias to platform identifiers
  device-state  Report battery, thermal, foreground app
  battery-history  Fleet battery charge history (--since, --device, --json)
  device-history  Connection history: connects, drops, USB/Wi-Fi, port, speed (--device, --since, --flaps)
  telemetry-query  Read-only SQL over the telemetry database (battery, link events)
  screenshot    Capture a PNG to a file (--output FILE, --as OWNER)
  list-apps     List installed third-party apps
  launch-app    Launch an app by bundle id (--as OWNER)
  dev-policy    Inspect/set/clear scoped host development flags
  terminate-app Terminate an app by bundle id (--as OWNER)
  is-running    Report whether an app is currently running (exit 0/20/22)
  rotate        Rotate a simulator/emulator (--to <orientation>, --as OWNER)
  install       Install a .app/.ipa/.apk (with its OBB files) on a device (--as OWNER)
  uninstall     Remove an app by bundle id (--as OWNER)
  deploy        Atomic deploy: terminate → install → launch → verify pid (--bundle-id, --as OWNER)
  reserve       Acquire an exclusive lock (--as OWNER, --ttl SECONDS, --note)
  release       Release a reservation you hold (--as OWNER)
  renew         Extend a reservation you hold (--as OWNER, --ttl SECONDS)
  reservations  List all active reservations (--json)
  sim           Simulators/AVDs: lease (acquire|release|renew|leases), inventory, prune, prune-runtimes, claim|unclaim, raw lifecycle
  runs          Inspect run-artefact bundles (list|show|artefacts)
  crashes       Fetch crash reports (--since RFC3339|-15m, --bundle-id ID | --process NAME, --as OWNER, --json)
  diff          Compare a screenshot against its stored baseline (--variant, --tolerance, --json)
  baseline      Manage visual baselines; subcommand: update
  record        Start or stop a screen recording (--start | --stop, --as OWNER)
  net           Apply or clear network conditions (--profile NAME | --clear, --as OWNER)
  perf-fps      FPS over a window (Android gfxinfo; iOS → app_perf_get)
  port-forward  Host↔device TCP (Android adb; iOS usbmux; start|stop|list)
  input-tap     OS-level tap (Android; iOS → app_input/mobile-mcp)
  input-swipe   OS-level swipe (Android; iOS → app_input/mobile-mcp)
  system-alert  Read an iOS system alert, or --tap a button (e.g. Allow)
  app-perf-get  Drain app-channel perfEmit counters (ge cooperative gauges)
  wait-state    Poll an app-channel slice until a jq select is truthy
  device-setting Set/restore/get allowlisted Android settings (iOS: not supported)
  log           Fetch or tail device logs (--follow for live SSE stream)
  review        Review an app from a checklist, on the device (start|begin|status|close|read|check|prove|guide; docs/review.md)
  verify        Run a verification workflow YAML (shell / spyder_script / model / human_gate)
  verify-status Snapshot of active and retained verification runs
  verify-answer Answer the in-flight human_gate on a run
  verify-dismiss Remove a finished run you created from the Verify dashboard
  verify-report Full run report with owner reviews as one JSON document
  pair          Bind a stream player over pigeon (QR + token, 6-digit code; --auto-confirm)
  pairings      List players bound over pigeon (--revoke PEER_ID)

Serve:
  spyder serve [--addr :3030] [--pigeon-relay URL] [--pigeon-relay-ca FILE]

  SPYDER_DATA_DIR overrides Spyder state (default ~/.spyder), without
  changing HOME or device authentication keys.

  Default bind is 127.0.0.1:3030 (loopback). Precedence: --addr, then
  SPYDER_ADDR, then the last successful loopback bind
  (~/.spyder/listen-addr), then the loopback default. Only a loopback
  bind is remembered: a non-loopback address in that file is ignored and
  replaced on the next start, so a bare serve never exposes the daemon
  beyond this machine. The LaunchAgent plist sets SPYDER_ADDR to
  127.0.0.1:3030. SPYDER_ADDR=:3030 or --addr :3030 is a LAN bind that
  applies to that run only (🎯T290). A loopback bind while mobile devices are in inventory logs a
  warning (🎯T103).

  Runs an MCP server over streamable HTTP. Register with Claude Code:
    claude mcp add-json --scope user spyder \
      '{"type":"http","url":"http://127.0.0.1:3030/mcp","headersHelper":"spyder local-auth headers"}'
  Every verb but the dashboard's reads needs the local credential; the
  helper sends it (spyder local-auth shows the setup for other clients).

  The same listener exposes REST at http://<host>/api/v1/<tool> (POST JSON).

  Pigeon (🎯T93.2): the daemon also registers with a pigeon relay so a
  player bound once (spyder pair) can play any stream server on this
  machine from anywhere. --pigeon-relay, then SPYDER_PIGEON_RELAY, then
  https://carrier-pigeon.fly.dev; an empty value disables pigeon.
  --pigeon-relay-ca / SPYDER_PIGEON_RELAY_CA trusts a private relay's
  certificate. SPYDER_PIGEON_RELAY_TOKEN is the bearer token a relay that
  restricts registration expects (environment only). An unreachable relay
  is retried and never stops serve.

Run:
  spyder run [--device <alias> | --on PREDICATE] [--timeout DURATION]
             [--as OWNER] -- <command> [args...]

  Executes <command> with its args, waits for it to exit, then releases
  the device reservation. Exits with the command's exit code. Useful for
  wrapping xcodebuild test commands under an auto-acquired reservation.

  --on PREDICATE accepts the same selector grammar as
  'spyder reserve --on PREDICATE' (e.g. platform=ios,os>=17). The daemon
  resolves+acquires atomically — no two-phase race window.

  --timeout DURATION (e.g. 5m, 90s) bounds the wrapped child invocation.
  When the deadline fires, the child is signalled and spyder exits with
  code 30 (timeout) instead of forwarding the child's signal-induced exit.

  Run provenance (recorded in the run manifest; omitted = "unknown"):
    --script PATH|NAME   .star script the run drives (git state recorded)
    --app-bundle ID      app under test; --app-name NAME
    --app-commit SHA     --app-branch BRANCH   --app-dirty true|false
  The child's exit status is recorded as the run outcome.
`

func main() {
	runs.BuildVersion = version // run manifests carry the spyder build stamp (🎯T166)
	if len(os.Args) < 2 {
		fmt.Print(usage)
		return
	}

	cmd := os.Args[1]
	switch cmd {
	case "serve":
		runServe(os.Args[2:])
	case "run":
		runCmd(os.Args[2:])
	case "version", "--version", "-version":
		fmt.Printf("spyder %s\n", version)
	case "doctor":
		runDoctor(os.Args[2:])
	case "dial-in-address":
		runDialInAddress()
	case "app-channel-key":
		runAppChannelKey()
	case "publish-build":
		runPublishBuild(os.Args[2:])
	case "status":
		runStatus(os.Args[2:])
	case "secret":
		runSecret(os.Args[2:])
	case "fastlane":
		runFastlane(os.Args[2:])
	case "ship-audit":
		runShipAudit(os.Args[2:])
	case "help", "--help", "-help":
		runHelp(os.Args[2:])
	case "help-agent", "--help-agent", "-help-agent":
		fmt.Print(usage)
		fmt.Println()
		fmt.Print(agentsGuide)
	default:
		if c := lookupCLI(cmd); c != nil {
			c.run(os.Args[2:])
			return
		}
		if v := lookupVerb(cmd); v != nil {
			runVerb(v, os.Args[2:])
			return
		}
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(1)
	}
}

// runServe parses optional --addr and starts the HTTP MCP server.
func runServe(args []string) {
	// Exits and fatal panics also go to ~/.spyder/exits.log, which outlives
	// the rotation of the supervised stdout log.
	if err := exitlog.InstallCrashOutput(version); err != nil {
		fmt.Fprintf(os.Stderr, "serve: exit log unavailable: %v\n", err)
	}
	args, pigeonCfg, err := parsePigeonFlags(args, serveEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		exitlog.Record(2, err.Error())
		os.Exit(2)
	}
	remembered := listenaddr.Load(paths.ListenAddrPath())
	addr, explicit, err := parseServeAddr(args, os.Getenv("SPYDER_ADDR"), remembered)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		exitlog.Record(2, err.Error())
		os.Exit(2)
	}
	if remembered != "" && !listenaddr.IsLoopback(remembered) {
		fmt.Fprintf(os.Stderr, "serve: ignoring remembered non-loopback address %q in %s; only loopback binds are remembered (pass --addr or SPYDER_ADDR to bind beyond loopback)\n",
			remembered, paths.ListenAddrPath())
	}
	if err := daemon.Start(daemon.Config{
		Addr: addr, Version: version, ExplicitAddr: explicit, SuperviseAgents: true,
		// One owner of shared device state (🎯T334-🎯T336): a dev build
		// uses the release daemon's adb server, wireless attachments,
		// iOS tunnel and runners, and manages none of them.
		Guest:       version == "dev" && os.Getenv("SPYDER_OWNER") != "1",
		PigeonRelay: pigeonCfg.relay, PigeonRelayCA: pigeonCfg.ca,
		PigeonRelayToken:     pigeonCfg.token,
		SweepControlReverses: true,
		ProbeSudoGrants: func(ctx context.Context) wedge.SudoGrants {
			return wedge.ProbeSudoGrants(ctx, wedge.RealSudoProbe())
		},
	}); err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		exitlog.Record(1, "serve: "+err.Error())
		os.Exit(1)
	}
	exitlog.Record(0, "serve: clean shutdown")
}

// pigeonServeConfig is the pigeon part of `spyder serve` (🎯T93.2).
type pigeonServeConfig struct {
	relay string // "" disables the pigeon path
	ca    string // optional PEM file to trust for the relay
	token string // optional registration token, from SPYDER_PIGEON_RELAY_TOKEN
}

// Environment overrides for the pigeon relay (🎯T93.2).
const (
	pigeonRelayEnv   = "SPYDER_PIGEON_RELAY"
	pigeonRelayCAEnv = "SPYDER_PIGEON_RELAY_CA"
	// pigeonRelayTokenEnv carries the relay's registration token. It is
	// environment-only, never a flag: a flag shows in the process list.
	pigeonRelayTokenEnv = "SPYDER_PIGEON_RELAY_TOKEN"
)

// serveEnv is `spyder serve`'s environment lookup. A secret is taken, not
// just read: it is unset in this process the moment it is read, so no
// child the daemon starts inherits it (internal/secretenv).
func serveEnv(key string) (string, bool) {
	if key == pigeonRelayTokenEnv {
		return secretenv.Take(key)
	}
	return os.LookupEnv(key)
}

// parsePigeonFlags removes --pigeon-relay / --pigeon-relay-ca from args and
// resolves the relay: the flag, then SPYDER_PIGEON_RELAY (set but empty
// disables pigeon), then the public relay.
func parsePigeonFlags(args []string, lookupEnv func(string) (string, bool)) ([]string, pigeonServeConfig, error) {
	var rest []string
	var cfg pigeonServeConfig
	relaySet, caSet := false, false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--pigeon-relay", "--pigeon-relay-ca":
			if i+1 >= len(args) {
				return nil, cfg, fmt.Errorf("serve: %s requires a value (\"\" disables pigeon)", args[i])
			}
			if args[i] == "--pigeon-relay" {
				cfg.relay, relaySet = args[i+1], true
			} else {
				cfg.ca, caSet = args[i+1], true
			}
			i++
		default:
			rest = append(rest, args[i])
		}
	}
	if !relaySet {
		if v, ok := lookupEnv(pigeonRelayEnv); ok {
			cfg.relay = v
		} else {
			cfg.relay = pigeonback.DefaultRelayURL
		}
	}
	if !caSet {
		cfg.ca, _ = lookupEnv(pigeonRelayCAEnv)
	}
	cfg.token, _ = lookupEnv(pigeonRelayTokenEnv)
	return rest, cfg, nil
}

// parseServeAddr resolves the HTTP bind: --addr, then env (SPYDER_ADDR),
// then the last successful loopback persist, then the loopback default
// (🎯T103). A persisted non-loopback address is ignored (🎯T290).
//
// The second return value reports whether the bind was overridden by the
// caller (--addr or SPYDER_ADDR) rather than derived from the persisted
// address or the default. That flag gates persistence in daemon.Start:
// serving a tree build on another port via --addr or SPYDER_ADDR must
// not overwrite the supervised daemon's remembered listen address
// (🎯T151) — only a bind that fell through to persisted/fallback is
// eligible to be re-persisted unchanged.
func parseServeAddr(args []string, env, persisted string) (string, bool, error) {
	explicit := ""
	for len(args) > 0 {
		switch args[0] {
		case "--addr", "-a":
			if len(args) < 2 {
				return "", false, errors.New("serve: --addr requires a value")
			}
			explicit = args[1]
			args = args[2:]
		default:
			return "", false, fmt.Errorf("serve: unknown flag %q", args[0])
		}
	}
	overridden := explicit != "" || env != ""
	return listenaddr.Resolve(explicit, env, persisted, defaultAddr), overridden, nil
}

// runArgs are the parsed CLI flags for `spyder run`.
type runArgs struct {
	Device  string
	On      string        // selector predicate (--on); resolved to a device alias before Acquire
	Owner   string        // empty = derive from filepath.Base(cwd)
	Timeout time.Duration // 0 = no cell budget (current behaviour)
	Command []string

	// Run provenance (🎯T166), recorded in the run manifest.
	Script    string // .star script path or library name
	AppBundle string
	AppName   string
	AppCommit string
	AppBranch string
	AppDirty  string // "true" / "false" / "" (unknown)
}

// parseRunArgs parses the flag portion of `spyder run`. Extracted so
// it can be unit-tested without touching exec/os.
func parseRunArgs(args []string) (runArgs, error) {
	out := runArgs{}
	deviceSet := false
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if args[0] == "--" {
			args = args[1:]
			break
		}
		switch args[0] {
		case "--device", "-d":
			if len(args) < 2 {
				return runArgs{}, fmt.Errorf("--device requires a value")
			}
			out.Device = args[1]
			deviceSet = true
			args = args[2:]
		case "--on":
			if len(args) < 2 {
				return runArgs{}, fmt.Errorf("--on requires a value")
			}
			out.On = args[1]
			args = args[2:]
		case "--as":
			if len(args) < 2 {
				return runArgs{}, fmt.Errorf("--as requires a value")
			}
			out.Owner = args[1]
			args = args[2:]
		case "--script", "--app-bundle", "--app-name", "--app-commit", "--app-branch", "--app-dirty":
			if len(args) < 2 {
				return runArgs{}, fmt.Errorf("%s requires a value", args[0])
			}
			v := args[1]
			switch args[0] {
			case "--script":
				out.Script = v
			case "--app-bundle":
				out.AppBundle = v
			case "--app-name":
				out.AppName = v
			case "--app-commit":
				out.AppCommit = v
			case "--app-branch":
				out.AppBranch = v
			case "--app-dirty":
				switch v {
				case "true", "false":
					out.AppDirty = v
				default:
					return runArgs{}, fmt.Errorf("--app-dirty must be true or false, got %q", v)
				}
			}
			args = args[2:]
		case "--timeout":
			if len(args) < 2 {
				return runArgs{}, fmt.Errorf("--timeout requires a value")
			}
			d, err := time.ParseDuration(args[1])
			if err != nil {
				return runArgs{}, fmt.Errorf("--timeout: %v", err)
			}
			if d <= 0 {
				return runArgs{}, fmt.Errorf("--timeout must be positive, got %s", args[1])
			}
			out.Timeout = d
			args = args[2:]
		default:
			return runArgs{}, fmt.Errorf("unknown flag %q", args[0])
		}
	}
	if out.On != "" && deviceSet {
		return runArgs{}, fmt.Errorf("--device and --on are mutually exclusive")
	}
	if !deviceSet && out.On == "" {
		out.Device = defaultRunDevice
	}
	if len(args) == 0 {
		return runArgs{}, fmt.Errorf("no command provided — usage: spyder run [--device X | --on PREDICATE] [--as OWNER] [--timeout DURATION] -- <cmd> [args...]")
	}
	out.Command = args
	return out, nil
}

// deriveOwner returns the supplied owner or falls back to
// filepath.Base(cwd). Used by `spyder run` to pick a sensible
// project-oriented identity without requiring a flag.
func deriveOwner(supplied string) string {
	if supplied != "" {
		return supplied
	}
	wd, err := os.Getwd()
	if err != nil {
		return "spyder-run"
	}
	return filepath.Base(wd)
}

// runCmd implements the `spyder run [--device X|--on PREDICATE] [--timeout D] -- <cmd> [args]`
// subcommand: exec the command, wait for exit, then release the device
// reservation regardless of success/failure. Exits with the command's
// exit code (or ExitTimeout when --timeout fires before the child exits).
func runCmd(args []string) {
	parsed, err := parseRunArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spyder run: %v\n", err)
		os.Exit(2)
	}

	owner := deriveOwner(parsed.Owner)
	invStore := inventory.New()
	normalize := func(ref string) string {
		if entry, ok := invStore.Lookup(ref); ok && entry.Alias != "" {
			return entry.Alias
		}
		return ref
	}

	if parsed.On != "" {
		alias, resolveErr := resolveSelectorViaDaemon(parsed.On, owner)
		if resolveErr != nil {
			fmt.Fprintf(os.Stderr, "spyder run: --on: %v\n", resolveErr)
			os.Exit(1)
		}
		parsed.Device = alias
	}

	resvStore, resvErr := reservations.New(
		filepath.Join(paths.Base(), "reservations.json"),
		reservations.WithNormalizer(normalize),
	)
	if resvErr != nil {
		fmt.Fprintf(os.Stderr, "spyder run: reservations unavailable: %v\n", resvErr)
		os.Exit(1)
	}
	// runsStore is best-effort — if it fails we still run the command.
	runsStore, runsErr := runs.New(paths.RunsBase())
	if runsErr != nil {
		fmt.Fprintf(os.Stderr, "spyder run: runs store unavailable: %v\n", runsErr)
		runsStore = nil
	}

	note := fmt.Sprintf("spyder run: %s", strings.Join(parsed.Command, " "))
	if _, err := resvStore.Acquire(parsed.Device, owner, reservations.DefaultTTL, note); err != nil {
		if reservations.IsConflict(err) {
			fmt.Fprintf(os.Stderr, "spyder run: %v\n", err)
			os.Exit(3)
		}
		fmt.Fprintf(os.Stderr, "spyder run: %v\n", err)
		os.Exit(1)
	}

	var runID string
	if runsStore != nil {
		canonical := normalize(parsed.Device)
		p := runs.OpenParams{
			Device: canonical, Owner: owner, Note: note,
			App: runs.AppVersion{
				Name: parsed.AppName, BundleID: parsed.AppBundle,
				Commit: parsed.AppCommit, Branch: parsed.AppBranch, Dirty: parsed.AppDirty,
			},
		}
		if parsed.Script != "" {
			if _, info, err := scriptlib.Load(parsed.Script); err == nil {
				p.ScriptPath, p.ScriptSource = info.Path, info.Source
			} else {
				p.ScriptPath, p.ScriptSource = parsed.Script, "unresolved"
			}
		}
		if r, err := runsStore.OpenWith(p); err != nil {
			fmt.Fprintf(os.Stderr, "spyder run: open run: %v\n", err)
		} else {
			runID = r.ID
			fmt.Fprintf(os.Stderr, "spyder run: opened run %s\n", runID)
		}
	}

	// Guarantee release on any exit path (success, error, SIGINT).
	// The child inherits our stdio, so a SIGINT on our process group
	// also terminates it before we reach this block.
	// The run's outcome is the child's exit status; failure screenshots
	// are unknown to the CLI (🎯T166).
	release := func(passed bool, outcome string) {
		if runsStore != nil && runID != "" {
			cp := runs.CloseParams{Passed: strconv.FormatBool(passed), Outcome: outcome}
			if err := runsStore.CloseWith(runID, cp); err != nil {
				fmt.Fprintf(os.Stderr, "spyder run: close run %s: %v\n", runID, err)
			}
		}
		if err := resvStore.Release(parsed.Device, owner); err != nil {
			fmt.Fprintf(os.Stderr, "spyder run: release %s: %v\n", parsed.Device, err)
		}
	}

	// Opportunistic renewal so long-running commands don't expire
	// mid-run. Ticker interval is less than half the TTL for safety.
	// --timeout, when set, bounds the child's lifetime via context
	// cancellation; on timeout we exit ExitTimeout instead of forwarding
	// the child's signal-induced exit code.
	baseCtx, baseCancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer baseCancel()
	ctx := baseCtx
	var cancel context.CancelFunc
	if parsed.Timeout > 0 {
		ctx, cancel = context.WithTimeout(baseCtx, parsed.Timeout)
		defer cancel()
	}
	go func() {
		tick := time.NewTicker(reservations.DefaultTTL / 3)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				_, _ = resvStore.Renew(parsed.Device, owner, reservations.DefaultTTL)
			}
		}
	}()

	child := exec.CommandContext(ctx, parsed.Command[0], parsed.Command[1:]...)
	child.Stdin = os.Stdin
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	runErr := child.Run()
	exitCode := 0
	if runErr != nil {
		if parsed.Timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fmt.Fprintf(os.Stderr, "spyder run: timed out after %s\n", parsed.Timeout)
			release(false, fmt.Sprintf("timeout after %s", parsed.Timeout))
			os.Exit(30) // cliexit.ExitTimeout
		}
		if ee, ok := errors.AsType[*exec.ExitError](runErr); ok {
			exitCode = ee.ExitCode()
		} else {
			fmt.Fprintf(os.Stderr, "spyder run: %v\n", runErr)
			exitCode = 1
		}
	}
	outcome := fmt.Sprintf("exit %d", exitCode)
	if runErr != nil && exitCode == 1 {
		if _, ok := errors.AsType[*exec.ExitError](runErr); !ok {
			outcome = "error: " + runErr.Error()
		}
	}
	release(exitCode == 0, outcome)
	os.Exit(exitCode)
}

// resolveSelectorViaDaemon parses --on PREDICATE as a selector predicate,
// reserves a matching device atomically via the daemon's `reserve` REST
// endpoint, and returns the canonical alias. The caller's local store
// will subsequently see the daemon's reservation record (same file) and
// renew/release it through the normal `spyder run` lifecycle.
//
// Returning here means the device is already reserved for owner; if the
// caller fails to call Release, the reservation will expire on TTL.
func resolveSelectorViaDaemon(predicate, owner string) (string, error) {
	// Defined in cli.go — calls /api/v1/reserve with auto-start fallback.
	return reserveViaDaemon(predicate, owner)
}

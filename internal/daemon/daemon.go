// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package daemon runs spyder as an HTTP-based MCP server. Clients (e.g.
// Claude Code) connect via the streamable HTTP transport at /mcp.
package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/baselines"
	"github.com/marcelocantos/spyder/internal/dashboard"
	"github.com/marcelocantos/spyder/internal/datalock"
	"github.com/marcelocantos/spyder/internal/devbuild"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/goios"
	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/hostguard"
	"github.com/marcelocantos/spyder/internal/hostwifi"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/iostunnel"
	"github.com/marcelocantos/spyder/internal/listenaddr"
	"github.com/marcelocantos/spyder/internal/localauth"
	"github.com/marcelocantos/spyder/internal/logcapture"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/memguard"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/passkey"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/pigeonback"
	"github.com/marcelocantos/spyder/internal/playerweb"
	"github.com/marcelocantos/spyder/internal/pool"
	"github.com/marcelocantos/spyder/internal/poolstore"
	"github.com/marcelocantos/spyder/internal/requester"
	"github.com/marcelocantos/spyder/internal/reservations"
	"github.com/marcelocantos/spyder/internal/rest"
	"github.com/marcelocantos/spyder/internal/runs"
	"github.com/marcelocantos/spyder/internal/simlease"
	"github.com/marcelocantos/spyder/internal/standing"
	"github.com/marcelocantos/spyder/internal/streamrelay"
	"github.com/marcelocantos/spyder/internal/verify"
	"github.com/marcelocantos/spyder/internal/wedge"
)

// Run-artefact retention defaults. Overridable via env so the Homebrew
// service plist can tune without rebuilding.
const (
	defaultRunsMaxAgeDays = 30
	defaultRunsMaxSizeGB  = 20
)

// Config configures a spyder server instance.
type Config struct {
	Addr            string // HTTP listen address (e.g. ":3030"). ":0" picks a free port.
	ExplicitAddr    bool   // caller override (--addr or SPYDER_ADDR 🎯T151): do not replace the supervised daemon's remembered address.
	Version         string // emitted in serverInfo
	TunneldAddr     string // Deprecated: tunneld is no longer used; field retained for backward compat.
	SuperviseAgents bool   // production serve only: own one XCTest agent per tethered iOS device (🎯T163). Unit tests leave this false so Run does not launch a runner.
	// Guest makes the daemon a guest on state it shares with the
	// release daemon (🎯T334, 🎯T335, 🎯T336): the adb server and its
	// wireless attachments, the iOS tunnel on 127.0.0.1:60105 and the
	// device tunnels in it, resident XCTest runners, and the device
	// settings and apps the background policies manage. A guest uses
	// them and acts on devices only when asked; it runs none of the
	// background managers. `spyder serve` sets it for dev builds unless
	// SPYDER_OWNER=1.
	Guest bool

	// ProbeSudoGrants, when set, is asked at start which passwordless sudo
	// grants are in place, and a grant from an older spyder (which let any
	// process running as the user become root) or a missing current grant
	// is logged and shown on the health surface. `spyder serve` sets it;
	// tests leave it nil so they never ask the real sudo.
	ProbeSudoGrants func(context.Context) wedge.SudoGrants

	// SweepControlReverses removes, at start, every `adb reverse` that maps
	// a device port to this daemon's control port. An older daemon's
	// launch_player left such mappings, and through one every app on the
	// device reaches the daemon's verbs. `spyder serve` sets it for the
	// owning daemon; tests and guests leave it false.
	SweepControlReverses bool

	// PigeonRelay is the pigeon relay players bind through (🎯T93.2); ""
	// disables the pigeon path. `spyder serve` defaults it to
	// pigeonback.DefaultRelayURL; tests leave it empty.
	PigeonRelay string
	// PigeonRelayCA is an optional PEM file of certificates to trust for
	// a private relay (otherwise the system roots).
	PigeonRelayCA string
	// PigeonRelayToken is the bearer token presented when registering with
	// the relay; "" sends none (an open relay).
	PigeonRelayToken string
	// PigeonStateDir overrides where the pigeon identity and bindings
	// live (default paths.PigeonDir()).
	PigeonStateDir string

	// Background, when set, counts each background task Build starts that
	// can write under HOME (the runs retention pass, pool adoption, the
	// stale devicectl sweep). Build adds to it before returning and each
	// task calls Done when finished, so a caller that wants to tear its
	// HOME down (a test's temporary directory) can Wait first (🎯T261).
	// Run leaves it nil: the daemon's HOME is not torn down.
	Background *sync.WaitGroup
}

// background runs fn on its own goroutine, counted in cfg.Background.
func (cfg Config) background(fn func()) {
	if cfg.Background != nil {
		cfg.Background.Add(1)
	}
	go func() {
		if cfg.Background != nil {
			defer cfg.Background.Done()
		}
		fn()
	}()
}

// reviewShutdown is how long shutdown waits for a review's machine pass to put
// its app back. Without a pass under way it takes no time.
const reviewShutdown = 17 * time.Second

// agentTickInterval is how often the production daemon health-checks
// tethered runners. The first pass waits out one interval so a process
// that exits in a few seconds does not start XCTest.
const agentTickInterval = 30 * time.Second

// agentFirstTick is the delay before the first supervision pass after
// startup; agentKickDelay the pause after a USB attach before the
// out-of-band pass, letting the tunnel settle.
const (
	agentFirstTick = 5 * time.Second
	agentKickDelay = 2 * time.Second
)

// Start creates the MCP server, registers all spyder tools, wraps it in
// a streamable-HTTP transport, and blocks serving on cfg.Addr until a
// SIGINT/SIGTERM arrives.
func Start(cfg Config) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	return Run(ctx, cfg)
}

// Run is Start's cancellable sibling: it returns when ctx is cancelled
// (or the underlying HTTP server errors). Exposed for tests and for
// embedders that want to own signal handling.
func Run(ctx context.Context, cfg Config) error {
	// 🎯T195: exit for a clean restart before a memory runaway takes
	// the host down.
	go memguard.Run(ctx, memguard.Args{OnExceed: memguardExit})
	slog.Info("daemon: starting",
		"addr", cfg.Addr, "version", cfg.Version)
	httpHandler, resvStore, mcpHandler, logCapMgr, appChanMgr := Build(cfg)
	// Development builds that baked in this machine's address open the
	// same app channel unprompted (dialin.go).
	// Apps that dialled in stay connected until the reviews have let them go.
	dialCtx, stopDialIn := context.WithCancel(context.WithoutCancel(ctx))
	defer stopDialIn()
	if mcpHandler != nil && appChanMgr != nil {
		// Dev builds pull their newer published builds over that channel
		// (devbuilds.go). Installed before any session can be accepted.
		builds := newDevBuilds(devbuild.Store{Root: paths.AndroidDevBuildsBase()}, appChanMgr)
		appChanMgr.SetRequestHandler(builds.handle)
		go builds.watch(ctx)
		startDialIn(dialCtx, cfg.Guest, mcpHandler, appChanMgr)
	}
	reviewDone := make(chan struct{})
	// Independent event waits and callbacks must finish before Run returns.
	if mcpHandler != nil {
		notificationsDone := make(chan struct{})
		notificationCtx, stopNotifications := context.WithCancel(ctx)
		go func() { mcpHandler.RunNotifications(notificationCtx); close(notificationsDone) }()
		defer func() { stopNotifications(); <-notificationsDone }()
		pendingDone := make(chan struct{})
		pendingCtx, stopPending := context.WithCancel(ctx)
		go func() { mcpHandler.RunPending(pendingCtx); close(pendingDone) }()
		defer func() { stopPending(); <-pendingDone }()
		standingDone := make(chan struct{})
		standingCtx, stopStanding := context.WithCancel(ctx)
		go func() { mcpHandler.RunStanding(standingCtx); close(standingDone) }()
		defer func() { stopStanding(); <-standingDone }()
		// A review lets go of its apps over the app channel, so it ends
		// first, before the channel closes. Its store closes when the HTTP
		// server has: its verbs read it until then.
		reviewCtx, stopReview := context.WithCancel(ctx)
		go func() { mcpHandler.RunReview(reviewCtx); close(reviewDone) }()
		defer func() {
			stopReview()
			select {
			case <-reviewDone:
				mcpHandler.CloseReview()
			case <-time.After(reviewShutdown):
			}
		}()
	} else {
		close(reviewDone)
	}

	// Bundled go-ios tunnel daemon. Spawned as a child process so its
	// lifecycle is tied to spyder's — stop on shutdown. Missing binary
	// is non-fatal — degraded mode where iOS DTX-dependent tools fail
	// per-call but the daemon stays up. When a registry is already
	// listening, leave that process alone: a second `ios tunnel` fights
	// the supervised daemon for :60105.
	var tunnelSup *iostunnel.Supervisor
	var ownTunnel bool
	// Tunnel supervision stops the tunnel when its context ends, so it
	// gets its own context, cancelled only once shutdown has decided
	// whether resident runners still need the tunnel (🎯T236).
	tunnelCtx, stopTunnelSupervision := context.WithCancel(context.Background())
	defer stopTunnelSupervision()
	iosBin := resolveIOSTunnelBinary()
	if cfg.Guest {
		goios.SetTunnelClient(true)
	}
	if iosBin != "" {
		tunnelSup = iostunnel.New(iosBin, goios.DefaultTunnelHost, goios.DefaultTunnelPort)
		switch {
		case cfg.Guest:
			// One owner per shared tunnel port (🎯T334): a dev build that
			// started, adopted or stopped it took the release daemon's
			// tunnel away from its resident runners on 2026-12-14.
			if tunnelSup.RegistryListening() {
				slog.Info("iostunnel: dev build; using the running tunnel registry without owning it", "port", goios.DefaultTunnelPort)
			} else {
				slog.Warn("iostunnel: dev build and no tunnel registry answers; iOS 17+ device tools will fail until the release daemon runs one (set SPYDER_OWNER=1 to make this daemon own shared state)", "port", goios.DefaultTunnelPort)
			}
		default:
			// Start adopts a tunnel the previous daemon recorded and left
			// for its resident runners (🎯T236), replaces one no daemon
			// owns, or starts our own (🎯T334).
			if err := tunnelSup.Start(ctx); err == nil {
				ownTunnel = true
			} else {
				// Often the outgoing daemon's tunnel during a restart; it
				// dies with its parent moments later (🎯T193). Whatever
				// the failure, keep trying: once the holder is gone or its
				// daemon has left the tunnel to us, Start succeeds, and a
				// daemon that gave up would run with no tunnel until its
				// next restart.
				slog.Warn("iostunnel: no tunnel yet; retrying until this daemon owns one", "error", err.Error())
				sup := tunnelSup
				go takeOverTunnel(ctx, sup.PortBlocked, func() error {
					if err := sup.Start(ctx); err != nil {
						return err
					}
					slog.Info("iostunnel: this daemon now owns the tunnel")
					if mcpHandler != nil {
						go mcpHandler.Health().Supervise(tunnelCtx, sup, tunnelHealthPolicy, tunnelHealthInterval)
					}
					return nil
				}, tunnelTakeoverPoll)
			}
		}
	}

	// XCTest supervision is opt-in (🎯T163). Attach before the usbmux
	// listener so attach/detach reaches the supervisor. The tick loop
	// waits out agentTickInterval before the first launch.
	if cfg.SuperviseAgents && !cfg.Guest && mcpHandler != nil {
		mcpHandler.AttachIOSAgent(resvStore, iosBin)
		go superviseIOSAgents(ctx, mcpHandler)
	}

	// ios runwda reinstantiation (🎯T167) listens on the same attach
	// edge as tunnel grooming, so bind it first.
	if mcpHandler != nil {
		mcpHandler.BindIOSRunwda(resvStore, iosBin)
	}

	// Keep the RemoteXPC tunnel registry fresh across device
	// re-enumeration: subscribe to usbmux attach/detach and drop /
	// re-establish tunnels proactively (🎯T89.2). Only meaningful when
	// the tunnel daemon is up — its registry is what the listener
	// grooms. Tied to ctx; exits on shutdown.
	if tunnelSup != nil && mcpHandler != nil && !cfg.Guest {
		go mcpHandler.StartDeviceListeners(ctx)
	}

	// Self-monitoring: attach the attention notifier to the live health
	// model and start the background probes that populate it (🎯T90).
	if mcpHandler != nil {
		startHealthWiring(ctx, mcpHandler.Health(), tunnelSup != nil)
		// 🎯T137: persist battery_level/charging for every connected
		// iOS/Android device. First tick is immediate so /dashboard#battery
		// is not empty for a full interval after serve.
		// 🎯T194.2: remember launched apps across restarts so the idle
		// policy can stop a game left running.
		mcpHandler.SetLaunchRegistryPath(filepath.Join(paths.Base(), "launched.json"))
		// 🎯T347: the telemetry database opens here, before the sampler and
		// the adb supervisor that feeds the connection history start.
		if err := mcpHandler.OpenTelemetry(); err != nil {
			slog.Warn("telemetry: database unavailable; battery and connection history disabled", "error", err)
		}
		if cfg.Guest {
			slog.Info("daemon: dev build is a guest; not running the wireless, adb server, logcat, stay-awake, LAN probe, idle-halt, power-policy, sim-lease, pigeon, wedge or host Wi-Fi managers (set SPYDER_OWNER=1 to run them)")
		}
	}
	if mcpHandler != nil && !cfg.Guest {
		// 🎯T260: probe Wi-Fi reachability between the Mac and each
		// USB-attached Android device, to catch a one-way failure.
		go mcpHandler.StartLANProbe(ctx)
		// 🎯T284: large logcat buffers on Android devices, re-applied
		// after each reboot.
		go mcpHandler.StartLogcatBuffers(ctx)
		// 🎯T318: hold stay-awake on lab Android devices, whatever a
		// run's teardown does, and say who cleared it.
		mcpHandler.SetStayAwakeNotifier(health.NewMacOSNotifier())
		mcpHandler.SetStayAwakeStatePath(filepath.Join(paths.Base(), "stay-awake.json"))
		go mcpHandler.StartStayAwake(ctx)
		// 🎯T194.5: keep the adb server up and restore app-channel
		// reverse mappings when something (Unity's exit) kills it.
		if adb, err := exec.LookPath("adb"); err == nil {
			// Wireless attachments belong to the machine, not to a data
			// directory: a second daemon with its own state holds none of
			// the enrolments and only competes for them. On 2026-12-20 one
			// disconnected the owner's Fold within seconds of every
			// reconnect.
			if os.Getenv(paths.DataDirEnv) == "" || os.Getenv("SPYDER_OWNER") == "1" {
				go adbserver.WatchWireless(ctx, adb, spydermcp.NewNoticeSink())
			} else {
				slog.Info("adb: private data directory; leaving wireless discovery to the release daemon (set SPYDER_OWNER=1 to run it here)")
			}
			go adbserver.New(adbserver.Args{Adb: adb, OnRestart: mcpHandler.OnADBServerRestart, Quiesce: mcpHandler.QuiesceADB, OnFrame: mcpHandler.LinkFrame()}).Run(ctx)
		} else {
			slog.Info("adb server supervisor: adb not on PATH; not watching")
		}
		// 🎯T347: record every connect, disconnect, authorisation, transport,
		// port and speed change of the lab's devices.
		// The minute sampler follows the same rule: a guest sharing the
		// owner's database would write every sample twice.
		startTelemetryRecorders(ctx, mcpHandler, cfg.Guest)
		// 🎯T308: halt emulators and simulators nobody is using.
		go mcpHandler.StartIdleHalt(ctx)
		go mcpHandler.StartDevelopmentPolicy(ctx)
	}
	if mcpHandler != nil && !cfg.Guest {
		// 🎯T188: release expired simulator leases, including any left
		// from before this restart. A guest leaves simulators alone.
		go mcpHandler.RunSimLeaseReaper(ctx)
	}
	if mcpHandler != nil {
		// 🎯T99.3: ProgressWatchdog on entity "spyder" (timeout = device-op
		// deadline) + rate-limited self-restart after grace; dumps before exit.
		mcpHandler.EnableSelfHeal(0, 5*time.Second) // 0 → DeadlineDeviceOp
		// 🎯T90.5.1: ios-tunnel restart/liveness owned solely by health.Supervise
		// (iostunnel has no restartLoop/healthProbe of its own).
		if ownTunnel {
			go mcpHandler.Health().Supervise(tunnelCtx, tunnelSup, tunnelHealthPolicy, tunnelHealthInterval)
		}
	}
	// 🎯T93.2: register with the pigeon relay so bound players can reach
	// this daemon's stream servers. Relay failures are logged and retried;
	// they never stop the daemon.
	// A guest does not register: with the default data directory it
	// would claim the release daemon's pigeon identity at the relay.
	if pb := mcpHandler.Pigeon(); pb != nil && !cfg.Guest {
		pigeonDone := make(chan struct{})
		go func() { pb.Run(ctx); close(pigeonDone) }()
		defer func() { pb.Close(); <-pigeonDone }()
	}
	// 🎯T99.5: SIGQUIT dumps goroutines under ~/.spyder/ without dying.
	startDiagnostics()

	// Wedge monitor. Detects the usbmuxd third-party-table desync
	// (🎯T68) via a 30s polling timer + an opportunistic log-stream
	// tail of `log stream --process usbmuxd`. On detection, fires a
	// snapshot and attempts `sudo spyder-killusbmuxd`. Cleanly tied
	// to ctx — exits on daemon shutdown.
	if !cfg.Guest {
		go wedge.RunMonitor(ctx)
	}

	// Host Wi-Fi monitor. Uses app-channel staleness (missing dial-back or
	// ping failure on live sessions) as the primary signal — OS self-dials
	// can succeed while devices still cannot reach the host over Wi-Fi.
	if mcpHandler != nil && !cfg.Guest && mcpHandler.HasMobileInventory() {
		deps := hostwifi.ProductionDeps(
			appChanMgr,
			mcpHandler.LaunchTimesSnapshot,
			mcpHandler.Health().Model(),
		)
		go hostwifi.RunMonitor(ctx, deps)
	}

	if listenaddr.IsLoopback(cfg.Addr) && mcpHandler != nil && mcpHandler.HasMobileInventory() {
		slog.Warn("spyder is bound to loopback only while mobile devices are in inventory; LAN glasses and app-channel dial-backs cannot reach this daemon — set SPYDER_ADDR=:3030 or pass --addr :3030",
			"addr", cfg.Addr)
	}

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("http listen %s: %w", cfg.Addr, err)
	}
	// Clients that dial "localhost" try ::1 first. On 127.0.0.1 alone, any
	// local process could bind [::1] on this port and collect the requests
	// those clients send, what unlocks the dashboard included. So the daemon
	// holds that address too, before it answers anything, or does not start.
	ln6, err := listenIPv6Twin(cfg.Addr)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("http listen on [::1] beside %s (clients that dial localhost would reach whatever holds it): %w", cfg.Addr, err)
	}
	if !cfg.ExplicitAddr {
		if perr := listenaddr.Save(paths.ListenAddrPath(), cfg.Addr); perr != nil {
			slog.Warn("listen-addr persist failed", "path", paths.ListenAddrPath(), "error", perr)
		}
	}

	slog.Info("spyder listening",
		"addr", cfg.Addr, "mcp", "/mcp", "rest", rest.Prefix)

	srv := &http.Server{Handler: httpHandler}
	keys := httpHandler.(routedHandler).Passkeys()
	if port, off := passkeyPort(cfg.Addr, ln6 != nil); off == "" {
		keys.Enable(port)
	} else {
		slog.Info("dashboard passkeys are off: "+off, "addr", cfg.Addr)
		keys.Disable(off)
	}
	errCh := serve(srv, ln, ln6)
	if ln6 != nil {
		slog.Info("spyder also listening", "addr", ln6.Addr().String())
	}
	stopDeviceRelay := startDeviceRelay(cfg.Addr, mcpHandler)
	defer stopDeviceRelay()
	if cfg.ProbeSudoGrants != nil {
		go reportSudoGrants(ctx, cfg.ProbeSudoGrants)
	}
	if cfg.SweepControlReverses && !cfg.Guest {
		if port := spydermcpParseListenPort(cfg.Addr); port > 0 {
			go sweepControlReverses(ctx, port)
		}
	}

	select {
	case <-ctx.Done():
		slog.Info("daemon: shutting down (signal or context cancel)")
		select {
		case <-reviewDone:
		case <-time.After(reviewShutdown):
			slog.Error("daemon: a review has not put its app back; going on without it")
		}
		stopDialIn()
		leftRunners := mcpHandler != nil && mcpHandler.StopAgents()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if tunnelSup != nil && !cfg.Guest {
			finishTunnel(shutdownCtx, tunnelSup, leftRunners)
		}
		stopTunnelSupervision()
		if logCapMgr != nil {
			logCapMgr.Close()
		}
		if appChanMgr != nil {
			appChanMgr.Close()
		}
		slog.Info("daemon: draining http server")
		_ = srv.Shutdown(shutdownCtx)
		slog.Info("daemon: shutdown complete")
		return nil
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("daemon: http server errored", "error", err)
			_ = srv.Close() // the other listener answers nothing more
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	}
}

// superviseIOSAgents health-checks tethered runners until ctx ends.
// The first tick is delayed so a short-lived process does not launch XCTest.
func superviseIOSAgents(ctx context.Context, h *spydermcp.Handler) {
	// The first pass comes soon after startup so a restart does not leave
	// automation down for a whole interval (🎯T191).
	timer := time.NewTimer(agentFirstTick)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			h.StopAgents()
			return
		case <-timer.C:
			h.TickAgents()
			timer.Reset(agentTickInterval)
		case <-h.AgentKicks():
			// A USB (re)attach: give the tunnel a moment, then pass now.
			select {
			case <-ctx.Done():
				h.StopAgents()
				return
			case <-time.After(agentKickDelay):
			}
			h.TickAgents()
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(agentTickInterval)
		}
	}
}

// Build wires up the MCP server and the REST handler on a shared
// http.ServeMux without starting a listener or the autoawake
// supervisor. Tests (and embedders) can compose this with their own
// transport. The returned mux serves `/mcp` (mcp-go streamable HTTP)
// and `/api/v1/<tool>` (JSON over POST — see package rest). The
// reservation store may be nil if `~/.spyder/reservations.json` is
// unreadable; callers that need strict enforcement should check.
// The returned Supervisor is non-nil when the bridge binary was found and
// should be started by the caller; it is nil when the bridge is unavailable
// (graceful degradation).
func Build(cfg Config) (http.Handler, *reservations.Store, *spydermcp.Handler, *logcapture.Manager, *appchannel.Manager) {
	srv := server.NewMCPServer(
		"spyder",
		cfg.Version,
		server.WithToolCapabilities(true),
	)

	invStore := inventory.New()
	// Reservation, alias and resolve calls look the inventory up many
	// times a second; check the file at most once a second (🎯T168).
	invStore.SetRecheckInterval(time.Second)
	// One daemon writes a data directory's durable stores (🎯T315):
	// reservations, standing orders, pending actions and the record of
	// installed builds are whole-file stores, and a second daemon on the
	// same directory would overwrite this one's changes and run the same
	// orders on the same devices. A daemon that is not the writer reads
	// the reservations that were there when it started, keeps its own in
	// memory, and runs nothing unattended.
	writer := true
	if err := datalock.Acquire(paths.Base(), "spyder serve "+cfg.Addr); err != nil {
		writer = false
		slog.Error("this daemon is not the writer of its data directory: its reservations stay in memory, and standing orders, pending actions and the build ledger are off. Give it its own SPYDER_DATA_DIR to use them", "error", err)
	}
	resvPath := filepath.Join(paths.Base(), "reservations.json")
	resvOpts := []reservations.Option{reservations.WithNormalizer(func(ref string) string {
		if entry, ok := invStore.Lookup(ref); ok && entry.Alias != "" {
			return entry.Alias
		}
		return ref
	})}
	if !writer {
		resvOpts = append(resvOpts, reservations.WithoutPersistence())
	}
	resvStore, err := reservations.New(resvPath, resvOpts...)
	if err != nil {
		slog.Error("reservations unavailable; strict mode disabled, and nothing unattended will run: without them nothing says who else is on a device",
			"path", resvPath, "error", err)
		resvStore = nil
	}

	runsPolicy := runsPolicyFromEnv()
	runsArchiver := runs.NewArchiver(paths.RunsArchiveBase())
	runsStore, err := runs.New(paths.RunsBase(),
		runs.WithPolicy(runsPolicy), runs.WithArchiver(runsArchiver))
	if err != nil {
		slog.Warn("runs store unavailable — artefact archiving disabled",
			"path", paths.RunsBase(), "error", err)
		runsStore = nil
	} else {
		// Retention archives (never deletes) closed runs; it can take
		// minutes on a large backlog, so it runs off the startup path.
		cfg.background(func() { retentionPass(runsStore, runsArchiver, runsPolicy) })
	}
	// Device listings no longer use temp directories; clear the ones
	// earlier daemons left behind (🎯T169).
	cfg.background(func() {
		if n := device.RemoveStaleDevicectlTempDirs("", 10*time.Minute); n > 0 {
			slog.Info("removed stale devicectl temp dirs", "count", n)
		}
	})

	blsStore, err := baselines.New(paths.BaselinesBase())
	if err != nil {
		slog.Warn("baselines store unavailable — visual-regression tools disabled",
			"path", paths.BaselinesBase(), "error", err)
		blsStore = nil
	}

	// Build the sim/emu pool if pool.yaml exists. Missing file is not an error
	// — the pool tools return a clear "not configured" message instead.
	var poolInst *pool.Pool
	poolCfgPath := paths.PoolConfigPath()
	if poolCfg, poolErr := pool.LoadConfig(poolCfgPath); poolErr == nil {
		// Open the SQLite hold ledger. Failure to open is logged but
		// non-fatal — the pool degrades to in-memory holds (which means
		// reservations are lost across restarts, just like before this
		// landed).
		var poolStore *poolstore.Store
		if s, err := poolstore.Open(filepath.Join(paths.Base(), "pool.db")); err != nil {
			slog.Warn("pool ledger unavailable — reservations will not survive restart",
				"path", filepath.Join(paths.Base(), "pool.db"), "error", err)
		} else {
			poolStore = s
		}
		opts := []pool.Option{pool.WithConfigPath(poolCfgPath)}
		if poolStore != nil {
			opts = append(opts, pool.WithStore(poolStore))
		}
		poolInst = pool.New(poolCfg, pool.RealExecutor{}, opts...)
		slog.Info("pool configured", "templates", len(poolCfg.Templates), "path", poolCfgPath)
	} else if !errors.Is(poolErr, os.ErrNotExist) {
		slog.Warn("pool config invalid — pool disabled",
			"path", poolCfgPath, "error", poolErr)
	}

	logCapMgr := logcapture.NewManager()
	appChanMgr := appchannel.NewManager()
	appChanMgr.SetPeerKey(func() (ed25519.PrivateKey, error) {
		return appchannel.EnsurePeerKey(appchannel.PeerKeyPath())
	})
	appchannel.SetSpyderVersion(cfg.Version)

	handlerOpts := []spydermcp.HandlerOption{
		spydermcp.WithInventory(invStore),
		spydermcp.WithLogCapture(logCapMgr),
		spydermcp.WithAppChannel(appChanMgr),
	}
	if resvStore != nil {
		handlerOpts = append(handlerOpts, spydermcp.WithReservations(resvStore))
	}
	if runsStore != nil {
		handlerOpts = append(handlerOpts, spydermcp.WithRuns(runsStore))
	}
	if blsStore != nil {
		handlerOpts = append(handlerOpts, spydermcp.WithBaselines(blsStore))
	}
	if poolInst != nil {
		handlerOpts = append(handlerOpts, spydermcp.WithPoolManager(poolInst))
	}

	handler := spydermcp.NewHandler(handlerOpts...)
	if notifications, err := notify.Open(filepath.Join(paths.Base(), "notifications.json"), notify.WaitDevice); err != nil {
		slog.Error("notifications unavailable", "error", err)
	} else {
		handler.SetNotifications(notifications)
	}
	// Unattended work needs this daemon to be the writer of its data
	// directory and to have its reservations.
	if writer && resvStore != nil {
		openOrders(handler)
	}
	// A second daemon on the directory reads and writes the same runs, which
	// is safe; conducting them is the writer's.
	if err := handler.OpenReview(paths.ReviewDir(), writer); err != nil {
		slog.Error("review mode unavailable", "error", err)
	}
	handler.SetVerifyStateDir(paths.VerifyDir())
	// Simulator leases (🎯T188); Run starts the reaper.
	if leases, err := simlease.New(&simlease.Args{
		Simctl:         simlease.XcrunSimctl{},
		Path:           filepath.Join(paths.Base(), "sim-leases.json"),
		ProvenancePath: filepath.Join(paths.Base(), "sim-provenance.json"),
		AuditPath:      filepath.Join(paths.Base(), "sim-prune.jsonl"),
		Android:        simlease.NewFSAndroid(),
		OnRelease:      func(simlease.Released) { handler.ForgetSimulatorCache() },
	}); err != nil {
		slog.Error("simulator leases unavailable", "error", err)
	} else {
		handler.SetSimLeases(leases)
	}

	// Kick off pool adoption in the background so startup latency stays
	// low. Adoption rebuilds inventory from live simctl/avdmanager state
	// plus the persisted hold ledger. The pool itself is purely
	// demand-driven — sims are only created in response to Acquire, so
	// there's no Reconcile/pre-mint step at startup.
	if poolInst != nil {
		cfg.background(func() {
			if err := poolInst.Adopt(context.Background()); err != nil {
				slog.Error("pool: adopt failed; proceeding with empty inventory", "error", err)
			}
			slog.Info("pool: adoption complete")
		})
	}

	for _, tool := range spydermcp.Definitions() {
		toolName := tool.Name
		srv.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// 🎯T99.1: pass the transport context so client disconnect and
			// tool-class deadlines can cancel in-flight work.
			return handler.Dispatch(ctx, toolName, req.GetArguments())
		})
	}

	routes := newRouteTable("main")
	// 30s heartbeat keeps idle Claude Code sessions' SSE GET streams from
	// being collapsed by OS/NAT after ~3 minutes of silence (🎯T40).
	// Without this, the next tool call after an idle period surfaces as
	// "MCP error -32000: Connection closed" before transparent reconnect
	// succeeds. mark3labs/mcp-go ships heartbeat disabled by default.
	routes.selfGated("/mcp", "every MCP call goes through Handler.Dispatch, which applies the owner gate verb by verb",
		server.NewStreamableHTTPServer(srv,
			server.WithHeartbeatInterval(30*time.Second),
			// 🎯T307: leases record the process on the other end of the connection.
			server.WithHTTPContextFunc(requester.WithRequest)))
	routes.selfGated(rest.Prefix, "REST verbs go through Handler.Dispatch (owner gate per verb); log_stream, the commentary routes and the redacted health view check the credential in their own handlers",
		rest.NewHandlerWithCommentary(handler, appChanMgr))
	// 🎯T91.5 the single-page dashboard over the app-channel surface.
	// REST for mutations; 🎯T139 Verify live feed at /ws/verify.
	if handler != nil {
		routes.owner(verify.WSPath, spydermcp.VerifyFeedRoute, handler.VerifyHub().HandleWS)
		// The report carries what verify_report does, and is gated the same.
		routes.owner(verify.ReportPathPrefix, spydermcp.VerifyReportRoute, handler.VerifyHub().HandleReport)
	}
	// 🎯T101/🎯T106 browser player: the wasm-compiled spyder player, served
	// at /player/?name=<server>. Attaches to the relay via /ws/wire like
	// the native player.
	pw := playerweb.NewHandler()
	routes.open(playerweb.Path, "redirect to the player page", http.RedirectHandler(playerweb.Path+"/",
		http.StatusMovedPermanently))
	routes.open(playerweb.Path+"/", "the player's static page and wasm carry no data", pw)
	// 🎯T91.4/T92.2 dev H.264 stream relay — between a ge server
	// and the dashboard browser player. Speaks ge's brokered wire.
	relay := streamrelay.New()
	const relayReason = "stream data plane: a ge server, a LAN player or a browser player dials it without the owner's credential"
	routes.openFunc("/ws/server", relayReason, relay.HandleServerSideband)
	routes.openFunc("/ws/server/wire/", relayReason, relay.HandleServerWire)
	routes.openFunc("/stream/player/", relayReason, relay.HandlePlayerConnect)
	routes.openFunc("/ws/wire", relayReason, relay.HandlePlayerWire) // ge's native player (PlayerWireBridge)
	routes.openFunc("/stream/servers", "the browser player's catalogue: server names and watcher counts", relay.HandleServerList)
	routes.owner("/stream/sessions", spydermcp.StreamSessionsRoute, relay.HandleSessionList) // 🎯T96 hop telemetry
	routes.owner("/stream/stats", spydermcp.StreamStatsRoute, relay.HandleStats)             // 🎯T283 bandwidth
	// 🎯T100.3: launch_player needs the catalogue + listen port for STREAM_ADDR.
	if handler != nil {
		handler.SetStreamRelay(relay, spydermcpParseListenPort(cfg.Addr))
		// 🎯T93.2: players bound over pigeon reach the same relay.
		if pb, err := buildPigeon(cfg, relay); err != nil {
			handler.SetPigeonUnavailable(err)
		} else {
			handler.SetPigeon(pb)
		}
	}
	// 🎯T286: a caller that shows the local-auth credential (the CLI) is
	// trusted for pair_player auto_confirm; every request must name this
	// machine in Host and, from a browser, come from the daemon's own
	// origin.
	cred, err := localauth.Ensure(localauth.Path())
	if err != nil {
		slog.Error("local auth credential unavailable; every owner-only verb (verify, install_app, orders, output paths, pair_player auto_confirm) will be refused",
			"path", localauth.Path(), "error", err)
	}
	spydermcp.WarnIfOwnerGateOff()
	// A dashboard page holds a session, never the credential. Passkeys are
	// off until Run holds localhost.
	sessions := localauth.NewSessions(localauth.SessionsPath(), cred)
	keys := passkey.New(&passkey.Args{
		Path:       filepath.Join(paths.Base(), "passkeys.json"),
		EnrolPath:  localauth.EnrolPath(),
		Credential: cred,
		Sessions:   sessions,
	})
	dash := dashboard.AtLocalhost(keys.Port, dashboard.NewHandler())
	const dashReason = "the page and its script carry no data; every call they make is gated like any other caller's"
	routes.open(dashboard.Path, dashReason, dash)
	routes.open(dashboard.Path+"/", dashReason, dash)
	routes.openFunc("/auth/status", "says only whether a passkey can be used here, and the ids of registered keys, which unlock nothing by themselves", keys.Status)
	routes.openFunc("/auth/unlock/challenge", "a random challenge, useless without a registered key", keys.Challenge)
	routes.openFunc("/auth/unlock", "opens a session only for an assertion signed, with the user verified, by a key the owner registered", keys.Unlock)
	routes.openFunc("/auth/lock", "ends only the session the caller itself shows", keys.Lock)
	routes.openFunc("/auth/redeem", "opens a session only for a one-time code the owner's `spyder dashboard` was given within the last minute", keys.Redeem)
	routes.owner("/auth/ticket", spydermcp.DashboardTicketRoute, keys.Ticket)
	routes.owner("/auth/register/challenge", spydermcp.PasskeyRegisterRoute, keys.RegisterChallenge)
	routes.owner("/auth/register", spydermcp.PasskeyRegisterRoute, keys.Register)
	routes.owner("/auth/keys", spydermcp.PasskeyKeysRoute, keys.Keys)
	routes.owner("/auth/keys/remove", spydermcp.PasskeyKeysRoute, keys.Remove)
	guard := hostguard.New(hostguard.ConfigFromEnv(cfg.Addr))
	guarded := guard.Wrap(localauth.Middleware(cred, sessions, routes.mux))
	all := routes.routes
	// The device relay: the one route a stream player on a device needs,
	// on its own listener. launch_player maps that port into the device,
	// never this one, so an app on the device reaches no REST or MCP verb.
	if handler != nil {
		deviceRoutes := newRouteTable("device")
		deviceRoutes.openFunc("/ws/wire", "the only route a stream player on a device reaches: the stream data plane, on a listener of its own", relay.HandlePlayerWire)
		handler.SetDeviceRelayHandler(guard.Wrap(deviceRoutes.mux))
		all = append(all, deviceRoutes.routes...)
	}
	return routedHandler{Handler: guarded, routes: all, passkeys: keys}, resvStore, handler, logCapMgr, appChanMgr
}

// buildPigeon creates the pigeon backend (🎯T93.2), or returns why it cannot
// be built (a damaged bindings.json, an unreadable identity, a relay CA that
// cannot be loaded). An empty relay still yields a backend so stored bindings
// can be listed and revoked.
// openOrders attaches the stores this daemon is the one writer of:
// pending actions (🎯T313), standing orders (🎯T315) and the durable
// record of installed builds they share.
func openOrders(handler *spydermcp.Handler) {
	// The device wait is the notification one, which admits an Android
	// device only once it is authorised.
	if pend, err := pending.Open(&pending.Args{
		Path:      filepath.Join(paths.Base(), "pending.json"),
		Wait:      notify.WaitReachable,
		Ready:     device.Usable,
		Reachable: device.Reachable,
		Idle:      handler.PendingIdle,
		Run:       handler.RunPendingAction,
		Report:    handler.ReportPendingAction,
	}); err != nil {
		slog.Error("pending actions unavailable", "error", err)
	} else {
		handler.SetPending(pend)
	}
	handler.SetSnapshotDir(filepath.Join(paths.Base(), "build-snapshots"))
	if err := handler.SetBuildLedger(filepath.Join(paths.Base(), "installed-builds.json")); err != nil {
		slog.Error("the record of installed builds could not be read; it starts empty, so standing orders may install a build a device already has", "error", err)
	}
	standingArgs := handler.StandingArgs()
	standingArgs.Path = filepath.Join(paths.Base(), "orders.json")
	standingArgs.Wait = notify.WaitReachable
	standingArgs.Absent = adbserver.WirelessBlocker
	standingArgs.Ready = device.Reachable
	standingArgs.Connection = device.ConnectionID
	standingArgs.Link = device.LinkID
	if orders, err := standing.Open(&standingArgs); err != nil {
		slog.Error("standing orders unavailable", "error", err)
	} else {
		handler.SetStanding(orders)
	}
}

func buildPigeon(cfg Config, relay *streamrelay.Relay) (*pigeonback.Backend, error) {
	dir := cfg.PigeonStateDir
	if dir == "" {
		dir = paths.PigeonDir()
	}
	pcfg := pigeonback.Config{StreamRelay: relay, StateDir: dir, RelayURL: cfg.PigeonRelay, Token: cfg.PigeonRelayToken, LAN: true}
	if cfg.PigeonRelay != "" && cfg.PigeonRelayCA != "" {
		// A relay CA that cannot be trusted is a fault the operator must see
		// (🎯T290): silently dropping the relay would make the pigeon verbs
		// claim "no relay configured" while one is.
		pem, err := os.ReadFile(cfg.PigeonRelayCA)
		if err != nil {
			slog.Error("pigeon: cannot load relay CA; pigeon unavailable", "path", cfg.PigeonRelayCA, "error", err)
			return nil, fmt.Errorf("pigeon is unavailable: the relay CA %s cannot be loaded: %w", cfg.PigeonRelayCA, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			slog.Error("pigeon: relay CA holds no PEM certificate; pigeon unavailable", "path", cfg.PigeonRelayCA)
			return nil, fmt.Errorf("pigeon is unavailable: the relay CA %s cannot be loaded: no PEM certificate found in it", cfg.PigeonRelayCA)
		}
		pcfg.TLS = &tls.Config{RootCAs: pool}
	}
	pb, err := pigeonback.New(pcfg)
	if err != nil {
		slog.Error("pigeon: backend unavailable", "state_dir", dir, "error", err)
		return nil, fmt.Errorf("pigeon is unavailable: its state in %s cannot be loaded: %w", dir, err)
	}
	return pb, nil
}

// spydermcpParseListenPort is a tiny local helper so daemon does not import
// mcp's unexported parseListenPort; mirrors ":3030" / "host:port" parsing.
// deviceRelayAddr is where the device relay listens: the address in
// spydermcp.DeviceRelayAddrEnv, else loopback on the main port + 4 (3034
// beside the default 3030). The port stays the same across restarts so a
// player already running on a device finds the relay again.
func deviceRelayAddr(mainAddr string) string {
	if v := strings.TrimSpace(os.Getenv(spydermcp.DeviceRelayAddrEnv)); v != "" {
		return v
	}
	_, port, err := net.SplitHostPort(mainAddr)
	p, perr := strconv.Atoi(port)
	if err != nil || perr != nil || p <= 0 || p+4 > 65535 {
		// The main port was picked by the system; so is this one.
		return "127.0.0.1:0"
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(p+4))
}

// startDeviceRelay serves the handler's device relay on its own loopback
// listener and tells the handler the port, or why there is none (then
// launch_player on a device fails with that reason instead of mapping the
// control port). It returns the listener's stop.
func startDeviceRelay(mainAddr string, handler *spydermcp.Handler) func() {
	if handler == nil || handler.DeviceRelayHandler() == nil {
		return func() {}
	}
	addr := deviceRelayAddr(mainAddr)
	if !listenaddr.IsLoopback(addr) {
		err := fmt.Errorf("%s=%s is not a loopback address", spydermcp.DeviceRelayAddrEnv, addr)
		slog.Error("device relay not started; launch_player on devices will fail", "error", err)
		handler.SetDeviceRelayPort(0, err)
		return func() {}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Error("device relay not started; launch_player on devices will fail", "addr", addr, "error", err)
		handler.SetDeviceRelayPort(0, err)
		return func() {}
	}
	port := ln.Addr().(*net.TCPAddr).Port
	handler.SetDeviceRelayPort(port, nil)
	slog.Info("device relay listening", "addr", ln.Addr().String(), "routes", "/ws/wire")
	srv := &http.Server{Handler: handler.DeviceRelayHandler()}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("device relay stopped; launch_player on devices will fail", "error", err)
			handler.SetDeviceRelayPort(0, err)
		}
	}()
	return func() { _ = srv.Close() }
}

func spydermcpParseListenPort(addr string) int {
	if addr == "" {
		return 3030
	}
	i := strings.LastIndex(addr, ":")
	if i < 0 {
		return 3030
	}
	p, err := strconv.Atoi(addr[i+1:])
	if err != nil || p <= 0 {
		return 3030
	}
	return p
}

// resolveIOSTunnelBinary returns the path to the bundled `ios` binary
// (the go-ios tunnel + CLI). Resolution order:
//
//  1. SPYDER_IOS_TUNNEL_BINARY environment variable.
//  2. <real-exe-dir>/../libexec/spyder/ios — the production install
//     layout. Homebrew installs spyder into the Cellar's bin/ and
//     the bundled ios binary into the Cellar's libexec/spyder/.
//     EvalSymlinks resolves the bin/ → Cellar symlink so the libexec
//     sibling is found relative to the real binary location.
//  3. bin/ios relative to the repo root — development fallback,
//     produced by `make build` alongside bin/spyder.
//
// Returns "" when no candidate exists; the caller logs a warning
// and proceeds without a tunnel (iOS-17+ DTX operations fail
// per-call rather than crashing the daemon).
func resolveIOSTunnelBinary() string {
	if env := os.Getenv("SPYDER_IOS_TUNNEL_BINARY"); env != "" {
		if _, err := os.Stat(env); err == nil {
			return env
		}
		slog.Warn("SPYDER_IOS_TUNNEL_BINARY set but binary not found",
			"path", env, "tunnel", "disabled")
		return ""
	}

	if exe, err := exePathReal(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "..", "libexec", "spyder", "ios")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}

	// Dev fallback: walk up from the executable looking for bin/ios
	// (parallel to bin/spyder).
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for range 5 {
			candidate := filepath.Join(dir, "ios")
			if _, err := os.Stat(candidate); err == nil && candidate != exe {
				slog.Info("iostunnel: using development build", "path", candidate)
				return candidate
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}

	slog.Warn("iostunnel: bundled `ios` binary not found — iOS-17+ DTX tools degraded; " +
		"set SPYDER_IOS_TUNNEL_BINARY or install via Homebrew")
	return ""
}

// exePathReal returns the path to the running executable with all
// symlinks resolved. Homebrew installs each formula in a versioned
// Cellar directory and links the binary into a flat bin/ —
// os.Executable returns the symlink path, but the libexec sibling
// lives next to the real binary inside the Cellar. Without resolving
// the symlink, every Homebrew-installed spyder fails to find the
// bundled tunnel binary.
func exePathReal() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return exe, nil
	}
	return resolved, nil
}

// retentionPass is pruneRunsOnStartup; tests replace it to hold the pass
// open.
var retentionPass = pruneRunsOnStartup

// pruneRunsOnStartup runs one retention pass: closed runs past the
// age/size bounds are archived (🎯T166) and removed only once their
// archive verifies.
func pruneRunsOnStartup(store *runs.Store, a *runs.Archiver, p runs.Policy) {
	if p.MaxAge <= 0 && p.MaxSize <= 0 {
		slog.Info("runs retention disabled (SPYDER_RUNS_MAX_AGE_DAYS=0, SPYDER_RUNS_MAX_SIZE_GB=0)")
		return
	}
	slog.Info("runs archive pass starting",
		"runs", store.BaseDir(), "archive", a.Dir(), "method", a.Method(),
		"max_age", p.MaxAge, "max_size_bytes", p.MaxSize, "quiet", p.Quiet)
	res, err := store.Prune()
	if err != nil {
		slog.Error("runs archive pass failed", "error", err)
		return
	}
	var raw, arch int64
	for _, rec := range res.Archived {
		slog.Info("runs: archived",
			"run", rec.RunID, "archive", rec.ArchivePath, "method", rec.ArchiveMethod,
			"raw_bytes", rec.RawBytes, "archive_bytes", rec.ArchiveBytes,
			"verified", rec.Verification.OK(), "original_removed", rec.OriginalRemoved)
		if rec.OriginalRemoved {
			raw += rec.RawBytes
			arch += rec.ArchiveBytes
		}
	}
	for _, id := range res.Failed {
		slog.Error("runs: archive verification failed; original kept", "run", id)
	}
	slog.Info("runs archive pass done",
		"archived_removed", len(res.Removed), "failed", len(res.Failed),
		"skipped", res.Skipped, "retained", res.Retained,
		"raw_bytes", raw, "archive_bytes", arch)
}

// runsPolicyFromEnv reads the retention overrides from environment
// variables. Zero either bound disables it; negative values are
// treated as zero. SPYDER_RUNS_MAX_SIZE_GB accepts fractions (e.g.
// 0.5). SPYDER_RUNS_ARCHIVE_QUIET_MINUTES (default 120) is how long a
// run must have been closed and untouched before it is archived.
func runsPolicyFromEnv() runs.Policy {
	days := envInt("SPYDER_RUNS_MAX_AGE_DAYS", defaultRunsMaxAgeDays)
	gb := envFloat("SPYDER_RUNS_MAX_SIZE_GB", defaultRunsMaxSizeGB)
	quiet := envInt("SPYDER_RUNS_ARCHIVE_QUIET_MINUTES", int(runs.DefaultQuiet/time.Minute))
	p := runs.Policy{}
	if days > 0 {
		p.MaxAge = time.Duration(days) * 24 * time.Hour
	}
	if gb > 0 {
		p.MaxSize = int64(gb * 1024 * 1024 * 1024)
	}
	if quiet > 0 {
		p.Quiet = time.Duration(quiet) * time.Minute
	}
	return p
}

func envFloat(key string, fallback float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		slog.Warn("ignoring non-numeric env override",
			"key", key, "value", v, "using", fallback)
		return fallback
	}
	return f
}

func envInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		slog.Warn("ignoring non-integer env override",
			"key", key, "value", v, "using", fallback)
		return fallback
	}
	return n
}

// telemetryRecorder is what a daemon runs to record into the telemetry
// database: the minute battery and link sampler, and the connection
// history. *spydermcp.Handler satisfies it.
type telemetryRecorder interface {
	StartBatterySampler(ctx context.Context)
	StartLinkHistory(ctx context.Context)
}

// startTelemetryRecorders starts the recorders in the background, unless
// this daemon is a guest on state the owner's daemon shares: it would
// record every sample and event a second time.
func startTelemetryRecorders(ctx context.Context, r telemetryRecorder, guest bool) {
	if guest {
		return
	}
	go r.StartBatterySampler(ctx)
	go r.StartLinkHistory(ctx)
}

// listenIPv6Twin listens on [::1] at addr's port when addr is an IPv4-only
// address (127.0.0.1, localhost or 0.0.0.0) with a fixed port: none covers
// ::1, so another process could bind it. It returns nil, nil for any other
// addr: a bare ":port" or "[::]:port" bind is dual-stack, and a
// system-chosen port has no twin to hold. A Mac with no ::1 at all has none
// either, and nobody else can hold it.
func listenIPv6Twin(addr string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || (host != "127.0.0.1" && host != "localhost" && host != "0.0.0.0") || port == "" || port == "0" {
		return nil, nil
	}
	ln, err := net.Listen("tcp6", net.JoinHostPort("::1", port))
	if errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EAFNOSUPPORT) {
		return nil, nil
	}
	return ln, err
}

// passkeyPort is the port at which a page at http://localhost is certainly
// this daemon's, or why there is none. twin says the daemon holds [::1].
// Only an address bound by name is held: beside a wildcard bind another
// process can still bind 127.0.0.1 or ::1 on the same port, and it answers
// first.
func passkeyPort(addr string, twin bool) (port, off string) {
	host, port, err := net.SplitHostPort(addr)
	switch {
	case err != nil || port == "" || port == "0":
		return "", "the daemon's port is not a fixed one"
	case host == "" || host == "::" || host == "0.0.0.0":
		return "", "the daemon listens on every network address (" + addr + "), which lets another program on this Mac answer at localhost instead of it. Start it on 127.0.0.1:" + port + " to use passkeys"
	case host != "127.0.0.1" && host != "localhost":
		return "", "the daemon does not listen on 127.0.0.1 (" + addr + "). Start it on 127.0.0.1:" + port + " to use passkeys"
	case !twin:
		return "", "this Mac has no IPv6 loopback address for the daemon to hold"
	}
	return port, ""
}

// serve runs srv on ln and, beside it, on ln6 when there is one, and sends
// why the first of them stopped. Without [::1] a page at localhost may no
// longer be the daemon's, and a client that dials localhost may reach another
// process: so the daemon ends then, as it does not start without it.
func serve(srv *http.Server, ln, ln6 net.Listener) <-chan error {
	errCh := make(chan error, 2)
	go func() { errCh <- srv.Serve(ln) }()
	if ln6 != nil {
		go func() {
			if err := srv.Serve(ln6); !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("the [::1] listener stopped: %w", err)
			}
		}()
	}
	return errCh
}

// reportSudoGrants records which sudo grants are in place and logs what
// the owner must fix, with the command that fixes it.
func reportSudoGrants(ctx context.Context, probe func(context.Context) wedge.SudoGrants) {
	g := probe(ctx)
	wedge.RecordSudoGrants(g)
	for _, p := range g.Problems() {
		if g.LegacyHelper == wedge.GrantPresent {
			slog.Error("sudo grant: "+p, "legacy_helper_grant", g.LegacyHelper, "recovery_grant", g.Recovery, "source", g.Source)
		} else {
			slog.Warn("sudo grant: "+p, "legacy_helper_grant", g.LegacyHelper, "recovery_grant", g.Recovery, "source", g.Source)
		}
	}
}

// sweepControlReverses removes adb reverses to the control port on the
// devices attached now. A reverse lasts only while its device stays
// attached, so a device that attaches later carries none from an older
// daemon.
func sweepControlReverses(ctx context.Context, port int) {
	removed, err := device.SweepReversesToHostPort(ctx, port)
	for serial, specs := range removed {
		slog.Warn("removed adb reverse mappings to the control port that an older spyder left; apps on the device reached every verb through them",
			"device", serial, "device_ports", strings.Join(specs, ","), "control_port", port)
	}
	if err != nil {
		slog.Warn("adb reverse sweep of the control port incomplete", "control_port", port, "error", err)
	}
}

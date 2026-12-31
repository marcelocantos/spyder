// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	goios_ios "github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/afc"
	"github.com/danielpaulus/go-ios/ios/appservice"
	"github.com/danielpaulus/go-ios/ios/crashreport"
	"github.com/danielpaulus/go-ios/ios/diagnostics"
	"github.com/danielpaulus/go-ios/ios/house_arrest"
	"github.com/danielpaulus/go-ios/ios/installationproxy"
	"github.com/danielpaulus/go-ios/ios/instruments"
	"github.com/danielpaulus/go-ios/ios/ostrace"
	"github.com/danielpaulus/go-ios/ios/zipconduit"
	"github.com/marcelocantos/spyder/internal/agent"
	"github.com/marcelocantos/spyder/internal/goios"
	"github.com/marcelocantos/spyder/internal/health"
	"github.com/marcelocantos/spyder/internal/network"
	"github.com/marcelocantos/spyder/internal/oslog"
)

// stateTTL bounds how often we re-query a device. Tools called in quick
// succession (e.g. from an agent reasoning loop) share a snapshot so the
// device isn't hammered.
const stateTTL = 2 * time.Second

// devicectlTimeoutSeconds caps every per-device devicectl invocation so
// an unresponsive device can't wedge a caller. We pass it through as
// devicectl's own --timeout flag (its internal machinery aborts the
// underlying CoreDevice operation cleanly) AND wrap with a
// CommandContext deadline a couple of seconds longer so the Go side
// reaps even if devicectl misbehaves on the timeout.
const (
	devicectlTimeoutSeconds = 30
	devicectlTimeout        = (devicectlTimeoutSeconds + 2) * time.Second
)

// devicectlListTimeout bounds the one devicectl census a listing runs
// (🎯T169), well inside the 15 s dispatch deadline of the `devices` verb.
const devicectlListTimeout = 8 * time.Second

// IOSAdapter talks to iOS devices via in-process go-ios calls.
// USB installs use go-ios zipconduit (🎯T98). Paired network-only
// orders and pending actions use CoreDevice, which can reach a device
// that is absent from usbmux. See ios_wireless.go.
type IOSAdapter struct {
	goios *goios.Resolver
	// ddi mounts a device's developer services when the app service is
	// refused for want of them (🎯T191).
	ddi *ddiHealer
	// onAgentKick, when set, asks for an immediate agent supervision pass
	// after a USB (re)attach, instead of waiting for the next tick.
	onAgentKick func()
	// ipPool holds one cached installation_proxy connection per UDID.
	// installation_proxy is the highest-churn service spyder uses
	// (every ListApps + ResolveExecutable + bundle-id resolution
	// opens one), and the per-RPC open/close churn appears to be a
	// trigger for the usbmuxd-wedge symptom (🎯T67). Reusing one
	// connection per device collapses N opens to 1. Pool serialises
	// operations on the cached connection — installation_proxy is
	// not safe for concurrent use anyway.
	ipPool *goios.ServicePool[*installationproxy.Connection]
	// asPool caches one appservice connection per UDID. Each
	// LaunchApp / TerminateApp / AppPID currently opens a fresh
	// appservice DTX channel; pooling collapses launch-then-verify
	// cycles to a single open.
	asPool *goios.ServicePool[*appservice.Connection]
	// ssPool caches one instruments.ScreenshotService per UDID. The
	// DTX handshake costs ~150ms on iOS-17+ tunnels; pooling makes
	// repeated screenshots (visual diff loops, recording fallbacks)
	// effectively free after the first.
	ssPool *goios.ServicePool[*instruments.ScreenshotService]

	mu    sync.Mutex
	cache map[string]cachedState

	// healthModel, when set (by the daemon via SetHealthModel), receives
	// per-device health transitions driven by usbmux attach/detach and
	// tunnel re-establish outcomes (🎯T90). nil in unit tests and until
	// the daemon wires it in. pinned reports whether a device is marked
	// must-be-connected (expected_present); nil means "none pinned".
	healthModel *health.Model
	pinned      func(udid string) bool
	now         func() time.Time

	// fwdStore tracks live usbmux TCP forwards (🎯T112 port_forward_*).
	fwdStore iosForwardStore

	// pidProbe replaces only the AppPID discovery/connection seam in
	// hermetic deploy tests. Production adapters leave it nil.
	pidProbe *IOSProcessProbe

	// automation is the resident XCTest host when supervision is on.
	// Nil unless NewAutomationHost bound this adapter (🎯T163).
	automation *AutomationHost

	// onTether reports USB attach/detach to the agent supervisor.
	// reconnected distinguishes a successful rebuild after a real
	// detach/attach pair from startup enumeration. Nil without supervision.
	onTether func(udid string, up, reconnected bool)

	// listDevices overrides the go-ios usbmux enumeration. Nil calls
	// ListDevices. The live journey leaves it nil so List cannot
	// disagree with usbmuxd.
	listDevices func() (goios_ios.DeviceList, error)

	// usbmuxSeen observes the serials listDevices returned, before
	// lockdown enrichment. It cannot add or remove any. Nil in production.
	usbmuxSeen func([]string)

	// deviceValues overrides the per-device lockdown GetValues read and
	// devicectlList the devicectl census. Nil in production.
	deviceValues  func(goios_ios.DeviceEntry) (goios_ios.GetAllValuesResponse, error)
	devicectlList func(ctx context.Context) ([]byte, error)

	// List coalescing (🎯T170). listMu guards the fields below.
	// identities caches each device's lockdown values by UDID for
	// as long as usbmux keeps reporting it, so a listing does not open a
	// TLS lockdown session per device per call.
	listMu       sync.Mutex
	listInFlight chan struct{}
	listResult   []Info
	listErr      error
	identities   map[string]goios_ios.GetAllValuesResponse

	// runwda reinstates a live ios runwda after the device leaves the
	// tunnel and comes back (🎯T167). Nil until BindRunwda.
	runwda *runwdaHost

	// Counts of input inject, app launch, and app terminate. A runwda
	// reinstantiation must leave all three at zero.
	controlInputs     atomic.Uint64
	controlLaunches   atomic.Uint64
	controlTerminates atomic.Uint64
}

// IOSProcessListConn is the appservice ListProcesses subset used by AppPID.
// A test probe can implement it without opening a physical DTX channel.
type IOSProcessListConn interface {
	ListProcesses() ([]appservice.Process, error)
}

// IOSProcessProbe provides a hermetic iOS-17+ AppPID connection seam.
// Acquire must return a release function; Invalidate runs after release so
// the next Acquire creates a fresh connection. Intended for test adapters.
type IOSProcessProbe struct {
	InstalledFolder     func(id, bundleID string) (string, error) // legacy iOS<=16 only
	InstalledExecutable func(id, bundleID string) (string, error) // modern exact full path
	MajorVersion        func(id string) (int, error)
	Acquire             func(id string) (IOSProcessListConn, func(), error)
	AcquireContext      func(ctx context.Context, id string) (IOSProcessListConn, func(), func(), error)
	Invalidate          func(id string)
	// Kill, when set, handles terminate after the pid lookup. Hermetic
	// probes have no devicectl or appservice pool. Production leaves it nil.
	Kill func(id, bundle string, pid int) error
	// ForceKill is the SIGKILL that follows a Kill the app ignored.
	ForceKill func(id, bundleID string, pid int) error
	// ExitWait bounds each wait for a signalled process to exit.
	// Zero means the production bounds.
	ExitWait time.Duration
}

// NewIOSProcessProbeAdapter makes an AppPID/TerminateApp test adapter without
// touching go-ios. The caller supplies every probe function; the adapter is
// only suitable for flows that do not need a real KillProcess RPC.
func NewIOSProcessProbeAdapter(probe IOSProcessProbe) *IOSAdapter {
	return &IOSAdapter{pidProbe: &probe}
}

type cachedState struct {
	state State
	at    time.Time
}

// Resolver exposes the adapter's goios.Resolver for tunnel recovery
// (🎯T89) and daemon-level usbmux watching.
func (a *IOSAdapter) Resolver() *goios.Resolver {
	return a.goios
}

// InvalidateDevice drops the session cache, service pools, and state
// snapshot for udid. Implements goios.ServicePoolInvalidator for the
// usbmux watcher (🎯T89.2). Routes through Resolver.Invalidate so the
// onInvalidate hook (pools) fires once.
func (a *IOSAdapter) InvalidateDevice(udid string) {
	if a == nil || a.goios == nil || udid == "" {
		return
	}
	a.goios.Invalidate(udid)
}

// NewIOSAdapter returns a new iOS adapter wired to a default-tunnel
// goios.Resolver (127.0.0.1:60105 — the `ios tunnel start --userspace`
// registry endpoint).
func NewIOSAdapter() *IOSAdapter {
	resolver := goios.New(goios.DefaultTunnelHost, goios.DefaultTunnelPort)
	ddi := newDDIHealer()
	a := &IOSAdapter{
		goios: resolver,
		ddi:   ddi,
		ipPool: goios.NewServicePool(
			resolver,
			func(dev goios_ios.DeviceEntry) (*installationproxy.Connection, error) {
				return installationproxy.New(dev)
			},
			func(c *installationproxy.Connection) error {
				c.Close()
				return nil
			},
			60*time.Second,
		),
		asPool: goios.NewServicePool(
			resolver,
			appservice.New,
			func(c *appservice.Connection) error {
				return c.Close()
			},
			60*time.Second,
		),
		ssPool: goios.NewServicePool(
			resolver,
			func(dev goios_ios.DeviceEntry) (*instruments.ScreenshotService, error) {
				return instruments.NewScreenshotService(dev)
			},
			func(c *instruments.ScreenshotService) error {
				c.Close()
				return nil
			},
			60*time.Second,
		),
		cache: map[string]cachedState{},
		now:   time.Now,
	}
	// When the resolver invalidates a UDID (T89 re-establish / detach),
	// drop pooled DTX connections so the next call re-handshakes.
	resolver.SetOnInvalidate(func(udid string) {
		if a.ipPool != nil {
			a.ipPool.Invalidate(udid)
		}
		if a.asPool != nil {
			a.asPool.Invalidate(udid)
		}
		if a.ssPool != nil {
			a.ssPool.Invalidate(udid)
		}
		a.mu.Lock()
		delete(a.cache, udid)
		a.mu.Unlock()
	})
	return a
}

// SetHealthModel wires the live health model (and an optional pinned-device
// predicate) into the adapter so usbmux attach/detach and tunnel-recovery
// outcomes drive per-device health (🎯T90). Called once by the daemon after
// both the adapter and the health supervisor exist. A nil model disables
// device-health reporting (the default in tests).
func (a *IOSAdapter) SetHealthModel(m *health.Model, pinned func(udid string) bool) {
	a.mu.Lock()
	a.healthModel = m
	a.pinned = pinned
	a.mu.Unlock()
}

// deviceRecoveryPolicy governs how many consecutive tunnel re-establish
// failures a device tolerates before its health escalates to
// needs_attention (surfaced by the T90.4 notifier).
var deviceRecoveryPolicy = health.Policy{MaxAttempts: 2, BaseBackoff: 2 * time.Second}

// deviceHealthID is the health-model entity for a device's overall health.
func deviceHealthID(udid string) health.ID {
	return health.ID{Kind: health.KindDevice, Name: udid}
}

func (a *IOSAdapter) healthEnabled() (*health.Model, bool) {
	a.mu.Lock()
	m := a.healthModel
	a.mu.Unlock()
	return m, m != nil
}

func (a *IOSAdapter) isPinned(udid string) bool {
	a.mu.Lock()
	p := a.pinned
	a.mu.Unlock()
	return p != nil && p(udid)
}

// ensureDeviceRegistered registers the device entity with the recovery
// policy the first time it is seen, so RecoveryFailed can escalate. It does
// NOT re-register (which would reset the attempt counter) on later calls.
func (a *IOSAdapter) ensureDeviceRegistered(m *health.Model, udid string) health.ID {
	id := deviceHealthID(udid)
	if _, ok := m.Get(id); !ok {
		m.Register(id, health.KindDevice, deviceRecoveryPolicy)
	}
	return id
}

// reportAttach marks a device present/healthy in the model on a usbmux
// attach — clearing a prior absent/degraded state when it comes back.
func (a *IOSAdapter) reportAttach(udid string) {
	m, ok := a.healthEnabled()
	if !ok {
		return
	}
	id := a.ensureDeviceRegistered(m, udid)
	m.Observe(id, true, "usbmux attach")
}

// reportDetach classifies a usbmux detach (physical removal, pinned or not)
// and applies the verdict to the model: a non-pinned unplug stays
// informational (absent_unexpected), a pinned device's absence surfaces for
// attention.
func (a *IOSAdapter) reportDetach(udid string) {
	m, ok := a.healthEnabled()
	if !ok {
		return
	}
	id := a.ensureDeviceRegistered(m, udid)
	now := a.now()
	ev := health.Evidence{
		UDID:            udid,
		Now:             now,
		LastDetach:      now,
		ExpectedPresent: a.isPinned(udid),
		Oracles:         []health.OracleReading{{Source: "usbmux", Present: false, Observed: true}},
	}
	health.ApplyAssessment(m, id, health.Classify(ev))
}

// reportReestablish drives the device's health through a tunnel re-establish
// attempt: healthy on success, and — after deviceRecoveryPolicy consecutive
// failures — needs_attention (an attached device whose tunnel can't be built).
func (a *IOSAdapter) reportReestablish(udid string, reErr error) {
	m, ok := a.healthEnabled()
	if !ok {
		return
	}
	id := a.ensureDeviceRegistered(m, udid)
	if reErr == nil {
		m.RecoverySucceeded(id)
		return
	}
	m.Observe(id, false, "tunnel re-establish failed")
	m.RecoveryStarted(id)
	m.RecoveryFailed(id, reErr.Error())
}

// iosTunnelRecovery adapts the adapter's Resolver + service pools to
// goios.TunnelRecovery: every tunnel-registry action also flushes the
// per-device pooled service connections and state cache, which a device
// re-enumeration silently invalidates. Without this, a re-attached
// device could keep serving from a dead pooled installation_proxy /
// appservice / screenshot connection until the first per-call error
// lazily evicted it.
type iosTunnelRecovery struct{ a *IOSAdapter }

func (r iosTunnelRecovery) Invalidate(udid string) {
	if r.a.goios != nil {
		r.a.goios.Invalidate(udid)
	}
	r.a.invalidatePools(udid)
	// A plain attach (startup snapshot or fresh hot-plug): the device is
	// present, so reflect it as healthy — clearing any prior absent state.
	r.a.reportAttach(udid)
	r.a.runwdaAttached(udid)
	r.a.notifyTether(udid, true, false)
}

func (r iosTunnelRecovery) DropTunnel(udid string) error {
	r.a.invalidatePools(udid)
	if r.a.goios == nil {
		return fmt.Errorf("ios: no tunnel resolver for %s", udid)
	}
	err := r.a.goios.DropTunnel(udid)
	r.a.reportDetach(udid)
	if err != nil {
		// A failed DELETE is not a disconnect. usbmux still lists the
		// device, and the supervisor must not be told otherwise.
		return err
	}
	r.a.runwdaDisappeared(udid)
	r.a.notifyTether(udid, false, false)
	return nil
}

func (r iosTunnelRecovery) ReestablishTunnel(udid string) error {
	r.a.invalidatePools(udid)
	if r.a.goios == nil {
		return fmt.Errorf("ios: no tunnel resolver for %s", udid)
	}
	err := r.a.goios.ReestablishTunnel(udid)
	r.a.reportReestablish(udid, err)
	if err != nil {
		return err
	}
	r.a.runwdaReappeared(udid)
	// Reestablish is dispatched only after a usbmux detach/attach pair.
	// It remains a reconnect even when the preceding DELETE failed.
	r.a.notifyTether(udid, true, true)
	return nil
}

// SetTetherNotify registers the USB attach/detach edge for agent
// supervision (🎯T163). reconnected is true only after a successful
// rebuild following an observed detach/attach pair. Passing nil clears it.
func (a *IOSAdapter) SetTetherNotify(fn func(udid string, up, reconnected bool)) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.onTether = fn
	a.mu.Unlock()
}

func (a *IOSAdapter) notifyTether(udid string, up, reconnected bool) {
	if a == nil || udid == "" {
		return
	}
	a.mu.Lock()
	fn := a.onTether
	a.mu.Unlock()
	if fn != nil {
		fn(udid, up, reconnected)
	}
}

// BindSupervisor wires the usbmux listener edge to the supervisor that
// owns the resident runner. The listener calls this hook from DropTunnel
// and ReestablishTunnel. Callers do not poke the tether bit themselves.
func (a *IOSAdapter) BindSupervisor(sup *agent.Supervisor) {
	if a == nil {
		return
	}
	if sup == nil {
		a.SetTetherNotify(nil)
		return
	}
	a.SetTetherNotify(func(udid string, up, reconnected bool) {
		var err error
		if reconnected {
			_, err = sup.Reconnect(udid)
			slog.Info("agent USB reconnect: fresh attempt budget", "device", udid)
		} else {
			_, err = sup.NoteTether(udid, up)
		}
		if err != nil {
			slog.Warn("agent tether", "device", udid, "up", up, "error", err)
		}
		if up {
			a.mu.Lock()
			kick := a.onAgentKick
			a.mu.Unlock()
			if kick != nil {
				kick()
			}
		}
	})
}

// SetAgentKick registers a callback that runs an agent supervision pass
// soon, used after a USB (re)attach so automation does not wait for the
// next periodic tick.
func (a *IOSAdapter) SetAgentKick(fn func()) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.onAgentKick = fn
	a.mu.Unlock()
}

// SetUsbmuxSeen registers an observer for the raw usbmux serials.
// Passing nil clears it. The observer cannot change List's result.
func (a *IOSAdapter) SetUsbmuxSeen(fn func([]string)) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.usbmuxSeen = fn
	a.mu.Unlock()
}

func (a *IOSAdapter) usbmuxDevices() (goios_ios.DeviceList, error) {
	if a != nil && a.listDevices != nil {
		return a.listDevices()
	}
	return goios_ios.ListDevices()
}

// invalidatePools evicts every per-device cached resource for udid: the
// three service-connection pools and the state snapshot cache. The
// Resolver's own DeviceEntry cache is handled by its Invalidate.
func (a *IOSAdapter) invalidatePools(udid string) {
	a.ipPool.Invalidate(udid)
	a.asPool.Invalidate(udid)
	a.ssPool.Invalidate(udid)
	a.mu.Lock()
	delete(a.cache, udid)
	a.mu.Unlock()
}

// listenerReconnectDelay is the pause before re-opening the usbmux
// listen connection after it drops. usbmuxd itself restarts in this
// repo's problem space (the wedge-killer, OS updates), which tears down
// the listen socket — a one-shot listener would silently stop grooming
// the registry after the first such blip.
const listenerReconnectDelay = 2 * time.Second

// StartTunnelListener subscribes to usbmux attach/detach notifications
// and keeps the tunnel registry (and this adapter's pooled connections)
// fresh across device re-enumeration (🎯T89.2). It blocks until ctx is
// cancelled, so callers run it in a goroutine.
//
// The listen connection is reconnected with a fixed backoff when it
// drops (usbmuxd restart, transient error) so a single blip doesn't
// permanently disable event-based recovery; the lazy consumer-side
// recovery (🎯T89.1) remains the backstop in any gap. One Listener
// instance spans reconnects so its re-enumeration bookkeeping persists.
// (🎯T90.5 folds this ad-hoc loop into the general supervised-stream
// abstraction.)
func (a *IOSAdapter) StartTunnelListener(ctx context.Context) {
	l := goios.NewListener(iosTunnelRecovery{a})
	for ctx.Err() == nil {
		src, err := goios.NewUsbmuxEventSource()
		if err != nil {
			slog.Warn("ios: usbmux listener unavailable; will retry",
				"error", err, "retry_in", listenerReconnectDelay.String())
			if !sleepCtx(ctx, listenerReconnectDelay) {
				return
			}
			continue
		}
		slog.Info("ios: usbmux tunnel listener started")
		l.Run(ctx, src) // blocks until the stream errors or ctx is cancelled
		if ctx.Err() != nil {
			return
		}
		slog.Info("ios: usbmux listener stream ended; reconnecting",
			"retry_in", listenerReconnectDelay.String())
		if !sleepCtx(ctx, listenerReconnectDelay) {
			return
		}
	}
}

// sleepCtx sleeps for d or until ctx is cancelled. Returns true if the
// full duration elapsed, false if ctx was cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// List returns iOS devices that are currently reachable. The set is the
// union of:
//
//   - go-ios's USBMux enumeration (with per-device lockdown enrichment
//     for the human-friendly fields). iOS ≤16 entries need a
//     successful lockdown probe to be included; iOS-17+ entries are
//     always included but marked TunnelPending when devicectl hasn't
//     reported `tunnelState=connected` yet (🎯T84).
//   - `xcrun devicectl list devices` for any USBMux-invisible devices
//     in the `connected` state (rare — usually devicectl is a subset
//     of usbmux).
//
// When neither source is available the function returns an empty list
// rather than an error — matching the Android adapter's behaviour when
// adb is absent.
func (a *IOSAdapter) List() ([]Info, error) {
	// Concurrent callers share one in-flight listing (🎯T170): a caller
	// that arrives while a census is running waits for it and gets its
	// result, instead of starting another. A caller arriving after it
	// finished starts a fresh one, so List never returns a stale view.
	// Callers get their own copy of the slice.
	a.listMu.Lock()
	if wait := a.listInFlight; wait != nil {
		a.listMu.Unlock()
		<-wait
		a.listMu.Lock()
		out, err := append([]Info(nil), a.listResult...), a.listErr
		a.listMu.Unlock()
		return out, err
	}
	done := make(chan struct{})
	a.listInFlight = done
	a.listMu.Unlock()

	devices, err := a.listUncached()

	a.listMu.Lock()
	a.listResult, a.listErr = devices, err
	a.listInFlight = nil
	a.listMu.Unlock()
	close(done)
	return append([]Info(nil), devices...), err
}

// listUncached runs one census: usbmux enumeration, cached lockdown
// identities, and a single bounded devicectl listing read from stdout.
func (a *IOSAdapter) listUncached() ([]Info, error) {
	var devices []Info

	// Primary source: go-ios's usbmux enumeration. The serials are
	// logged before lockdown enrichment and before devicectl runs, and
	// every one of them is ranged below. Nothing here removes a serial
	// usbmux still reports.
	devList, listErr := a.usbmuxDevices()
	if listErr == nil {
		serials := make([]string, len(devList.DeviceList))
		for i, dev := range devList.DeviceList {
			serials[i] = dev.Properties.SerialNumber
		}
		slog.Info("ios usbmux devices", "serials", serials)
		if a != nil {
			a.mu.Lock()
			seen := a.usbmuxSeen
			a.mu.Unlock()
			if seen != nil {
				seen(append([]string(nil), serials...))
			}
		}
	}

	// One devicectl census serves both the connected filter and the
	// merge of usbmux-invisible devices (🎯T169: it used to run twice,
	// each time through a fresh temp directory).
	var devicectlJSON []byte
	if a.devicectlList != nil || hasXcrun() {
		ctx, cancel := context.WithTimeout(context.Background(), devicectlListTimeout)
		data, err := a.runDevicectlList(ctx)
		cancel()
		if err == nil {
			devicectlJSON = data
		}
	}
	var connected map[string]bool
	if devicectlJSON != nil {
		connected, _ = parseDevicectlConnectedIOSDevices(devicectlJSON)
	}

	// Per-device lockdown enrichment for the human-friendly fields.
	//
	// For iOS-17+, devicectl's connected set is advisory (it gates
	// the TunnelPending flag), not a filter — surfacing tunnel-
	// pending devices instead of dropping them means USB-connected
	// devices on a settling RSD tunnel still show up in `spyder
	// devices` and the user can tell something's there even when
	// install/launch would fail with a "tunnel not ready" error.
	// CoreDevice doesn't talk to iOS ≤16 devices at all, so those
	// gate purely on a successful lockdown probe (the legacy oracle).
	if listErr == nil {
		present := make(map[string]bool, len(devList.DeviceList))
		for _, dev := range devList.DeviceList {
			udid := dev.Properties.SerialNumber
			present[udid] = true
			info := Info{UUID: udid, Platform: "ios"}
			values, gerr := a.identity(dev)
			if gerr == nil {
				info.Name = values.Value.DeviceName
				info.Model = values.Value.ProductType
				if values.Value.ProductVersion != "" {
					info.OS = "iOS " + values.Value.ProductVersion
				}
			}
			major := 0
			if gerr == nil {
				major = goios.ParseIOSMajor(values.Value.ProductVersion)
			}
			include, pending := classifyUSBMuxEntry(major, gerr == nil, udid, connected)
			if !include {
				continue
			}
			info.TunnelPending = pending
			devices = append(devices, info)
		}
		a.forgetIdentitiesExcept(present)
	}

	if devicectlJSON != nil {
		if parsed, err := parseDevicectlList(devicectlJSON); err == nil {
			// parseDevicectlList already filters by tunnelState
			// internally for the merge step.
			filtered := parsed[:0]
			for _, d := range parsed {
				if connected == nil || connected[d.UUID] {
					filtered = append(filtered, d)
				}
			}
			devices = mergeIOSDevices(devices, filtered)
		}
	}

	return devices, nil
}

// identity returns a device's lockdown values, cached by UDID while
// usbmux keeps reporting the device (🎯T170). Name, model and OS version
// do not change while a device stays attached; a replug re-reads them.
// Failures are not cached, so a device whose lockdown was not ready is
// probed again on the next listing.
func (a *IOSAdapter) identity(dev goios_ios.DeviceEntry) (goios_ios.GetAllValuesResponse, error) {
	udid := dev.Properties.SerialNumber
	a.listMu.Lock()
	values, ok := a.identities[udid]
	a.listMu.Unlock()
	if ok {
		return values, nil
	}
	read := a.deviceValues
	if read == nil {
		read = goios_ios.GetValues
	}
	values, err := read(dev)
	if err != nil {
		return values, err
	}
	a.listMu.Lock()
	if a.identities == nil {
		a.identities = map[string]goios_ios.GetAllValuesResponse{}
	}
	a.identities[udid] = values
	a.listMu.Unlock()
	return values, nil
}

// forgetIdentitiesExcept drops cached identities for devices usbmux no
// longer reports, so a device that comes back is read afresh.
func (a *IOSAdapter) forgetIdentitiesExcept(present map[string]bool) {
	a.listMu.Lock()
	defer a.listMu.Unlock()
	for udid := range a.identities {
		if !present[udid] {
			delete(a.identities, udid)
		}
	}
}

// runDevicectlList runs `devicectl list devices` once and returns its
// JSON document, written to stdout so no temp directory is created
// (🎯T169: temp-directory create/remove stalled under disk pressure).
func (a *IOSAdapter) runDevicectlList(ctx context.Context) ([]byte, error) {
	if a.devicectlList != nil {
		return a.devicectlList(ctx)
	}
	stdout, _, err := runDevicectlContext(ctx, "list", "devices", "--quiet", "--json-output", "-")
	if err != nil {
		return nil, err
	}
	return stdout, nil
}

func hasXcrun() bool {
	_, err := exec.LookPath("xcrun")
	return err == nil
}

// parseDevicectlConnectedIOSDevices applies the wired+connected filter
// to the devicectl JSON document. Extracted from the shell-out wrapper
// so it can be unit-tested without invoking xcrun.
func parseDevicectlConnectedIOSDevices(data []byte) (map[string]bool, error) {
	var doc struct {
		Result struct {
			Devices []struct {
				HardwareProperties struct {
					UDID     string `json:"udid"`
					Platform string `json:"platform"`
				} `json:"hardwareProperties"`
				ConnectionProperties struct {
					TunnelState   string `json:"tunnelState"`
					TransportType string `json:"transportType"`
				} `json:"connectionProperties"`
			} `json:"devices"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(doc.Result.Devices))
	for _, d := range doc.Result.Devices {
		if d.HardwareProperties.Platform != "iOS" {
			continue
		}
		if d.ConnectionProperties.TunnelState != "connected" {
			continue
		}
		if d.ConnectionProperties.TransportType != "wired" {
			continue
		}
		out[d.HardwareProperties.UDID] = true
	}
	return out, nil
}

// parseDevicectlList parses the `xcrun devicectl list devices
// --json-output` document. devicectl emits a nested structure
// (result.devices[]); we flatten to []Info and pick the richest
// human-friendly fields available (marketingName over productType,
// device.name over the CoreDevice identifier).
func parseDevicectlList(data []byte) ([]Info, error) {
	var doc struct {
		Result struct {
			Devices []struct {
				Identifier         string `json:"identifier"`
				HardwareProperties struct {
					UDID          string `json:"udid"`
					MarketingName string `json:"marketingName"`
					ProductType   string `json:"productType"`
				} `json:"hardwareProperties"`
				DeviceProperties struct {
					Name            string `json:"name"`
					OSVersionNumber string `json:"osVersionNumber"`
				} `json:"deviceProperties"`
			} `json:"devices"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("devicectl list JSON: %w", err)
	}
	out := make([]Info, 0, len(doc.Result.Devices))
	for _, d := range doc.Result.Devices {
		udid := d.HardwareProperties.UDID
		if udid == "" {
			udid = d.Identifier // fall back to CoreDevice UUID
		}
		info := Info{
			UUID:     udid,
			Name:     d.DeviceProperties.Name,
			Platform: "ios",
		}
		if d.HardwareProperties.MarketingName != "" {
			info.Model = d.HardwareProperties.MarketingName
		} else {
			info.Model = d.HardwareProperties.ProductType
		}
		if d.DeviceProperties.OSVersionNumber != "" {
			info.OS = "iOS " + d.DeviceProperties.OSVersionNumber
		}
		out = append(out, info)
	}
	return out, nil
}

// classifyUSBMuxEntry decides whether a usbmux-visible iOS device
// should be included in List() output, and if so whether its tunnel
// is still pending the RSD handshake's settling (🎯T84).
//
// Rules:
//
//   - iOS ≤16 (no RSD): include iff lockdown enrichment succeeded
//     (that's the oracle for "reachable" on the legacy path). Never
//     marked pending — these devices have no tunnel.
//   - iOS-17+ or unknown-major: always include. Marked TunnelPending
//     when devicectl reports a `connected` set AND this UDID isn't
//     in it — the user can see the device exists while the tunnel
//     is settling rather than watching it silently disappear.
//   - When devicectl isn't queryable (no `connected` map), nothing
//     can be classified as pending — surface the device cleanly.
func classifyUSBMuxEntry(major int, lockdownOK bool, udid string, connected map[string]bool) (include, pending bool) {
	if major != 0 && major < 17 {
		return lockdownOK, false
	}
	if connected == nil {
		return true, false
	}
	return true, !connected[udid]
}

// mergeIOSDevices overlays devicectl-sourced entries onto a base list,
// keyed by hardware UDID. devicectl's marketingName and name typically beat
// the bridge's ProductType/Name for human-readability, so they win on conflict.
func mergeIOSDevices(base, overlay []Info) []Info {
	byUDID := make(map[string]int, len(base))
	for i, b := range base {
		byUDID[b.UUID] = i
	}
	for _, o := range overlay {
		if idx, ok := byUDID[o.UUID]; ok {
			if o.Name != "" {
				base[idx].Name = o.Name
			}
			if o.Model != "" {
				base[idx].Model = o.Model
			}
			if o.OS != "" {
				base[idx].OS = o.OS
			}
			continue
		}
		base = append(base, o)
		byUDID[o.UUID] = len(base) - 1
	}
	return base
}

// State reports iOS device state via the bridge for battery/charging data.
// Thermal state and foreground app detection are surfaced as notes.
// Results are cached per-device for stateTTL to avoid hammering the device.
func (a *IOSAdapter) State(id string) (State, error) {
	if id == "" {
		return State{}, errors.New("device identifier is empty")
	}

	a.mu.Lock()
	if c, ok := a.cache[id]; ok && time.Since(c.at) < stateTTL {
		s := c.state
		a.mu.Unlock()
		a.fillAutomation(id, &s)
		a.fillLock(id, &s)
		return s, nil
	}
	a.mu.Unlock()

	dev, err := a.goios.Session(id)
	if err != nil {
		return State{}, fmt.Errorf("state: %w", err)
	}

	var state State

	// Battery info comes from lockdown's com.apple.mobile.battery domain
	// — go-ios's GetBatteryDiagnostics wraps the per-key fetch and gives
	// us the capacity (already 0–100) and charging flag in one helper.
	batt, err := goios_ios.GetBatteryDiagnostics(dev)
	if err != nil {
		state.Notes = append(state.Notes, fmt.Sprintf("battery data unavailable: %v", err))
	} else if batt.HasBattery {
		level := int(batt.BatteryCurrentCapacity)
		state.BatteryLevel = &level
		charging := batt.BatteryIsCharging
		state.Charging = &charging
		extra := map[string]any{
			"BatteryCurrentCapacity": batt.BatteryCurrentCapacity,
			"BatteryIsCharging":      batt.BatteryIsCharging,
			"ExternalChargeCapable":  batt.ExternalChargeCapable,
			"ExternalConnected":      batt.ExternalConnected,
			"FullyCharged":           batt.FullyCharged,
			"GasGaugeCapability":     batt.GasGaugeCapability,
			"HasBattery":             batt.HasBattery,
		}
		if diag, derr := diagnostics.New(dev); derr != nil {
			state.Notes = append(state.Notes, fmt.Sprintf("battery ioregistry unavailable: %v", derr))
		} else {
			ioreg, ierr := diag.Battery()
			_ = diag.Close()
			if ierr != nil {
				state.Notes = append(state.Notes, fmt.Sprintf("battery ioregistry unavailable: %v", ierr))
			} else {
				extra["InstantAmperage"] = ioreg.InstantAmperage
				extra["Temperature"] = ioreg.Temperature
				extra["Voltage"] = ioreg.Voltage
				extra["IsCharging"] = ioreg.IsCharging
				extra["CurrentCapacity"] = ioreg.CurrentCapacity
				extra["DesignCapacity"] = ioreg.DesignCapacity
				extra["NominalChargeCapacity"] = ioreg.NominalChargeCapacity
				extra["AbsoluteCapacity"] = ioreg.AbsoluteCapacity
				extra["AppleRawCurrentCapacity"] = ioreg.AppleRawCurrentCapacity
				extra["AppleRawMaxCapacity"] = ioreg.AppleRawMaxCapacity
				extra["CycleCount"] = ioreg.CycleCount
				extra["AtCriticalLevel"] = ioreg.AtCriticalLevel
				extra["AtWarnLevel"] = ioreg.AtWarnLevel
			}
		}
		state.Battery = extra
		state.Power = iosPower(batt.ExternalConnected, batt.BatteryIsCharging, batt.FullyCharged, extra)
	}

	state.Notes = append(state.Notes,
		"thermal state unavailable on iOS 17.4+ (MobileGestalt deprecated)",
		"foreground app detection unavailable via state today",
	)

	// Battery is cached. The automation phase is not: a restart can
	// change it inside stateTTL, so overlay it on the way out.
	a.fillAutomation(id, &state)
	a.fillLock(id, &state)
	cached := state
	cached.AutomationSession = ""
	cached.AutomationError = ""
	a.mu.Lock()
	a.cache[id] = cachedState{state: cached, at: time.Now()}
	a.mu.Unlock()

	return state, nil
}

// Launch tools can echo the whole environment on failure. Treat all
// environment values as private, including keys we have never seen.
func launchDiagnostics(args []string, output string) ([]string, string) {
	for _, arg := range args {
		if arg == "--environment-variables" || arg == "--es" || strings.Contains(arg, "SPYDER_APP_CHANNEL_TOKEN") {
			return []string{"[launch arguments redacted]"}, "[launch output redacted]"
		}
	}
	return args, output
}

// runCaptureCtx runs a command with ctx and returns stdout, stderr, and
// the run error. Unlike exec.Cmd.Output/CombinedOutput, this keeps stdout
// and stderr separate so callers can parse JSON from stdout while still
// inspecting human-readable diagnostics from stderr (some CLIs log errors
// to stderr while exiting 0).
// Per-devicectl callers wrap with context.WithTimeout(devicectlTimeout) so a wedged
// device (e.g. one where Xcode's DDI personalization is in flight)
// can't park a caller forever.
func runCaptureCtx(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error) {
	started := time.Now()
	var outBuf, errBuf bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()

	elapsedMs := time.Since(started).Milliseconds()
	safeArgs, safeErr := launchDiagnostics(args, errBuf.String())
	if err != nil {
		slog.Error("exec failed",
			"cmd", name, "args", safeArgs,
			"duration_ms", elapsedMs,
			"error", err.Error(),
			"stderr_tail", truncate(safeErr, 200))
	} else {
		slog.Debug("exec ok",
			"cmd", name, "args", safeArgs,
			"duration_ms", elapsedMs,
			"stdout_bytes", outBuf.Len(),
			"stderr_bytes", errBuf.Len())
	}
	return outBuf.Bytes(), []byte(safeErr), err
}

// runDevicectl invokes a devicectl subcommand with the standard
// devicectlTimeout cap, automatically prepending devicectl's own
// `--timeout <s>` flag so the binary aborts cleanly before our
// CommandContext deadline fires. Always use this for
// `xcrun devicectl ...` calls — never `runCapture` directly.
func runDevicectl(args ...string) (stdout, stderr []byte, err error) {
	return runDevicectlContext(context.Background(), args...)
}

func runDevicectlContext(parent context.Context, args ...string) (stdout, stderr []byte, err error) {
	return runDevicectlFor(parent, devicectlTimeoutSeconds, args...)
}

// runDevicectlFor is runDevicectlContext with the caller's own bound, for
// a command (an install) that legitimately outlasts a listing.
func runDevicectlFor(parent context.Context, seconds int, args ...string) (stdout, stderr []byte, err error) {
	ctx, cancel := context.WithTimeout(parent, time.Duration(seconds+2)*time.Second)
	defer cancel()
	// The census (list devices) asks the host, not a device.
	if i := slices.Index(args, "--device"); i >= 0 && i+1 < len(args) {
		noteContact(parent, args[i+1], "devicectl", strings.Join(args[:i], " "))
	}
	full := append([]string{"devicectl", "--timeout",
		fmt.Sprintf("%d", seconds)}, args...)
	return runCaptureCtx(ctx, "xcrun", full...)
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Screenshot captures a PNG via go-ios's instruments.ScreenshotService
// (DTX). One round-trip to dtservicehub; raw PNG bytes returned.
func (a *IOSAdapter) Screenshot(id string) ([]byte, error) {
	if id == "" {
		return nil, errors.New("device identifier is empty")
	}
	svc, release, err := a.ssPool.Acquire(id)
	if err != nil {
		a.goios.Invalidate(id)
		return nil, fmt.Errorf("screenshot on %s: %w", id, err)
	}
	defer release()
	data, err := svc.TakeScreenshot()
	if err != nil {
		a.ssPool.Invalidate(id)
		return nil, fmt.Errorf("screenshot on %s: %w", id, err)
	}
	return data, nil
}

// ListApps returns installed user apps via go-ios's installation_proxy.
// Sorted by bundle id for stable output.
func (a *IOSAdapter) ListApps(id string) ([]AppInfo, error) {
	return a.ListAppsContext(context.Background(), id)
}

func (a *IOSAdapter) ListAppsContext(ctx context.Context, id string) ([]AppInfo, error) {
	if id == "" {
		return nil, errors.New("device identifier is empty")
	}
	lease, err := a.ipPool.OpenLease(ctx, ctx, id)
	if err != nil {
		if ctx.Err() == nil {
			a.goios.InvalidateSession(id)
		}
		return nil, fmt.Errorf("installation_proxy on %s: %w", id, err)
	}
	defer lease.Release()
	raw, err := lease.Conn.BrowseUserApps()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if ctx.Err() == nil {
			lease.Invalidate()
		}
		return nil, fmt.Errorf("list_apps on %s: %w", id, err)
	}
	apps := make([]AppInfo, 0, len(raw))
	for _, app := range raw {
		apps = append(apps, AppInfo{
			BundleID:   app.CFBundleIdentifier(),
			Name:       app.CFBundleName(),
			Executable: app.CFBundleExecutable(),
			Version:    app.CFBundleShortVersionString(),
		})
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].BundleID < apps[j].BundleID })
	return apps, nil
}

// ResolveExecutable maps an iOS bundle id to its CFBundleExecutable —
// the string the device's syslog stream uses to identify the app in
// the `process` column. Returns ("", false, nil) when the bundle isn't
// installed.
func (a *IOSAdapter) ResolveExecutable(id, bundleID string) (string, bool, error) {
	if id == "" || bundleID == "" {
		return "", false, errors.New("device id and bundle_id are required")
	}
	conn, release, err := a.ipPool.Acquire(id)
	if err != nil {
		a.goios.Invalidate(id)
		return "", false, fmt.Errorf("installation_proxy on %s: %w", id, err)
	}
	defer release()
	apps, err := conn.BrowseAllApps()
	if err != nil {
		a.ipPool.Invalidate(id)
		return "", false, fmt.Errorf("browse apps on %s: %w", id, err)
	}
	for _, app := range apps {
		if app.CFBundleIdentifier() == bundleID {
			return app.CFBundleExecutable(), true, nil
		}
	}
	return "", false, nil
}

// LaunchApp foregrounds an arbitrary app. Path selection is automatic
// per device by iOS major version: iOS-17+ devices go through go-ios's
// appservice (com.apple.coredevice.feature.launchapplication, the
// CoreDevice/RemoteXPC path that requires `ios tunnel start`); iOS ≤16
// devices go through go-ios's instruments.ProcessControl (DTX-over-
// lockdown, no tunnel required). The pid the launch returns is
// currently discarded — callers that need it call AppPID after.
//
// When STREAM_ADDR / SERVER_NAME are present in env, they are also
// written into the app's Documents directory via house_arrest/AFC so
// sandboxed UI apps that never see argv/env (common on physical
// devices) can still skip the QR path.
func (a *IOSAdapter) LaunchApp(id, bundleID string, env map[string]string) error {
	return a.LaunchAppContext(manualRequest(), id, bundleID, env)
}

// LaunchAppContext is LaunchApp that ends with ctx.
func (a *IOSAdapter) LaunchAppContext(ctx context.Context, id, bundleID string, env map[string]string) error {
	return Mutate(ctx, id, "launch", nil, func(ctx context.Context) (Staged, error) { return a.StageLaunch(ctx, id, bundleID, env) })
}

// DDI recovery may mount an image. No unattended service open
// (including a PID read) can request that side effect.
func (a *IOSAdapter) appserviceLease(open, ctx context.Context, id string) (*goios.ServiceLease[*appservice.Connection], error) {
	lease, err := a.asPool.OpenLease(open, ctx, id)
	if err != nil && !Unattended(ctx) && open.Err() == nil && ctx.Err() == nil && a.ddi != nil && isDDIUnavailable(err) && a.ddi.heal(id) {
		return a.asPool.OpenLease(open, ctx, id)
	}
	return lease, err
}

// StageLaunch is a launch's preparation, for Mutate, under ctx and
// within iosServiceOpen: the app's stream config written to its
// container, the device session, and the launch service's connection.
// The launch is the commit; the cleanup releases the connection.
func (a *IOSAdapter) StageLaunch(ctx context.Context, id, bundleID string, env map[string]string) (Staged, error) {
	if id == "" || bundleID == "" {
		return Staged{}, errors.New("device id and bundle_id are required")
	}
	if err := CheckStage(ctx, "launch preparation"); err != nil {
		return Staged{}, err
	}
	if a != nil {
		a.controlLaunches.Add(1)
	}
	if networkRoute(ctx, id) {
		return coreChange(id, "launch", bundleID, env), nil
	}
	octx, cancel := context.WithTimeout(ctx, iosServiceOpen)
	defer cancel()
	if err := a.writeAppStreamConfig(octx, id, bundleID, env); err != nil {
		if octx.Err() != nil || Unattended(ctx) {
			return Staged{}, fmt.Errorf("launch %s on %s: writing its stream config: %w", bundleID, id, err)
		}
		// Non-fatal: argv/env may still work (simulator, some OS versions).
		slog.Warn("launch stream config write failed", "device", id, "bundle", bundleID, "err", err)
	}
	dev, major, err := a.goios.SessionWithVersionContext(octx, id)
	if err != nil {
		return Staged{}, fmt.Errorf("launch %s on %s: %w", bundleID, id, err)
	}
	args := launchArgsFromEnv(env)
	var envArg map[string]any
	if len(env) > 0 {
		envArg = make(map[string]any, len(env))
		for k, v := range env {
			envArg[k] = v
		}
	}
	notInstalled := func(err error) bool {
		msg := err.Error()
		return strings.Contains(msg, "BundleIdentifier") || strings.Contains(strings.ToLower(msg), "not installed")
	}
	if major != 0 && major < 17 {
		// The iOS ≤16 path: DTX over lockdown (instruments).
		pc, err := goios.OpenProvider(octx, a.goios, id, func() (*instruments.ProcessControl, error) {
			return instruments.NewProcessControl(dev)
		}, func(p *instruments.ProcessControl) { p.Close() })
		if err != nil {
			if octx.Err() == nil {
				a.goios.InvalidateSession(id)
			}
			return Staged{}, wrapMissingDDI(fmt.Errorf("launch %s on %s: instruments.ProcessControl: %w", bundleID, id, err))
		}
		closePC := sync.OnceFunc(func() { pc.Close() })
		return Staged{
			cleanup: closePC,
			commit: func(ctx context.Context) error {
				stop := context.AfterFunc(ctx, closePC)
				defer stop()
				c := command{ctx, id, "launch", "launch"}
				p, err := c.authorize()
				if err != nil {
					return err
				}
				if err := c.launchDTX(p, pc, bundleID, args, envArg); err != nil {
					if notInstalled(err) {
						return fmt.Errorf("app not installed: %s", bundleID)
					}
					return wrapMissingDDI(fmt.Errorf("launch %s on %s: %w", bundleID, id, err))
				}
				return nil
			},
		}, nil
	}

	// The open deadline ends on return from preparation. The lease must
	// instead live until the action is cancelled or cleanup releases it.
	leaseCtx, endLease := context.WithCancel(ctx)
	l, err := a.appserviceLease(octx, leaseCtx, id)
	if err != nil {
		endLease()
		return Staged{}, fmt.Errorf("appservice on %s: %w", id, err)
	}
	return Staged{
		cleanup: func() { l.Release(); endLease() },
		commit: func(ctx context.Context) error {
			var pid int
			var err error
			if Unattended(ctx) {
				pid, err = launchAppserviceContext(ctx, id, l.Conn, bundleID, args, envArg, appserviceLaunchRetryDelays)
			} else {
				pid, err = launchViaAppservice(ctx, id, l.Conn, bundleID, args, envArg)
			}
			if err == nil {
				ReportLaunchedPID(ctx, pid)
				return nil
			}
			if notInstalled(err) {
				return fmt.Errorf("app not installed: %s", bundleID)
			}
			var cde *appservice.CoreDeviceError
			if !errors.As(err, &cde) {
				l.Invalidate()
			}
			return fmt.Errorf("launch %s on %s: %w", bundleID, id, err)
		},
	}, nil
}

func (c *command) launchDTX(p *permit, pc *instruments.ProcessControl, bundle string, args []any, env map[string]any) error {
	if err := c.consume(p); err != nil {
		return err
	}
	pid, err := pc.LaunchAppWithArgs(bundle, args, env, nil)
	if err == nil {
		ReportLaunchedPID(c.ctx, int(pid))
	}
	return err
}

// launchArgsFromEnv maps known address keys into process argv. Sandboxed
// UI apps often do not see getenv() for host-injected env; argv alone is
// also unreliable on some CoreDevice paths, so LaunchApp also writes
// Documents/stream_addr via house_arrest (see writeAppStreamConfig).
// STREAM_ADDR → -stream_addr <host:port>; SERVER_NAME → -server_name <name>.
func launchArgsFromEnv(env map[string]string) []interface{} {
	if len(env) == 0 {
		return nil
	}
	var args []interface{}
	if v := env["STREAM_ADDR"]; v != "" {
		args = append(args, "-stream_addr", v)
	} else if v := env["stream_addr"]; v != "" {
		args = append(args, "-stream_addr", v)
	}
	if v := env["SERVER_NAME"]; v != "" {
		args = append(args, "-server_name", v)
	} else if v := env["server_name"]; v != "" {
		args = append(args, "-server_name", v)
	}
	return args
}

// writeAppStreamConfig drops STREAM_ADDR / SERVER_NAME into the app
// container's Documents directory so the player can read them on launch
// without relying on CoreDevice argv/env injection.
//
// Files (plain text, trailing newline stripped by the reader):
//
//	Documents/stream_addr  → host:port
//	Documents/server_name  → server name (optional)
func (a *IOSAdapter) writeAppStreamConfig(ctx context.Context, id, bundleID string, env map[string]string) error {
	if err := CheckStage(ctx, "app stream config write"); err != nil {
		return err
	}
	if len(env) == 0 {
		return nil
	}
	addr := env["STREAM_ADDR"]
	if addr == "" {
		addr = env["stream_addr"]
	}
	name := env["SERVER_NAME"]
	if name == "" {
		name = env["server_name"]
	}
	spyderEnv := spyderEnvFile(env)
	if addr == "" && name == "" && spyderEnv == "" {
		return nil
	}
	dev, err := a.goios.SessionContext(ctx, id)
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	client, err := goios.OpenProvider(ctx, a.goios, id, func() (*afc.Client, error) { return house_arrest.New(dev, bundleID) }, func(c *afc.Client) { _ = c.Close() })
	if err != nil {
		return fmt.Errorf("house_arrest: %w", err)
	}
	closeClient := sync.OnceFunc(func() { _ = client.Close() })
	defer closeClient()
	stop := context.AfterFunc(ctx, closeClient)
	defer stop()

	if _, err := client.Stat("Documents"); err != nil {
		c := command{ctx, id, "launch", "create Documents"}
		p, err := c.authorize()
		if err != nil {
			return err
		}
		if err := c.mkdir(p, client); err != nil {
			return err
		}
	}
	for _, file := range []struct{ path, data string }{
		{"Documents/stream_addr", addr}, {"Documents/server_name", name}, {"Documents/spyder_env", spyderEnv},
	} {
		if file.data == "" {
			continue
		}
		data := []byte(strings.TrimSuffix(file.data, "\n") + "\n")
		if err := writeConfigFile(ctx, id, client, file.path, data); err != nil {
			return fmt.Errorf("write %s: %w", file.path, err)
		}
	}
	return nil
}

func (c *command) mkdir(p *permit, client *afc.Client) error {
	if err := c.consume(p); err != nil {
		return err
	}
	return client.MkDir("Documents")
}

// AFC's WriteToFile combines Stat, a destructive open and a write.
// Ask separately at the two destructive boundaries.
func writeConfigFile(ctx context.Context, id string, client *afc.Client, path string, data []byte) error {
	open := command{ctx, id, "launch", "open " + path}
	p, err := open.authorize()
	if err != nil {
		return err
	}
	f, err := open.openConfig(p, client, path)
	if err != nil {
		return err
	}
	defer f.Close()
	write := command{ctx, id, "launch", "write " + path}
	p, err = write.authorize()
	if err != nil {
		return err
	}
	return write.writeConfig(p, f, data)
}
func (c *command) openConfig(p *permit, client *afc.Client, path string) (*afc.File, error) {
	if err := c.consume(p); err != nil {
		return nil, err
	}
	return client.Open(path, afc.WRITE_ONLY_CREATE_TRUNC)
}
func (c *command) writeConfig(p *permit, f *afc.File, data []byte) error {
	if err := c.consume(p); err != nil {
		return err
	}
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

// spyderEnvFile renders only public player settings (launch_player touch_probe /
// parity_seq) as the KEY=VALUE lines the player reads from
// Documents/spyder_env on start and then removes; "" when there are none.
// An entry that would break the line format is left out.
func spyderEnvFile(env map[string]string) string {
	var lines []string
	for k, v := range env {
		if (k == "SPYDER_TOUCH_PROBE" || k == "SPYDER_PARITY_SEQ") &&
			!strings.ContainsAny(k+v, "\r\n") {
			lines = append(lines, k+"="+v)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n") + "\n"
}

// appserviceTerminateExisting is the last argument of go-ios
// appservice.Connection.LaunchApp. That parameter is terminateExisting
// (CoreDevice --terminate-existing), not --activate. 🎯T105's spike
// misread it as an activate/foreground flag. Keep false: LaunchApp
// must not kill a running instance; callers that need a clean relaunch
// (deploy_app) already TerminateApp first. go-ios does not expose
// CoreDevice's --activate; its launch payload hard-codes
// user.active=true (the active *user*, matching --user, not foreground).
// iOS State() currently reports "foreground app detection unavailable",
// so a hermetic check cannot observe foregrounding on a physical device.
const appserviceTerminateExisting = false

// appserviceLaunchConn is the LaunchApp subset of appservice.Connection.
type appserviceLaunchConn interface {
	LaunchApp(bundleID string, args []interface{}, env map[string]interface{}, options map[string]interface{}, terminateExisting bool) (int, error)
}

func launchViaAppservice(ctx context.Context, id string, conn appserviceLaunchConn, bundleID string, args []interface{}, env map[string]interface{}) (int, error) {
	return launchViaAppserviceRetry(ctx, id, conn, bundleID, args, env, appserviceLaunchRetryDelays, func(d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	})
}

// appserviceLaunchRetryDelays bounds the retries of a launch that CoreDevice
// rejects as transient (🎯T176). Launching straight after a CoreDevice
// terminate returns CoreDeviceError 10004 ("The process identifier of the
// launched application could not be determined. It may have already
// terminated.") while the previous instance is still tearing down; a
// relaunch a few hundred ms later succeeds. Total budget ≈ 2.9s.
var appserviceLaunchRetryDelays = []time.Duration{
	150 * time.Millisecond,
	300 * time.Millisecond,
	450 * time.Millisecond,
	800 * time.Millisecond,
	1200 * time.Millisecond,
}

// isTransientAppserviceLaunchError reports whether err is CoreDevice's
// "pid could not be determined" launch rejection, which clears once the
// previous instance has fully exited.
func isTransientAppserviceLaunchError(err error) bool {
	var cde *appservice.CoreDeviceError
	if !errors.As(err, &cde) {
		return false
	}
	return cde.Domain == "com.apple.dt.CoreDeviceError" && cde.Code == 10004
}

func launchViaAppserviceRetry(ctx context.Context, id string, conn appserviceLaunchConn, bundleID string, args []interface{}, env map[string]interface{}, delays []time.Duration, sleep func(time.Duration)) (int, error) {
	if Unattended(ctx) {
		return 0, ErrOutsideStage
	}
	attempt := func() (int, error) {
		c := command{ctx, id, "launch", "launch"}
		p, err := c.authorize()
		if err != nil {
			return 0, err
		}
		return c.launch(p, conn, bundleID, args, env)
	}
	pid, err := attempt()
	for i := 0; err != nil && isTransientAppserviceLaunchError(err) && i < len(delays); i++ {
		slog.Info("iOS launch rejected as transient; retrying", "bundle_id", bundleID, "attempt", i+2, "delay", delays[i], "error", err)
		sleep(delays[i])
		pid, err = attempt()
	}
	return pid, err
}

// Every retry is a new submission. Backoff holds no authority.
func launchAppserviceContext(ctx context.Context, id string, conn appserviceLaunchConn, bundle string, args []any, env map[string]any, delays []time.Duration) (int, error) {
	for attempt := 0; ; attempt++ {
		c := command{ctx, id, "launch", "launch"}
		p, err := c.authorize()
		if err != nil {
			return 0, err
		}
		pid, err := c.launch(p, conn, bundle, args, env)
		if !isTransientAppserviceLaunchError(err) || attempt >= len(delays) {
			return pid, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(delays[attempt]):
		}
	}
}
func (c *command) launch(p *permit, conn appserviceLaunchConn, bundle string, args []any, env map[string]any) (int, error) {
	if err := c.consume(p); err != nil {
		return 0, err
	}
	return conn.LaunchApp(bundle, args, env, nil, appserviceTerminateExisting)
}

// wrapMissingDDI adds a helpful hint to errors that look like the
// device's Developer Disk Image isn't mounted. The bundled `ios image
// auto <udid>` (or opening the device once in Xcode) installs it.
func wrapMissingDDI(err error) error {
	if err == nil {
		return nil
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "developer disk") || strings.Contains(s, "image not mounted") || strings.Contains(s, "could not start service") {
		return fmt.Errorf("%w\n\nHint: this is the iOS ≤16 lockdown path which requires the Developer Disk Image to be mounted. Mount it by opening the device once in Xcode → Devices and Simulators, or run `ios image auto <udid>` (the bundled binary is in $(brew --prefix)/opt/spyder/libexec/spyder/ios).", err)
	}
	return err
}

// TerminateApp stops an app by bundle id. iOS doesn't expose a
// "kill by bundle id" RPC directly — go-ios kills by pid — so we
// resolve the pid first. Path selection mirrors LaunchApp: iOS-17+
// uses appservice.KillProcess; iOS ≤16 uses
// instruments.ProcessControl.KillProcess.
func (a *IOSAdapter) TerminateApp(id, bundleID string) error {
	return a.TerminateAppContext(manualRequest(), id, bundleID)
}

func (a *IOSAdapter) TerminateAppContext(ctx context.Context, id, bundleID string) (resultErr error) {
	operationEnded := goios.LifecyclePhase(ctx, "terminate.operation", "device_id", id)
	defer func() { operationEnded(resultErr) }()
	if id == "" || bundleID == "" {
		return errors.New("device id and bundle_id are required")
	}
	if a != nil {
		a.controlTerminates.Add(1)
	}
	pid, err := a.AppPIDContext(ctx, id, bundleID)
	if err != nil {
		// "app not running" is the no-op success: nothing to terminate.
		if strings.HasPrefix(err.Error(), "app not running") && !PIDUnknown(err, 0) {
			return nil
		}
		return err
	}
	if a.pidProbe != nil && a.pidProbe.Kill != nil {
		if err := checkAdapterCommand(ctx, id, "terminate"); err != nil {
			return err
		}
		if err := a.pidProbe.Kill(id, bundleID, pid); err != nil {
			return err
		}
		var force func() error
		if a.pidProbe.ForceKill != nil {
			force = func() error {
				if err := checkAdapterCommand(ctx, id, "terminate"); err != nil {
					return err
				}
				return a.pidProbe.ForceKill(id, bundleID, pid)
			}
		}
		return a.confirmExit(ctx, id, bundleID, pid, force)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var major int
	var sErr error
	if a.pidProbe != nil && a.pidProbe.MajorVersion != nil {
		major, sErr = a.pidProbe.MajorVersion(id)
	} else {
		_, major, sErr = a.goios.SessionWithVersionContext(ctx, id)
	}
	if sErr != nil {
		return fmt.Errorf("terminate %s on %s: %w", bundleID, id, sErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if major != 0 && major < 17 {
		dev, _, err := a.goios.SessionWithVersionContext(ctx, id)
		if err != nil {
			return fmt.Errorf("terminate %s on %s: %w", bundleID, id, err)
		}
		pc, err := goios.OpenProvider(ctx, a.goios, id, func() (*instruments.ProcessControl, error) { return instruments.NewProcessControl(dev) }, func(pc *instruments.ProcessControl) { pc.Close() })
		if err != nil {
			if ctx.Err() == nil {
				a.goios.InvalidateSession(id)
			}
			return wrapMissingDDI(fmt.Errorf("terminate %s on %s: instruments.ProcessControl: %w", bundleID, id, err))
		}
		closePC := sync.OnceFunc(func() { pc.Close() })
		defer closePC()
		stop := context.AfterFunc(ctx, closePC)
		defer stop()
		c := command{ctx, id, "terminate", "instruments terminate"}
		p, err := c.authorize()
		if err != nil {
			return err
		}
		if err := c.killDTX(p, pc, pid); err != nil {
			return fmt.Errorf("terminate %s (pid %d) on %s: %w", bundleID, pid, id, err)
		}
		return a.confirmExit(ctx, id, bundleID, pid, nil)
	}
	// Prefer CoreDevice's graceful termination for normal application teardown
	// and resource cleanup when Xcode is available. Keep go-ios SIGKILL as
	// the transport-independent fallback. Later iOS prewarm/relaunch requests
	// are a separate OS/actor question, not prevented by this preference.
	if _, lookErr := exec.LookPath("xcrun"); lookErr == nil {
		ended := goios.LifecyclePhase(ctx, "terminate.coredevice", "device_id", id)
		c := command{ctx, id, "terminate", "devicectl terminate"}
		p, err := c.authorize()
		if err != nil {
			ended(err)
			return err
		}
		_, stderr, termErr := c.terminate(p, pid)
		ended(termErr)
		if termErr == nil {
			// devicectl reports that the signal was sent, not that the
			// app exited: an app that ignores SIGTERM (SDL) keeps its
			// pid and only loses its window.
			return a.confirmExit(ctx, id, bundleID, pid, func() error {
				p, err := c.authorize()
				if err != nil {
					return err
				}
				_, stderr, err := c.forceTerminate(p, pid)
				if err != nil {
					return fmt.Errorf("%w: %s", err, truncate(string(stderr), 200))
				}
				return nil
			})
		}
		// The signal may have reached the app. Whatever stops the
		// fallback, an unattended stop is not tried again.
		if Unattended(ctx) {
			defer func() {
				if resultErr != nil && !errors.Is(resultErr, ErrStillRunning) {
					resultErr = fmt.Errorf("%w: terminate %s (pid %d) on %s: devicectl failed (%v), then: %w", ErrStillRunning, bundleID, pid, id, termErr, resultErr)
				}
			}()
		}
		current, pidErr := a.AppPIDContext(ctx, id, bundleID)
		exited, pidErr := iosExited(current, pidErr, pid)
		if pidErr != nil {
			return pidErr
		}
		if exited && current == 0 {
			return nil
		}
		if current != 0 && current != pid {
			return fmt.Errorf("refusing fallback termination: %s changed PID", bundleID)
		}
		slog.Warn("iOS graceful termination failed; falling back to go-ios SIGKILL",
			"device", id, "bundle_id", bundleID, "pid", pid,
			"error", termErr, "stderr", truncate(string(stderr), 200))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Authorized before the appservice lease is taken: an unattended
	// guard reads the process list over that same connection.
	c := command{ctx, id, "terminate", "appservice terminate"}
	p, err := c.authorize()
	if err != nil {
		return err
	}
	// The lease is given back before the exit is confirmed, which needs it.
	kill := func() error {
		// The permit answers for the device as it was when it was
		// granted. An unattended kill that has to queue for the
		// connection is not sent on that stale answer.
		open := ctx
		if Unattended(ctx) {
			var cancel context.CancelFunc
			open, cancel = context.WithTimeout(ctx, unattendedKillWait)
			defer cancel()
		}
		lease, err := a.appserviceLease(open, ctx, id)
		if err != nil {
			if open.Err() == nil {
				a.goios.InvalidateSession(id)
			}
			return fmt.Errorf("appservice on %s: %w", id, err)
		}
		defer lease.Release()
		ended := goios.LifecyclePhase(ctx, "terminate.kill_process", "device_id", id)
		err = c.kill(p, lease.Conn, pid)
		ended(err)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lease.Invalidate()
			return fmt.Errorf("terminate %s (pid %d) on %s: %w", bundleID, pid, id, err)
		}
		return nil
	}
	if err := kill(); err != nil {
		return err
	}
	return a.confirmExit(ctx, id, bundleID, pid, nil)
}

// confirmExit is the only way an iOS terminate succeeds: the process it
// signalled is no longer the app's. force, when the first signal could
// be ignored, is tried once. A process still there is ErrStillRunning.
func (a *IOSAdapter) confirmExit(ctx context.Context, id, bundleID string, pid int, force func() error) error {
	graceful, forced := iosExitWait, iosForcedExitWait
	if a.pidProbe != nil && a.pidProbe.ExitWait > 0 {
		graceful, forced = a.pidProbe.ExitWait, a.pidProbe.ExitWait
	}
	stillThere := func(wait time.Duration) (bool, error) {
		gone, err := awaitExit(ctx, wait, func() (bool, error) {
			current, err := a.AppPIDContext(ctx, id, bundleID)
			return iosExited(current, err, pid)
		})
		if err != nil {
			return false, fmt.Errorf("%w: terminate %s (pid %d) on %s was sent, but its exit could not be confirmed: %w", ErrStillRunning, bundleID, pid, id, err)
		}
		return !gone, nil
	}
	alive, err := stillThere(graceful)
	if err != nil {
		return err
	}
	signal := "terminate"
	if alive && force != nil {
		slog.Warn("iOS app ignored terminate; sending SIGKILL", "device", id, "bundle_id", bundleID, "pid", pid)
		signal = "kill"
		if err := force(); err != nil {
			return fmt.Errorf("%w: %s (pid %d) on %s ignored terminate and could not be killed: %w", ErrStillRunning, bundleID, pid, id, err)
		}
		if alive, err = stillThere(forced); err != nil {
			return err
		}
	}
	if alive {
		return fmt.Errorf("%w: %s (pid %d) on %s did not exit", ErrStillRunning, bundleID, pid, id)
	}
	slog.Info("iOS app exited", "device", id, "bundle_id", bundleID, "pid", pid, "signal", signal)
	return nil
}

func (c *command) forceTerminate(p *permit, pid int) ([]byte, []byte, error) {
	if err := c.consume(p); err != nil {
		return nil, nil, err
	}
	return runDevicectlContext(c.ctx, "device", "process", "terminate", "--device", c.id, "--pid", fmt.Sprintf("%d", pid), "--kill")
}

func (c *command) killDTX(p *permit, pc *instruments.ProcessControl, pid int) error {
	if err := c.consume(p); err != nil {
		return err
	}
	return pc.KillProcess(uint64(pid))
}
func (c *command) kill(p *permit, conn *appservice.Connection, pid int) error {
	if err := c.consume(p); err != nil {
		return err
	}
	return conn.KillProcess(pid)
}
func (c *command) terminate(p *permit, pid int) ([]byte, []byte, error) {
	if err := c.consume(p); err != nil {
		return nil, nil, err
	}
	return runDevicectlContext(c.ctx, "device", "process", "terminate", "--device", c.id, "--pid", fmt.Sprintf("%d", pid))
}

// iosNotMatched is "app not running" from a process list holding
// entries that could not be identified, any of which may be the app.
type iosNotMatched struct {
	bundleID     string
	unidentified []int
	// empty is a list with nothing in it, which no running device has.
	empty bool
}

// Error marks an empty list, which no booted device has, as unconfirmed.
// A caller about to report a stop asks PIDUnknown.
func (e *iosNotMatched) Error() string {
	if e.empty {
		return "app not running: " + e.bundleID + " (unconfirmed: empty process list)"
	}
	return "app not running: " + e.bundleID
}

// iosExited reads an AppPID answer as "is process pid no longer the
// app's". A list that could not identify pid does not say it went.
func iosExited(current int, err error, pid int) (bool, error) {
	var unmatched *iosNotMatched
	switch {
	case err == nil:
		return current != pid, nil
	case errors.As(err, &unmatched) && unmatched.empty:
		return false, fmt.Errorf("cannot tell whether %s is running: empty process list", unmatched.bundleID)
	case errors.As(err, &unmatched):
		return !slices.Contains(unmatched.unidentified, pid), nil
	case strings.HasPrefix(err.Error(), "app not running"):
		return true, nil
	}
	return false, err
}

// PIDUnknown reports an AppPID error that does not say process pid of
// the app is gone: the probe failed, the list was empty, or pid is one of
// its unreadable entries. With pid 0 (the app by name) any unreadable
// entry might be the app.
func PIDUnknown(err error, pid int) bool {
	var unmatched *iosNotMatched
	switch {
	case errors.Is(err, errPIDUnread):
		return true
	case !errors.As(err, &unmatched):
		return false
	case unmatched.empty:
		return true
	case pid > 0:
		return slices.Contains(unmatched.unidentified, pid)
	}
	return len(unmatched.unidentified) > 0
}

// errPIDUnread is a process probe that failed, which says nothing about
// the app. Its cause may itself read "not running" (adb's own daemon).
var errPIDUnread = errors.New("cannot read the app's process")

// Only a complete, exact executable lookup can establish absence for
// unattended installs. Legacy name-only misses retain their public text
// but do not carry this evidence.
var errIOSAppStopped = errors.New("app not running")

// AppPID returns the pid of a running app by bundle id. Implemented
// in two RPCs: installation_proxy resolves the bundle id to its
// installed .app folder, and a process-list RPC scans live processes
// for the unique exact installed main executable. Legacy iOS<=16 retains
// its documented limited name/path compatibility below. The process-list path
// branches per iOS major version: appservice.ListProcesses on iOS-17+
// (RemoteXPC), instruments.NewDeviceInfoService.ProcessList on iOS ≤16
// (DTX-over-lockdown). Returns the "app not running" error sentinel
// that the deploy_app handler keys off when verify-pid runs
// immediately after a launch.
func (a *IOSAdapter) AppPID(id, bundleID string) (int, error) {
	return a.AppPIDContext(context.Background(), id, bundleID)
}

func (a *IOSAdapter) AppPIDContext(ctx context.Context, id, bundleID string) (int, error) {
	if id == "" || bundleID == "" {
		return 0, errors.New("device id and bundle_id are required")
	}
	if networkRoute(ctx, id) {
		apps, err := coreApps(ctx, id)
		if err != nil {
			return 0, err
		}
		app, ok := apps[bundleID]
		if !ok {
			return 0, ErrAppNotInstalled
		}
		procs, err := coreProcesses(ctx, id)
		if err != nil {
			return 0, err
		}
		return corePID(app, procs)
	}
	majorVersion := func(id string) (int, error) {
		_, major, err := a.goios.SessionWithVersionContext(ctx, id)
		return major, err
	}
	if a.pidProbe != nil {
		majorVersion = a.pidProbe.MajorVersion
	}
	versionEnded := goios.LifecyclePhase(ctx, "pid.version", "device_id", id)
	major, sErr := majorVersion(id)
	versionEnded(sErr)
	if sErr != nil {
		return 0, fmt.Errorf("AppPID for %s on %s: %w", bundleID, id, sErr)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	legacy := major != 0 && major < 17
	lookup := func(id, bundleID string) (string, error) {
		if legacy {
			return a.installedAppFolderContext(ctx, id, bundleID)
		}
		return a.installedAppExecutableContext(ctx, id, bundleID)
	}
	if a.pidProbe != nil {
		lookup = a.pidProbe.InstalledExecutable
		if legacy {
			lookup = a.pidProbe.InstalledFolder
		}
		if lookup == nil {
			return 0, errors.New("AppPID installed executable identity probe unavailable")
		}
	}
	installedEnded := goios.LifecyclePhase(ctx, "pid.installed_identity", "device_id", id)
	appPath, err := lookup(id, bundleID)
	installedEnded(err)
	if err != nil {
		if a.pidProbe == nil && ctx.Err() == nil {
			a.goios.InvalidateSession(id)
		}
		return 0, err
	}
	if appPath == "" {
		return 0, fmt.Errorf("app not installed: %s", bundleID)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	appBase := appPath // Legacy name-only compatibility is unchanged.
	needle := "/" + appBase + "/"
	if major != 0 && major < 17 {
		procs, err := retryIOSProcessListContext(ctx, func() ([]instruments.ProcessInfo, error) {
			dev, _, err := a.goios.SessionWithVersionContext(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("AppPID for %s on %s: %w", bundleID, id, err)
			}
			di, err := instruments.NewDeviceInfoService(dev)
			if err != nil {
				if ctx.Err() == nil {
					a.goios.InvalidateSession(id)
				}
				return nil, wrapMissingDDI(fmt.Errorf("AppPID for %s on %s: instruments.DeviceInfoService: %w", bundleID, id, err))
			}
			defer di.Close()
			return di.ProcessList()
		}, func() {
			if ctx.Err() == nil {
				a.goios.InvalidateSession(id)
			}
		})
		if err != nil {
			return 0, fmt.Errorf("list processes on %s: %w", id, err)
		}
		unmatched := &iosNotMatched{bundleID: bundleID, empty: len(procs) == 0}
		for _, p := range procs {
			if p.RealAppName == "" && p.Name == "" {
				unmatched.unidentified = append(unmatched.unidentified, int(p.Pid))
			}
			// ProcessInfo on the lockdown path doesn't always carry a
			// full executable path — match on .Name when Path is empty,
			// falling back to Path when present.
			if p.RealAppName != "" && strings.Contains(p.RealAppName, needle) {
				return int(p.Pid), nil
			}
			if p.Name != "" && (p.Name == appBase || strings.HasSuffix(p.Name, "/"+appBase)) {
				return int(p.Pid), nil
			}
		}
		return 0, unmatched
	}
	acquire := func(ctx context.Context, id string) (IOSProcessListConn, func(), func(), error) {
		lease, err := a.appserviceLease(ctx, ctx, id)
		if err != nil {
			a.goios.InvalidateSession(id)
			return nil, func() {}, func() {}, err
		}
		return lease.Conn, lease.Release, lease.Invalidate, nil
	}
	if a.pidProbe != nil {
		if a.pidProbe.AcquireContext != nil {
			acquire = a.pidProbe.AcquireContext
		} else {
			acquire = func(_ context.Context, id string) (IOSProcessListConn, func(), func(), error) {
				c, release, err := a.pidProbe.Acquire(id)
				return c, release, func() { a.pidProbe.Invalidate(id) }, err
			}
		}
	}
	invalidate := func() {}
	procs, err := retryIOSProcessListContext(ctx, func() ([]appservice.Process, error) {
		// 🎯T176: a pooled appservice connection can stop answering right
		// after a CoreDevice terminate. Bound each attempt so the lease's
		// cancel-close retires the wedged connection and the retry opens a
		// fresh one, instead of stalling until the tool's own deadline.
		attemptCtx, cancel := context.WithTimeout(ctx, iosProcessListAttemptTimeout)
		defer cancel()
		conn, release, retire, err := acquire(attemptCtx, id)
		if err != nil {
			if ctx.Err() == nil && attemptCtx.Err() != nil {
				return nil, fmt.Errorf("appservice on %s: %w", id, errIOSProcessListStalled)
			}
			return nil, fmt.Errorf("appservice on %s: %w", id, err)
		}
		invalidate = retire
		defer release()
		ended := goios.LifecyclePhase(attemptCtx, "pid.list_processes", "device_id", id)
		processes, err := conn.ListProcesses()
		if ctx.Err() == nil && attemptCtx.Err() != nil {
			err = fmt.Errorf("after %s: %w", iosProcessListAttemptTimeout, errIOSProcessListStalled)
		}
		ended(err)
		return processes, err
	}, func() { invalidate() })
	if err != nil {
		return 0, fmt.Errorf("list processes on %s: %w", id, err)
	}
	pid, absent, err := exactIOSAppPID(procs, appPath)
	if err != nil {
		return 0, fmt.Errorf("AppPID for %s on %s: %w", bundleID, id, err)
	}
	if pid == 0 {
		if major >= 17 && absent {
			return 0, fmt.Errorf("%w: %s", errIOSAppStopped, bundleID)
		}
		unmatched := &iosNotMatched{bundleID: bundleID, empty: len(procs) == 0}
		for _, p := range procs {
			if _, err := canonicalIOSExecutablePath(p.Path); err != nil {
				unmatched.unidentified = append(unmatched.unidentified, p.Pid)
			}
		}
		return 0, unmatched
	}
	return pid, nil
}

// retryIOSProcessList retries a transient DTX transport/decode failure once.
// read must acquire and RELEASE its connection before returning; invalidate
// then discards that connection so the second call opens a fresh channel.
// Do not retry semantic RPC errors or a successful empty process list.
func retryIOSProcessList[T any](read func() (T, error), invalidate func()) (T, error) {
	return retryIOSProcessListContext(context.Background(), read, invalidate)
}

func retryIOSProcessListContext[T any](ctx context.Context, read func() (T, error), invalidate func()) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	result, err := read()
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	if err == nil || !retryableIOSProcessListError(err) {
		return result, err
	}
	invalidate()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	result, err = read()
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	if err != nil && retryableIOSProcessListError(err) {
		invalidate()
	}
	return result, err
}

// iosProcessListAttemptTimeout bounds one appservice ListProcesses attempt,
// connection setup included. A healthy call takes well under a second.
var iosProcessListAttemptTimeout = 10 * time.Second

// errIOSProcessListStalled marks an attempt that hit
// iosProcessListAttemptTimeout while the caller's context was still live.
var errIOSProcessListStalled = errors.New("appservice process list stalled")

func retryableIOSProcessListError(err error) bool {
	if errors.Is(err, errIOSProcessListStalled) {
		return true
	}
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, marker := range []string{"decodemessage", "failed to decode wrapper", "broken pipe", "connection reset", "closed network connection", "unexpected eof", "transport is closing"} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// installedAppFolder returns the basename of the .app folder
// (e.g. "MultiMaze.app") for the given bundle id, queried via
// installation_proxy through the pooled connection. Returns "" when
// the bundle isn't installed.
func (a *IOSAdapter) installedAppFolder(id, bundleID string) (string, error) {
	return a.installedAppFolderContext(context.Background(), id, bundleID)
}

func (a *IOSAdapter) installedAppFolderContext(ctx context.Context, id, bundleID string) (string, error) {
	lease, err := a.ipPool.OpenLease(ctx, ctx, id)
	if err != nil {
		return "", fmt.Errorf("installation_proxy: %w", err)
	}
	defer lease.Release()
	apps, err := lease.Conn.BrowseAllApps()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		if ctx.Err() == nil {
			lease.Invalidate()
		}
		return "", fmt.Errorf("browse apps: %w", err)
	}
	for _, app := range apps {
		if app.CFBundleIdentifier() == bundleID {
			return filepath.Base(app.Path()), nil
		}
	}
	return "", nil
}

// Crashes fetches crash reports from the device via go-ios's
// crashreport package (afc over com.apple.crashreportcopymobile).
// Bulk-downloads all .ips files into a temp directory, parses the
// first-line JSON header from each, and filters by since/process.
// Returns reports newest-first.
func (a *IOSAdapter) Crashes(id string, since time.Time, process string) ([]CrashReport, error) {
	if id == "" {
		return nil, errors.New("device identifier is empty")
	}
	dev, err := a.goios.Session(id)
	if err != nil {
		return nil, fmt.Errorf("crashes: %w", err)
	}

	tmp, err := os.MkdirTemp("", "spyder-crashes-*")
	if err != nil {
		return nil, fmt.Errorf("mkdir temp for crashes: %w", err)
	}
	defer os.RemoveAll(tmp)

	if err := crashreport.DownloadReports(dev, "*", tmp); err != nil {
		a.goios.Invalidate(id)
		return nil, fmt.Errorf("crashreport download on %s: %w", id, err)
	}

	entries, err := os.ReadDir(tmp)
	if err != nil {
		return nil, fmt.Errorf("read crash temp dir: %w", err)
	}

	reports := make([]CrashReport, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(tmp, e.Name()))
		if rerr != nil {
			continue
		}
		cr := CrashReport{Raw: string(raw)}

		// Parse the first-line JSON header for structured fields. .ips
		// files start with a one-line JSON envelope, then a multi-line
		// body. The legacy bridge path used the same pattern.
		firstLine := cr.Raw
		if i := strings.IndexByte(cr.Raw, '\n'); i >= 0 {
			firstLine = cr.Raw[:i]
		}
		var hdr ipsHeader
		if err := json.Unmarshal([]byte(strings.TrimSpace(firstLine)), &hdr); err == nil {
			if hdr.ProcName != "" {
				cr.Process = hdr.ProcName
			} else if hdr.ProcessName != "" {
				cr.Process = hdr.ProcessName
			}
			if hdr.CapturedTime != "" {
				for _, layout := range []string{
					time.RFC3339,
					"2006-01-02 15:04:05.000 -0700",
					"2006-01-02T15:04:05Z",
				} {
					if t, err := time.Parse(layout, hdr.CapturedTime); err == nil {
						cr.Timestamp = t.UTC()
						break
					}
				}
			}
			reason := hdr.ExceptionType
			if hdr.ExceptionInfo != "" {
				if reason != "" {
					reason += ": " + hdr.ExceptionInfo
				} else {
					reason = hdr.ExceptionInfo
				}
			}
			cr.Reason = reason
		}

		// Apply since/process filters that the bridge previously did
		// server-side.
		if !since.IsZero() && cr.Timestamp.Before(since) {
			continue
		}
		if process != "" && cr.Process != process {
			continue
		}
		reports = append(reports, cr)
	}

	// Sort newest-first.
	sort.Slice(reports, func(i, j int) bool {
		return reports[i].Timestamp.After(reports[j].Timestamp)
	})
	return reports, nil
}

// ipsHeader is the subset of .ips first-line JSON we care about.
type ipsHeader struct {
	ProcName      string `json:"procName"`
	ProcessName   string `json:"process_name"`
	CapturedTime  string `json:"captured_time"`
	ExceptionType string `json:"exception_type"`
	ExceptionInfo string `json:"exception_info"`
}

// IsSimulatorID is the exported wrapper for isSimulatorID, for callers
// outside the device package (e.g. mcp's appchannel host picker).
func IsSimulatorID(id string) bool { return isSimulatorID(id) }

// isSimulatorID returns true when id looks like an iOS simulator UUID
// rather than a hardware device UDID.
//
// Hardware UDID format: exactly 8 hex + "-" + 16 hex, e.g.
//
//	00008103-001122334455667A
//
// Simulator UUIDs follow the standard UUID4 shape (8-4-4-4-12 hex groups),
// matching devicectl / xcrun simctl output, e.g.
//
//	C6F6FA50-30B5-4E4C-B7A1-8E0F5D1E1FA8
//
// We detect the hardware pattern (single hyphen, groups of 8+16) and treat
// everything else as a simulator candidate.
func isSimulatorID(id string) bool {
	// Hardware UDID: exactly one hyphen, 8 chars before and 16 after.
	parts := strings.SplitN(id, "-", 2)
	if len(parts) == 2 && len(parts[0]) == 8 && len(parts[1]) == 16 {
		return false // physical device UDID
	}
	return true
}

// iosSimOrientations maps canonical orientation names to the xcrun simctl
// rotate argument. simctl uses camelCase orientation identifiers.
var iosSimOrientations = map[string]string{
	"portrait":             "portrait",
	"landscape-left":       "landscapeLeft",
	"landscape-right":      "landscapeRight",
	"portrait-upside-down": "portraitUpsideDown",
}

// Rotate sets the screen orientation of an iOS simulator via
// `xcrun simctl io <udid> rotate <orientation>`. Physical iOS devices
// return an error — rotation requires physical movement and is not
// programmatically supported.
func (a *IOSAdapter) Rotate(id, orientation string) error {
	if id == "" {
		return errors.New("device identifier is empty")
	}
	if !isSimulatorID(id) {
		return errors.New("rotation on real iOS devices is not supported; only iOS simulators support programmatic rotation")
	}
	arg, ok := iosSimOrientations[orientation]
	if !ok {
		return fmt.Errorf("unsupported orientation %q; valid values: portrait, landscape-left, landscape-right, portrait-upside-down", orientation)
	}
	_, err := simChange(manualRequest(), nil, "io", id, "rotate", arg)
	return err
}

// StartRecording is not supported on iOS physical devices. Use an iOS
// simulator (platform "ios-sim") for screen recording.
//
// The error message is structured so agents can detect the unsupported case:
// it contains the literal phrase "not supported on iOS physical devices".
func (a *IOSAdapter) StartRecording(id, dest string) (func() error, int, error) {
	return nil, 0, fmt.Errorf("screen recording is not supported on iOS physical devices; use a simulator — run `xcrun simctl list devices` to pick one, then pass its UDID directly")
}

// StopRecording is a no-op on iOS physical devices because StartRecording
// always errors. It exists only to satisfy the Adapter interface.
func (a *IOSAdapter) StopRecording(id string, pid int) error {
	return fmt.Errorf("screen recording is not supported on iOS physical devices")
}

// InstallApp installs a .app or .ipa bundle via go-ios's zipconduit
// (com.apple.streaming_zip_conduit). zipconduit handles both folder
// (.app) and archive (.ipa) inputs natively, no zipping step needed.
func (a *IOSAdapter) InstallApp(id, path string) error {
	return a.InstallAppContext(manualRequest(), id, path)
}

// InstallAppContext is InstallApp that ends with ctx: a cancelled ctx
// closes the transfer connection, which fails the transfer before the
// device commits the new app.
func (a *IOSAdapter) InstallAppContext(ctx context.Context, id, path string) error {
	return Mutate(ctx, id, "install", nil, func(ctx context.Context) (Staged, error) { return a.StageInstall(ctx, id, path) })
}

// iosServiceOpen bounds opening one device service (the session and the
// service's check-in), which go-ios does with no deadline.
const iosServiceOpen = 20 * time.Second

// StageInstall is an install's preparation, for Mutate: the device
// session and the install service's connection, opened under ctx and
// within iosServiceOpen; the transfer is the commit, and the cleanup
// closes the connection on every path.
func (a *IOSAdapter) StageInstall(ctx context.Context, id, path string) (Staged, error) {
	if id == "" || path == "" {
		return Staged{}, errors.New("device id and path are required")
	}
	if err := CheckStage(ctx, "install preparation"); err != nil {
		return Staged{}, err
	}
	if networkRoute(ctx, id) {
		return coreChange(id, "install", path, nil), nil
	}
	octx, cancel := context.WithTimeout(ctx, iosServiceOpen)
	defer cancel()
	dev, err := a.goios.SessionContext(octx, id)
	if err != nil {
		return Staged{}, fmt.Errorf("install: %w", err)
	}
	conn, err := goios.OpenProvider(octx, a.goios, id, func() (*zipconduit.Connection, error) {
		return zipconduit.New(dev)
	}, func(c *zipconduit.Connection) { _ = c.Close() })
	if err != nil {
		if octx.Err() == nil {
			a.goios.InvalidateSession(id)
		}
		return Staged{}, fmt.Errorf("zipconduit on %s: %w", id, err)
	}
	closeConn := sync.OnceFunc(func() { _ = conn.Close() })
	return Staged{
		cleanup: closeConn,
		commit: func(ctx context.Context) error {
			stop := context.AfterFunc(ctx, closeConn)
			defer stop()
			c := command{ctx, id, "install", "install"}
			p, err := c.authorize()
			if err != nil {
				return err
			}
			if err := c.install(p, conn, path); err != nil {
				if ctx.Err() != nil {
					return fmt.Errorf("install cancelled: %w", ctx.Err())
				}
				return fmt.Errorf("install %s on %s: %w", filepath.Base(path), id, err)
			}
			return nil
		},
	}, nil
}

func (c *command) install(p *permit, conn *zipconduit.Connection, path string) error {
	if err := c.consume(p); err != nil {
		return err
	}
	return conn.SendFile(path)
}

// UninstallApp removes an app by bundle identifier via go-ios's
// installation_proxy.
func (a *IOSAdapter) UninstallApp(id, bundleID string) error {
	if id == "" || bundleID == "" {
		return errors.New("device id and bundle_id are required")
	}
	conn, release, err := a.ipPool.Acquire(id)
	if err != nil {
		a.goios.Invalidate(id)
		return fmt.Errorf("installation_proxy on %s: %w", id, err)
	}
	defer release()
	c := command{manualRequest(), id, "uninstall", "uninstall"}
	p, err := c.authorize()
	if err != nil {
		return err
	}
	if err := c.uninstall(p, conn, bundleID); err != nil {
		a.ipPool.Invalidate(id)
		return fmt.Errorf("uninstall %s on %s: %w", bundleID, id, err)
	}
	return nil
}

func (c *command) uninstall(p *permit, conn *installationproxy.Connection, bundle string) error {
	if err := c.consume(p); err != nil {
		return err
	}
	return conn.Uninstall(bundle)
}

// ApplyNetwork is not yet implemented for iOS.
//
// # iOS simulator
//
// Apple does not expose a first-class CLI for Link Conditioner. The
// Network Link Conditioner preference pane (com.apple.Network-Link-Conditioner)
// and its backing daemon (nslookupd / nlcd) are host-level — they affect
// all network traffic on the Mac, not just a single simulator instance.
// Some third-party tools (e.g. `nlct`) wrap the pane, but they are not
// reliably available and the API is private. Contributions that implement
// per-simulator shaping (e.g. via `simctl` future flags or the private
// CoreSimulator framework) are welcome.
//
// # Physical iOS devices
//
// Physical iOS devices do not expose a programmable network-shaping
// interface to the host. Apple's Developer Settings → Network Link
// Conditioner feature can be toggled on-device, but there is no
// host-side CLI or protocol to drive it remotely.
func (a *IOSAdapter) ApplyNetwork(_ string, _ network.NetworkProfile) error {
	return errors.New(
		"network condition shaping is not supported on iOS: " +
			"iOS simulator — no public CLI for Link Conditioner (contributions welcome); " +
			"physical iOS devices — no remote interface to Developer Settings",
	)
}

// ClearNetwork is not yet implemented for iOS (same limitations as ApplyNetwork).
func (a *IOSAdapter) ClearNetwork(_ string) error {
	return errors.New(
		"network condition clearing is not supported on iOS: " +
			"iOS simulator — no public CLI for Link Conditioner (contributions welcome); " +
			"physical iOS devices — no remote interface to Developer Settings",
	)
}

// LogRange returns log entries from the device between since and
// until, streamed through go-ios's `os_trace_relay` (RSD-shimmed on
// iOS-17+) — the same Apple service Xcode's Console.app uses. The
// device exposes only a live tail (no stable API to query archived
// entries by timestamp), so this drains the live stream and keeps
// entries whose Timestamp lies inside the window. Callers should
// provide a reasonable upper bound; absent one we cap at 5s.
//
// Filter fields:
//
//   - Process: matched client-side against the parsed image_name
//     (CFBundleExecutable for third-party apps; daemon binary name
//     for system processes).
//   - Subsystem: matched server-side against `entry.Label.Subsystem`
//     (the OSLog subsystem registered by the emitter, e.g.
//     `com.apple.network`).
//   - Regex: matched client-side against Message.
func (a *IOSAdapter) LogRange(ctx context.Context, id string, filter LogFilter, since, until time.Time) ([]LogLine, error) {
	if id == "" {
		return nil, errors.New("device identifier is empty")
	}
	regexFilter, err := compileLogRegex(filter.Regex)
	if err != nil {
		return nil, err
	}

	// Deadline: respect an explicit `until` up to a reasonable cap so a
	// caller asking for "the next two minutes of logs" gets the next two
	// minutes, not five seconds. When `until` is zero (caller didn't
	// specify) or unreasonably far in the future, fall back to a short
	// default so a bug doesn't leak a long-lived stream. (🎯T49.)
	const (
		defaultLogWait = 5 * time.Second
		maxLogWait     = 5 * time.Minute
	)
	deadline := until
	if deadline.IsZero() {
		deadline = time.Now().Add(defaultLogWait)
	} else if cap := time.Now().Add(maxLogWait); deadline.After(cap) {
		deadline = cap
	}
	callerCtx := ctx
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	var lines []LogLine
	err = a.streamOSTrace(ctx, id, filter, regexFilter, func(ll LogLine) bool {
		if !since.IsZero() && ll.Timestamp.Before(since) {
			return true
		}
		if !until.IsZero() && ll.Timestamp.After(until) {
			return true
		}
		lines = append(lines, ll)
		return true
	})
	return finishLogRange(callerCtx, lines, err)
}

// finishLogRange turns the end of a LogRange stream into its result. The
// window ending (the range's own deadline) is how a live tail finishes:
// success. The caller's context ending first is not: it returns what was
// gathered with an error that says so, as the Android adapter's timeout
// does (which has no partial output to return).
func finishLogRange(caller context.Context, lines []LogLine, err error) ([]LogLine, error) {
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return lines, err
	}
	if cerr := caller.Err(); cerr != nil {
		if errors.Is(cerr, context.DeadlineExceeded) {
			return lines, fmt.Errorf("ios log range timed out before its window ended, the device or its link did not answer in time (%d lines gathered): %w", len(lines), cerr)
		}
		return lines, cerr
	}
	return lines, nil
}

// LogStream pumps live log entries from the device through go-ios's
// `os_trace_relay` service into out until ctx is cancelled. Filter
// semantics match LogRange.
func (a *IOSAdapter) LogStream(ctx context.Context, id string, filter LogFilter, out chan<- LogLine) error {
	if id == "" {
		return errors.New("device identifier is empty")
	}
	regexFilter, err := compileLogRegex(filter.Regex)
	if err != nil {
		return err
	}
	err = a.streamOSTrace(ctx, id, filter, regexFilter, func(ll LogLine) bool {
		select {
		case out <- ll:
			return true
		case <-ctx.Done():
			return false
		}
	})
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func compileLogRegex(s string) (*regexp.Regexp, error) {
	if s == "" {
		return nil, nil
	}
	r, err := regexp.Compile(s)
	if err != nil {
		return nil, fmt.Errorf("invalid regex: %w", err)
	}
	return r, nil
}

// streamOSTrace surfaces iOS log entries to spyder. It prefers the
// DTX `activitytracetap` channel (the same path Xcode's Console.app
// uses, surfaces third-party app emissions) and falls back to the
// lockdown-level `os_trace_relay` service when DTX isn't available
// (developer disk image not mounted, iOS <17, etc.). os_trace_relay
// is hardened against third-party app output on iOS 17+ — fallback
// produces system-process coverage only.
//
// emit returns false to stop the stream early (e.g. ctx cancellation
// in LogStream's send branch). All resources are released when emit
// returns false or ctx fires.
func (a *IOSAdapter) streamOSTrace(ctx context.Context, id string, filter LogFilter,
	regexFilter *regexp.Regexp, emit func(LogLine) bool) error {
	dev, err := a.goios.Session(id)
	if err != nil {
		return fmt.Errorf("ostrace: %w", err)
	}

	// Try DTX first.
	if err := a.streamOSLogDTX(ctx, id, dev, filter, regexFilter, emit); err == nil {
		return nil
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else {
		slog.Warn("oslog DTX path unavailable; falling back to lockdown os_trace_relay (no third-party app coverage)",
			"device", id, "error", err.Error())
	}

	// Fallback: lockdown os_trace_relay.
	// pid=-1: all processes. MessageFilterLogMessage: only os_log
	// entries (skip ActivityCreate/Transition/Signpost record types
	// the caller didn't ask for). StreamFlagsAll: emit every severity
	// the device exposes (Default, Info, Debug, Error, Fault).
	conn, err := ostrace.New(dev, -1,
		ostrace.MessageFilterLogMessage,
		ostrace.StreamFlagsAll)
	if err != nil {
		a.goios.Invalidate(id)
		return fmt.Errorf("ostrace on %s: %w", id, err)
	}
	defer conn.Close()

	// Cancel the blocking read by closing the connection when ctx fires
	// — ReadEntry doesn't honour context directly.
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	var read, emitted int
	for {
		entry, err := conn.ReadEntry()
		if err != nil {
			if ctx.Err() != nil {
				slog.Info("ostrace stream end (context canceled)",
					"device", id, "read", read, "emitted", emitted)
				return ctx.Err()
			}
			slog.Error("ostrace stream end (transport error)",
				"device", id, "read", read, "emitted", emitted, "err", err.Error())
			return fmt.Errorf("ostrace read on %s: %w", id, err)
		}
		read++
		if filter.Process != "" && entry.ImageName != filter.Process {
			continue
		}
		if filter.Subsystem != "" {
			if entry.Label == nil ||
				!strings.Contains(entry.Label.Subsystem, filter.Subsystem) {
				continue
			}
		}
		if regexFilter != nil && !regexFilter.MatchString(entry.Message) {
			continue
		}
		ll := ostraceEntryToLogLine(entry)
		emitted++
		if !emit(ll) {
			return ctx.Err()
		}
	}
}

func ostraceEntryToLogLine(e ostrace.LogEntry) LogLine {
	diag := DiagnosticFromOSTrace(e)
	diag.HostReceipt = HostClock(time.Now(), "host_receipt")
	return LogLine{
		Timestamp:  e.Timestamp,
		Process:    e.ImageName,
		Level:      e.Level.String(),
		Message:    e.Message,
		Diagnostic: diag,
	}
}

// streamOSLogDTX drains records from spyder's oslog package (a DTX
// activitytracetap client) into emit. Returns nil when the stream
// terminates cleanly; non-nil error means the channel couldn't be
// opened or hit a fatal protocol error — callers should treat that
// as a signal to fall back to the lockdown os_trace_relay path.
//
// Record.Timestamp comes from the device as mach absolute time, which
// requires a per-device anchor to map onto wall-clock. Rather than
// chase that anchor, we stamp each LogLine with host-side time.Now()
// at receive — sufficient for the dominant "since launch" / `-2m`
// filtering use cases, with skew bounded by the channel's flush rate
// (the setConfig `ur` parameter, default 500ms).
func (a *IOSAdapter) streamOSLogDTX(ctx context.Context, id string,
	dev goios_ios.DeviceEntry, filter LogFilter, regexFilter *regexp.Regexp,
	emit func(LogLine) bool) error {

	stream, err := oslog.Open(ctx, dev)
	if err != nil {
		return err
	}
	defer stream.Close()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case rec, ok := <-stream.Records:
			if !ok {
				return nil
			}
			if filter.Process != "" && rec.ImageName != filter.Process {
				continue
			}
			if filter.Subsystem != "" &&
				!strings.Contains(rec.Subsystem, filter.Subsystem) {
				continue
			}
			if regexFilter != nil && !regexFilter.MatchString(rec.Message) {
				continue
			}
			received := time.Now()
			diag := DiagnosticFromActivityTrace(rec, received)
			ll := LogLine{
				Timestamp:  received,
				Process:    rec.ImageName,
				Level:      rec.MessageType,
				Message:    rec.Message,
				Diagnostic: diag,
			}
			if !emit(ll) {
				return ctx.Err()
			}
		}
	}
}

func stringOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// RemoveStaleDevicectlTempDirs deletes spyder-devctl-* directories older
// than olderThan from dir (os.TempDir() when empty). Listings used to
// create one per devicectl call, and a daemon killed mid-listing left them
// behind (🎯T169); listings now read devicectl's JSON from stdout. It
// returns how many it removed.
func RemoveStaleDevicectlTempDirs(dir string, olderThan time.Duration) int {
	if dir == "" {
		dir = os.TempDir()
	}
	matches, err := filepath.Glob(filepath.Join(dir, "spyder-devctl-*"))
	if err != nil {
		return 0
	}
	removed := 0
	cutoff := time.Now().Add(-olderThan)
	for _, path := range matches {
		fi, err := os.Lstat(path)
		if err != nil || !fi.IsDir() || fi.ModTime().After(cutoff) {
			continue
		}
		if os.RemoveAll(path) == nil {
			removed++
		}
	}
	return removed
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package goios is a thin per-UDID session helper around
// github.com/danielpaulus/go-ios. Its job is to take a UDID, walk the
// tunnel-info → RSD-handshake → enriched-DeviceEntry sequence once, and
// hand callers the populated DeviceEntry that go-ios's
// instruments / installationproxy / screenshotr packages expect on the
// iOS-17+ RSD path.
//
// Without this layer, every call site would have to repeat the same ~10
// lines of tunnel-lookup boilerplate that go-ios's CLI does in main.go,
// and the per-call RSD handshake would dominate the cost of frequent
// operations like foreground-app probes during device state polling.
//
// The session result is cached per-UDID. Callers should call
// Invalidate(udid) after a transport-level error, on device unplug, or
// after the tunnel daemon restarts. The cache also expires after a TTL
// to avoid relying on lazy refresh in steady state.
package goios

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/tunnel"
	"github.com/marcelocantos/spyder/internal/wedge"
)

// Defaults match `ios tunnel start --userspace`'s registry endpoint.
const (
	DefaultTunnelHost = "127.0.0.1"
	DefaultTunnelPort = 60105

	// cacheTTL bounds how long a resolved DeviceEntry is reused before
	// being re-fetched. Long enough to amortise the ~150–300ms RSD
	// handshake across many probes; short enough that an unplug-replug
	// or tunnel restart self-heals within a minute or two without
	// needing explicit Invalidate calls everywhere.
	cacheTTL = 60 * time.Second

	// resolveTimeout bounds a single tunnel-info → RSD-handshake →
	// enrich sequence. go-ios's RSD HTTP dial (ios.NewWithAddrPortDevice)
	// blocks indefinitely when the device's tunnel is wedged — a real
	// failure mode observed in the field — which would otherwise hang
	// every DTX-backed caller (screenshot, oslog stream, crashes) forever.
	// Bounding it lets those tools surface a structured degraded error
	// "rather than hanging" (🎯T72.4). A healthy handshake is sub-second,
	// so this is generous headroom, not a tight budget.
	resolveTimeout = 15 * time.Second
)

// Resolver hands out enriched ios.DeviceEntry values keyed by UDID,
// walking the tunnel-info / RSD handshake once per cache miss. Safe for
// concurrent use; per-UDID resolution is serialised so two goroutines
// asking for the same device at the same time do one handshake, not two.
type Resolver struct {
	tunnelHost string
	tunnelPort int

	mu    sync.Mutex
	cache map[string]*entry
	// inflight gates concurrent first-time resolution of the same UDID.
	inflight map[string]chan struct{}

	// resolveFn and reestablishFn are indirections over r.resolve and
	// r.ReestablishTunnel. They exist so the stale-tunnel
	// detect → re-establish → retry-once wiring (🎯T89.1) is unit-testable
	// without a real device or a live tunnel daemon, and they are the
	// first, minimal instance of the injectable probe/event seams
	// 🎯T90.1 generalises. Production code always uses the defaults set
	// in New; only same-package tests override them.
	resolveFn     func(udid string) (ios.DeviceEntry, int, error)
	reestablishFn func(udid string) error

	// onInvalidate is fired after a UDID is dropped from the cache so
	// service pools can drop dead connections (🎯T89).
	onInvalidate func(udid string)

	// deviceInitMu serialises RSD/XPC handshakes and ios runwda
	// restarts for one UDID inside this process (🎯T167).
	deviceInitMu map[string]*sync.Mutex

	// boots caches the RSD BootSessionUUID. It changes across a reboot
	// and stays put for one boot. Invalidate drops it.
	boots map[string]bootSnap

	// timeouts counts consecutive resolve timeouts per UDID, and
	// recovering marks a UDID whose recovery is under way.
	timeouts   map[string]int
	recovering map[string]bool
	// gen counts the successful resolves of each UDID, so a recovery
	// decided on an older failure can tell that a newer session exists.
	gen map[string]uint64
	// tunnelInfoFn is r.tunnelInfoWithRetry; tests replace it.
	tunnelInfoFn func(udid string) (tunnel.Tunnel, error)
	// hostWedged says whether the host's USB stack is wedged (usbmuxd
	// sees fewer devices than the kernel); per-device recovery cannot
	// help then and is left to the wedge monitor. A field so tests can
	// replace it.
	hostWedged func() bool
}

type bootSnap struct {
	id string
	at time.Time
}

type entry struct {
	dev      ios.DeviceEntry
	major    int // iOS major version (e.g. 16, 17). 0 if unknown.
	resolved time.Time
}

// ParseIOSMajor extracts the major version number from a ProductVersion
// string such as "17.4.1" or "16.7". Returns 0 if the string can't be
// parsed; callers should treat 0 as "unknown — assume modern path".
func ParseIOSMajor(productVersion string) int {
	if productVersion == "" {
		return 0
	}
	dot := strings.IndexByte(productVersion, '.')
	head := productVersion
	if dot > 0 {
		head = productVersion[:dot]
	}
	n, err := strconv.Atoi(head)
	if err != nil {
		return 0
	}
	return n
}

// New constructs a Resolver against the tunnel-info endpoint at
// host:port. Pass DefaultTunnelHost / DefaultTunnelPort for the standard
// `ios tunnel start --userspace` registry.
func New(host string, port int) *Resolver {
	if host == "" {
		host = DefaultTunnelHost
	}
	if port == 0 {
		port = DefaultTunnelPort
	}
	r := &Resolver{
		tunnelHost: host,
		tunnelPort: port,
		cache:      map[string]*entry{},
		inflight:   map[string]chan struct{}{},
		boots:      map[string]bootSnap{},
		timeouts:   map[string]int{},
		recovering: map[string]bool{},
		gen:        map[string]uint64{},
		hostWedged: func() bool { w, _, _, err := wedge.IsWedged(); return err == nil && w },
	}
	r.resolveFn = r.resolve
	r.reestablishFn = r.ReestablishTunnel
	r.tunnelInfoFn = r.tunnelInfoWithRetry
	return r
}

// Session returns an enriched DeviceEntry for udid, ready to pass to
// instruments / installationproxy / screenshotr. Cached per-UDID with a
// short TTL; on transport errors the caller should also Invalidate.
//
// For iOS ≤16 devices the returned DeviceEntry is the bare lockdown
// entry (no RSD enrichment, since RSD doesn't exist on those devices).
// Callers that need to branch on iOS major version should use
// SessionWithVersion instead.
func (r *Resolver) Session(udid string) (ios.DeviceEntry, error) {
	dev, _, err := r.SessionWithVersion(udid)
	return dev, err
}

// SessionContext cancels a queued same-device resolve wait. Opaque owned
// resolve I/O remains synchronous; this does not claim to cancel its setup.
func (r *Resolver) SessionContext(ctx context.Context, udid string) (ios.DeviceEntry, error) {
	dev, _, err := r.SessionWithVersionContext(ctx, udid)
	return dev, err
}

// SessionWithVersion is like Session but also returns the device's iOS
// major version (e.g. 16, 17). Major == 0 means "unknown" — callers
// should treat that as "assume the modern path", since not knowing the
// version is more likely a fresh-device timing issue than an iOS ≤16
// device that's been online long enough to enumerate.
func (r *Resolver) SessionWithVersion(udid string) (ios.DeviceEntry, int, error) {
	return r.SessionWithVersionContext(context.Background(), udid)
}

// SessionWithVersionContext makes only interruptible queue waits cancellable.
// The resolving owner still waits for the existing opaque provider boundary.
func (r *Resolver) SessionWithVersionContext(ctx context.Context, udid string) (ios.DeviceEntry, int, error) {
	if err := ctx.Err(); err != nil {
		return ios.DeviceEntry{}, 0, err
	}
	if udid == "" {
		return ios.DeviceEntry{}, 0, errors.New("goios: empty UDID")
	}

	for {
		if err := ctx.Err(); err != nil {
			return ios.DeviceEntry{}, 0, err
		}
		r.mu.Lock()
		if e, ok := r.cache[udid]; ok && time.Since(e.resolved) < cacheTTL {
			dev, major := e.dev, e.major
			r.mu.Unlock()
			return dev, major, nil
		}
		// If another goroutine is already resolving this UDID, wait for
		// it to finish, then re-check the cache.
		if wait, busy := r.inflight[udid]; busy {
			r.mu.Unlock()
			ended := LifecyclePhase(ctx, "resolver.wait", "device_id", udid)
			select {
			case <-ctx.Done():
				ended(ctx.Err())
				return ios.DeviceEntry{}, 0, ctx.Err()
			case <-wait:
				ended(nil)
			}
			continue
		}
		// We're the resolver. Mark inflight and drop the lock for the
		// (potentially slow) resolution.
		done := make(chan struct{})
		r.inflight[udid] = done
		r.mu.Unlock()

		ended := LifecyclePhase(ctx, "resolver.result_wait", "device_id", udid)
		dev, major, err := r.resolveWithRecoveryContext(ctx, udid)
		ended(err)

		r.mu.Lock()
		delete(r.inflight, udid)
		close(done)
		if err == nil {
			r.cache[udid] = &entry{dev: dev, major: major, resolved: time.Now()}
			if r.gen == nil {
				r.gen = map[string]uint64{}
			}
			r.gen[udid]++
		}
		r.mu.Unlock()
		if ctx.Err() != nil {
			return ios.DeviceEntry{}, 0, ctx.Err()
		}
		return dev, major, err
	}
}

// InvalidateSession drops only resolution metadata. A context-owned service
// failure must not blanket-close a newer connection leased by another call.
func (r *Resolver) InvalidateSession(udid string) {
	r.mu.Lock()
	delete(r.cache, udid)
	delete(r.boots, udid)
	r.mu.Unlock()
}

// Invalidate drops any cached DeviceEntry for udid. Call after a
// transport-level failure or when the tunnel daemon restarts.
func (r *Resolver) Invalidate(udid string) {
	r.mu.Lock()
	delete(r.cache, udid)
	delete(r.boots, udid)
	hook := r.onInvalidate
	r.mu.Unlock()
	if hook != nil {
		hook(udid)
	}
}

// SetOnInvalidate registers a callback invoked whenever a UDID is
// invalidated (explicit Invalidate, DropTunnel, or ReestablishTunnel).
// Used by IOSAdapter to drop service-pool connections. One hook only.
func (r *Resolver) SetOnInvalidate(fn func(udid string)) {
	r.mu.Lock()
	r.onInvalidate = fn
	r.mu.Unlock()
}

// TunnelInfoRetryAttempts is how many times r.tunnelInfoWithRetry will
// call tunnel.TunnelInfoForDevice before giving up. Declared as a var
// so tests can lower it. Three attempts at 200ms/500ms/1s backoff
// covers the typical "RSD tunnel still settling after device connect"
// window without inflating cold-call latency on a healthy daemon
// (🎯T84).
var TunnelInfoRetryAttempts = 3

// tunnelInfoBackoffs is the per-attempt delay applied BEFORE the
// retry. The slice length should be >= TunnelInfoRetryAttempts-1; the
// last entry is reused if needed.
var tunnelInfoBackoffs = []time.Duration{
	200 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
}

// tunnelInfoWithRetry wraps tunnel.TunnelInfoForDevice with a bounded
// retry. The registry's per-device handler racing with go-ios's
// internal tunnel state can briefly emit "unexpected end of JSON" /
// EOF responses during settling (🎯T84); a retry with backoff
// recovers without the caller having to know. Non-transient failures
// (e.g. daemon unreachable) still surface — the call returns the
// last error and the supervisor's health probe handles the wedge
// case independently.
func (r *Resolver) tunnelInfoWithRetry(udid string) (tunnel.Tunnel, error) {
	var lastErr error
	for attempt := 0; attempt < TunnelInfoRetryAttempts; attempt++ {
		if attempt > 0 {
			delay := tunnelInfoBackoffs[len(tunnelInfoBackoffs)-1]
			if attempt-1 < len(tunnelInfoBackoffs) {
				delay = tunnelInfoBackoffs[attempt-1]
			}
			time.Sleep(delay)
		}
		info, err := tunnel.TunnelInfoForDevice(udid, r.tunnelHost, r.tunnelPort)
		if err == nil {
			if attempt > 0 {
				slog.Info("goios: tunnel-info recovered after retry",
					"udid", udid, "attempts", attempt+1)
			}
			return info, nil
		}
		lastErr = err
	}
	return tunnel.Tunnel{}, lastErr
}

// resolveWithRecovery runs one resolve and, if it fails specifically
// with a stale-tunnel fault (the device is attached but the daemon has
// no live tunnel — see ErrStaleTunnel), re-establishes the tunnel and
// retries the resolve exactly once before surfacing any error (🎯T89.1).
//
// The re-establish + retry happen while SessionWithVersion still holds
// the per-UDID inflight gate, so concurrent callers wait for the
// recovered result rather than each triggering their own recovery.
//
// Non-stale failures (daemon unreachable, RSD handshake error, timeout)
// are returned as-is: those are not the "force-drop and let the daemon
// rebuild" failure mode, and retrying them here would only add latency.
func (r *Resolver) resolveWithRecovery(udid string) (ios.DeviceEntry, int, error) {
	return r.resolveWithRecoveryContext(context.Background(), udid)
}
func (r *Resolver) resolveWithRecoveryContext(ctx context.Context, udid string) (ios.DeviceEntry, int, error) {
	if err := ctx.Err(); err != nil {
		return ios.DeviceEntry{}, 0, err
	}
	dev, major, err := r.resolveWithTimeoutContext(ctx, udid)
	if err == nil || !errors.Is(err, ErrStaleTunnel) {
		return dev, major, err
	}
	slog.Warn("goios: stale tunnel detected; re-establishing and retrying once", "udid", udid)
	if ctx.Err() != nil {
		return ios.DeviceEntry{}, 0, ctx.Err()
	}
	ended := LifecyclePhase(ctx, "resolver.reestablish", "device_id", udid)
	reErr := r.reestablishFn(udid)
	ended(reErr)
	if reErr != nil {
		slog.Error("goios: tunnel re-establish failed; surfacing original error",
			"udid", udid, "error", reErr.Error())
		return dev, major, err
	}
	if ctx.Err() != nil {
		return ios.DeviceEntry{}, 0, ctx.Err()
	}
	return r.resolveWithTimeoutContext(ctx, udid)
}

// resolveWithTimeout runs resolve under resolveTimeout. go-ios's RSD dial
// has no internal deadline, so a wedged tunnel blocks resolve forever;
// this bounds it. On timeout the in-flight resolve goroutine is abandoned
// — it sends to a buffered channel that's discarded, and resolve's own
// deferred Close cleans up the RSD service when (if) it finally unblocks.
func (r *Resolver) resolveWithTimeout(udid string) (ios.DeviceEntry, int, error) {
	return r.resolveWithTimeoutContext(context.Background(), udid)
}

func (r *Resolver) resolveWithTimeoutContext(ctx context.Context, udid string) (ios.DeviceEntry, int, error) {
	type result struct {
		dev   ios.DeviceEntry
		major int
		err   error
	}
	release, err := resolverSetups.acquire(udid)
	if err != nil {
		r.noteResolve(udid, true)
		return ios.DeviceEntry{}, 0, err
	}
	ch := make(chan result, 1)
	go func() {
		defer release()
		ended := LifecyclePhase(ctx, "resolver.provider_setup", "device_id", udid)
		dev, major, err := r.resolveFn(udid)
		ended(err)
		ch <- result{dev, major, err}
	}()
	select {
	case res := <-ch:
		switch {
		case res.err == nil:
			r.noteResolve(udid, false)
		case errors.Is(res.err, ErrHandshakeTimeout), errors.Is(res.err, ErrResolveTimeout):
			// The handshake gave up on its own, before the outer timeout:
			// the same wedged tunnel, and it counts the same.
			r.noteResolve(udid, true)
		}
		return res.dev, res.major, res.err
	case <-time.After(resolveTimeout):
		captureWedge(udid, "goios.resolve.timeout")
		slog.Error("goios resolve: timed out", "udid", udid, "timeout", resolveTimeout.String())
		r.noteResolve(udid, true)
		return ios.DeviceEntry{}, 0, fmt.Errorf(
			"%w: goios: RSD session for %s timed out after %s (tunnel/usbmuxd may be wedged)",
			ErrResolveTimeout, udid, resolveTimeout)
	}
}

// ErrIdentityMismatch says the device that answered is not the one that
// was asked for.
var ErrIdentityMismatch = errors.New("device identity mismatch")

// sameUDID compares two UDIDs as Apple writes them, with or without the
// dash of the newer form, in any case.
func sameUDID(a, b string) bool {
	norm := func(s string) string { return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), "-", "")) }
	return a != "" && norm(a) == norm(b)
}

// The go-ios calls a resolve makes beyond the handshake; tests replace
// them.
var (
	getDeviceFn = ios.GetDevice
	getValuesFn = func(dev ios.DeviceEntry) (ios.GetAllValuesResponse, error) {
		conn, err := ios.ConnectLockdownWithSession(dev)
		if err != nil {
			return ios.GetAllValuesResponse{}, err
		}
		defer conn.Close()
		if err := conn.Conn().SetDeadline(time.Now().Add(lookupTimeout)); err != nil {
			return ios.GetAllValuesResponse{}, err
		}
		return conn.GetValues()
	}
	enrichFn = func(udid, address string, p ios.RsdHandshakeResponse) (ios.DeviceEntry, error) {
		// Re-read the attachment after the handshake. The go-ios helper
		// has no read deadline and hides the mux connection.
		mux, err := ios.NewUsbMuxConnectionSimple()
		if err != nil {
			return ios.DeviceEntry{}, err
		}
		closeMux := sync.OnceFunc(func() { _ = mux.Close() })
		defer closeMux()
		timer := time.AfterFunc(lookupTimeout, closeMux)
		defer timer.Stop()
		list, err := mux.ListDevices()
		if err != nil {
			return ios.DeviceEntry{}, err
		}
		for _, dev := range list.DeviceList {
			if dev.Properties.SerialNumber == udid {
				dev.Address, dev.Rsd = address, p
				return dev, nil
			}
		}
		return ios.DeviceEntry{}, fmt.Errorf("device %s detached during setup", udid)
	}
)

// ErrResolveTimeout marks a resolve that did not finish in time.
var ErrResolveTimeout = errors.New("device session timed out")

// captureWedge writes a wedge snapshot for a resolve that timed out or
// failed. Tests replace it. The real snapshot runs devicectl, which can
// take longer than a unit test allows when devices are attached.
var captureWedge = wedge.Capture

// resolveTimeoutsBeforeRecovery is how many resolves of one device in a
// row may time out before spyder recovers that device on its own. A
// variable so tests can lower it.
var resolveTimeoutsBeforeRecovery = 3

// noteResolve counts consecutive timeouts per device; a success resets
// the count, other failures leave it. At resolveTimeoutsBeforeRecovery,
// unless the whole host is wedged (which the wedge monitor handles), it
// recovers the device in the background (recover).
func (r *Resolver) noteResolve(udid string, timedOut bool) {
	r.mu.Lock()
	if r.timeouts == nil {
		r.timeouts, r.recovering = map[string]int{}, map[string]bool{}
	}
	if r.gen == nil {
		r.gen = map[string]uint64{}
	}
	if !timedOut {
		delete(r.timeouts, udid)
		r.mu.Unlock()
		return
	}
	r.timeouts[udid]++
	n := r.timeouts[udid]
	if n < resolveTimeoutsBeforeRecovery || r.recovering[udid] {
		r.mu.Unlock()
		return
	}
	r.recovering[udid] = true
	gen := r.gen[udid]
	r.mu.Unlock()
	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.recovering, udid)
			delete(r.timeouts, udid)
			r.mu.Unlock()
		}()
		r.recover(udid, gen, n)
	}()
}

// recover re-establishes a device that has timed out repeatedly. It
// holds the device's resolution slot for the whole of it, so no resolve
// runs alongside, and it acts only if no resolve has succeeded since it
// was decided (gen): a newer, healthy session is never torn down for an
// old failure. It replaces the device's initializer lock only if that
// lock is still held (by something stuck), drops the cached session and
// pooled connections, and re-establishes the tunnel.
func (r *Resolver) recover(udid string, gen uint64, timeouts int) {
	release := r.claim(udid)
	defer release()
	r.mu.Lock()
	newer := r.gen[udid] != gen
	hostWedged := r.hostWedged
	r.mu.Unlock()
	switch {
	case newer:
		slog.Info("goios: a resolve succeeded since the timeouts; no recovery needed", "udid", udid)
		return
	case hostWedged != nil && hostWedged():
		slog.Warn("goios: resolves of a device keep timing out, but the host's USB stack is wedged; leaving recovery to the wedge monitor", "udid", udid, "timeouts", timeouts)
		return
	}
	slog.Warn("goios: resolves of a device keep timing out; re-establishing its tunnel", "udid", udid, "timeouts", timeouts)
	if unlock, free := r.TryDeviceInitializer(udid); free {
		unlock()
	} else {
		slog.Warn("goios: the device's initializer is held by something that has not returned; giving the device a fresh one", "udid", udid)
		r.ResetDeviceInitializer(udid)
	}
	r.Invalidate(udid)
	if err := r.reestablishFn(udid); err != nil {
		slog.Error("goios: re-establishing the tunnel after repeated timeouts failed", "udid", udid, "error", err)
	}
}

// claim takes the device's resolution slot (the one SessionWithVersion
// takes), waiting for a resolve in flight, and returns its release.
func (r *Resolver) claim(udid string) (release func()) {
	for {
		r.mu.Lock()
		if r.inflight == nil {
			r.inflight = map[string]chan struct{}{}
		}
		wait, busy := r.inflight[udid]
		if !busy {
			done := make(chan struct{})
			r.inflight[udid] = done
			r.mu.Unlock()
			return func() {
				r.mu.Lock()
				delete(r.inflight, udid)
				close(done)
				r.mu.Unlock()
			}
		}
		r.mu.Unlock()
		<-wait
	}
}

// resolve performs the tunnel-info → RSD-handshake → enriched-DeviceEntry
// dance. Mirrors what go-ios's CLI does in main.go's
// deviceWithRsdProvider, with all errors wrapped for context.
//
// On every error path, fires wedge.Capture so the next observed
// wedge has a discrete trigger event with usbmux/CoreDevice
// snapshots correlated to the failing call (🎯T68.1). Capture is
// internally throttled, so high-frequency churn won't flood the log.
//
// Start/end events are logged at Info — bounded by the 60s session
// cache, so this is event-shaped (one fresh handshake per device
// per minute under steady load), not per-RPC noise.
func (r *Resolver) resolve(udid string) (ios.DeviceEntry, int, error) {
	started := time.Now()
	slog.Info("goios resolve: start", "udid", udid)

	fail := func(stage string, err error) error {
		captureWedge(udid, "goios.resolve."+stage)
		slog.Error("goios resolve: failed", "udid", udid, "stage", stage,
			"duration_ms", time.Since(started).Milliseconds(), "error", err.Error())
		return err
	}

	dev, err := getDeviceFn(udid)
	if err != nil {
		return ios.DeviceEntry{}, 0, fail("GetDevice", fmt.Errorf("goios: get device %s: %w", udid, err))
	}

	// Detect iOS major version up front. Lockdown's GetValues works on
	// both eras (USBMux path, sub-100ms). If the device is iOS ≤16 we
	// skip the tunnel/RSD dance entirely — those services don't exist on
	// that path and the bare lockdown DeviceEntry is what the legacy
	// instruments / installationproxy / screenshotr services need.
	major := 0
	valuesFn := getValuesFn
	if values, gvErr := boundedSetup(context.Background(), &lookups, nil, udid, lookupTimeout, func() (ios.GetAllValuesResponse, error) { return valuesFn(dev) }, nil); gvErr == nil {
		major = ParseIOSMajor(values.Value.ProductVersion)
	} else if errors.Is(gvErr, ErrResolveTimeout) {
		return ios.DeviceEntry{}, 0, fail("GetValues", gvErr)
	}
	if major != 0 && major < 17 {
		slog.Info("goios resolve: ok (lockdown-only, no tunnel)",
			"udid", udid, "ios_major", major,
			"duration_ms", time.Since(started).Milliseconds())
		return dev, major, nil
	}

	info, err := r.tunnelInfoFn(udid)
	if err != nil {
		// GetDevice above already succeeded, so the device is attached at
		// the usbmux/lockdown layer; a tunnel-info failure here therefore
		// means "attached but tunnel stale/missing". Tag it ErrStaleTunnel
		// so resolveWithRecovery can force-drop-and-retry once (🎯T89.1).
		return ios.DeviceEntry{}, major, fail("TunnelInfo", fmt.Errorf(
			"%w: tunnel info for %s from %s:%d: %w (is `ios tunnel start` running?)",
			ErrStaleTunnel, udid, r.tunnelHost, r.tunnelPort, err))
	}
	dev.UserspaceTUN = info.UserspaceTUN
	dev.UserspaceTUNHost = r.tunnelHost
	dev.UserspaceTUNPort = info.UserspaceTUNPort

	// The handshake is the in-process RSD/XPC initializer. Hold the
	// per-device lock so a runwda restart cannot overlap it (🎯T167),
	// and only for the handshake, which ends by handshakeTimeout
	// whatever the tunnel does. Diagnostics (fail, which may query
	// usbmux) run after the lock is released.
	var rsdProvider ios.RsdHandshakeResponse
	var hsErr error
	_ = r.WithDeviceInitializer(udid, func() error {
		rsdProvider, hsErr = rsdHandshakeFn(context.Background(), info.Address, info.RsdPort, dev)
		return hsErr
	})
	if hsErr != nil {
		return ios.DeviceEntry{}, major, fail("Handshake",
			fmt.Errorf("goios: RSD handshake for %s at %s:%d: %w", udid, info.Address, info.RsdPort, hsErr))
	}
	// The device at the far end of the tunnel must be the one asked for.
	// A tunnel registry that hands out the wrong address, or a reused
	// one, would otherwise put another device's services under this UDID
	// and every later operation on it would act on the other device.
	if !sameUDID(rsdProvider.Udid, udid) {
		return ios.DeviceEntry{}, major, fail("Identity", fmt.Errorf(
			"%w: asked for %s, but the device at %s says it is %s",
			ErrIdentityMismatch, udid, info.Address, rsdProvider.Udid))
	}
	enrich := enrichFn
	enriched, err := boundedSetup(context.Background(), &lookups, nil, udid, lookupTimeout, func() (ios.DeviceEntry, error) { return enrich(udid, info.Address, rsdProvider) }, nil)
	if err != nil {
		return ios.DeviceEntry{}, major, fail("Enrich",
			fmt.Errorf("goios: enrich device %s: %w", udid, err))
	}
	enriched.UserspaceTUN = dev.UserspaceTUN
	enriched.UserspaceTUNHost = dev.UserspaceTUNHost
	enriched.UserspaceTUNPort = dev.UserspaceTUNPort
	slog.Info("goios resolve: ok", "udid", udid, "ios_major", major,
		"duration_ms", time.Since(started).Milliseconds())
	return enriched, major, nil
}

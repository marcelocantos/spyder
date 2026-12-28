// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// ensure_session (🎯T118): one verb from device+bundle to a ready
// app-channel session. Deploys if the artifact isn't installed, launches
// with SPYDER_APP_CHANNEL wired, waits for the app's hello handshake,
// and returns the session id. Idempotent when a healthy session already
// exists — that fast path mutates nothing, so it is not reservation-gated;
// only the deploy/launch path goes through authorize().
package mcp

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/goios"
)

// postLaunchSessionWait bounds how long launch_app / deploy_app wait for
// the launched app to dial back and complete the app-channel handshake
// before returning without a session_id (🎯T119/🎯T121). Non-channel apps
// never connect, so this stays short; ensure_session takes the longer,
// explicit wait. Var so tests can shorten it.
var postLaunchSessionWait = 1500 * time.Millisecond

const (
	// defaultEnsureSessionWait / maxEnsureSessionWait bound ensure_session's
	// handshake wait (timeout_ms).
	defaultEnsureSessionWait = 15 * time.Second
	maxEnsureSessionWait     = 90 * time.Second
	// sessionPollInterval paces the handshake polls.
	sessionPollInterval = 25 * time.Millisecond
	// defaultReadyWait is the absolute outer bound for the post-hello
	// state_query readiness wait (ctx). Idle silence for the call itself
	// is progress-aware (appchannel.DefaultIdleSilence + progress beats).
	defaultReadyWait = 3 * time.Minute
)

// ensureSessionResult is the JSON payload returned by ensure_session.
// Deployed/Launched report what this call actually did — both false on
// the idempotent fast path.
type ensureSessionResult struct {
	Device      string `json:"device"`
	BundleID    string `json:"bundle_id"`
	SessionID   string `json:"session_id"`
	ChannelPort int    `json:"channel_port"`
	PID         int    `json:"pid,omitempty"`
	Deployed    bool   `json:"deployed"`
	Launched    bool   `json:"launched"`
}

func (h *Handler) handleEnsureSession(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleEnsureSessionContext(device.WithInteractive(context.Background()), args)
}

func (h *Handler) handleEnsureSessionContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	cancelled := func() *mcpgo.CallToolResult {
		if err := ctx.Err(); err != nil {
			res, _ := toolErr("ensure_session cancelled: %v", err)
			return res
		}
		return nil
	}
	if res := cancelled(); res != nil {
		return res, nil
	}
	if h.appChannel == nil {
		return toolErr("app channel not configured")
	}
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	bundleID := optString(args, "bundle_id")
	path := optString(args, "path")
	if bundleID == "" && path == "" {
		return toolErr("ensure_session: bundle_id or path is required")
	}
	owner := optString(args, "owner")
	env := optStringMap(args, "env")
	wait := defaultEnsureSessionWait
	if ms, ok := args["timeout_ms"].(float64); ok && ms > 0 {
		wait = min(time.Duration(ms)*time.Millisecond, maxEnsureSessionWait)
	}

	if appchannel.IsDialInDevice(dev) {
		// A dial-in app connects on its own; spyder cannot install or
		// launch onto a peer it knows only by network identity.
		if bundleID == "" {
			return toolErr("ensure_session: device %q is a dial-in peer; pass bundle_id", dev)
		}
		s, res := h.resolveSession(map[string]any{"device": dev, "bundle_id": bundleID})
		if res != nil {
			return toolErr("ensure_session: %s is a dial-in peer: spyder cannot launch onto it, so the app must connect on its own (%s)", dev, toolResultText(res))
		}
		h.muteTakenDialIn(s) // taking the session is the start of a lab run
		return toolJSON(ensureSessionResult{Device: dev, BundleID: bundleID, SessionID: s.ID})
	}
	h.mu.Lock()
	adapter, platform, id, err := h.resolveArgs(args, dev)
	if err != nil {
		h.mu.Unlock()
		return toolErr("%v", err)
	}
	if bundleID == "" {
		bundleID, err = deriveBundleID(platform, path)
		if err != nil {
			h.mu.Unlock()
			return toolErr("ensure_session: cannot derive bundle_id from %q: %v — pass bundle_id explicitly", path, err)
		}
	}
	h.mu.Unlock()

	key := appchannel.AppKey{DeviceID: id, BundleID: bundleID}

	// With a path, the build on the device must be that build. An
	// installed bundle id alone says nothing about which build it is
	// (🎯T234): only an unchanged artifact this daemon installed counts.
	fresh := path == "" || h.artifacts.current(id, bundleID, path)

	// Fast path: a healthy session of the right build already exists —
	// return it untouched.
	if s, ok := h.waitForChannelSessionContext(ctx, key, time.Time{}, 0); ok && !fresh {
		// The session belongs to another build; the install below
		// replaces it.
		_ = s.Close()
	} else if ok {
		pingEnded := goios.LifecyclePhase(ctx, "ensure.healthy_ping", "device_id", id)
		healthy := sessionHealthy(ctx, s)
		if healthy {
			pingEnded(nil)
		} else {
			pingEnded(errors.New("existing channel unhealthy"))
		}
		if healthy {
			return toolJSON(ensureSessionResult{
				Device:      dev,
				BundleID:    bundleID,
				SessionID:   s.ID,
				ChannelPort: s.Port,
			})
		}
		if res := cancelled(); res != nil {
			return res, nil
		}
		// Wedged session (open TCP conn, unresponsive app) — drop it so
		// the relaunch below forms a fresh one.
		_ = s.Close()
	}

	deployed, launched := false, false
	var pid int
	errRes := func() *mcpgo.CallToolResult {
		h.mu.Lock()
		authorized := h.authorize(dev, owner)
		h.mu.Unlock()
		if authorized != nil {
			return authorized
		}
		if res := cancelled(); res != nil {
			return res
		}
		if path != "" {
			vpath, verr := validateAppPath(path)
			if verr != nil {
				res, _ := toolErr("ensure_session: %v", verr)
				return res
			}
			installed := false
			if apps, listErr := device.ListAppsContext(ctx, adapter, id); listErr == nil {
				for _, app := range apps {
					if app.BundleID == bundleID {
						installed = true
						break
					}
				}
			}
			if res := cancelled(); res != nil {
				return res
			}
			if !installed || !fresh {
				if _, ierr := h.installOn(ctx, &installArgs{Adapter: adapter, ID: id, Path: vpath, BundleID: bundleID}); ierr != nil {
					res, _ := toolErr("ensure_session: install %s on %s: %v", filepath.Base(vpath), dev, ierr)
					return res
				}
				deployed = true
			}
		}
		if res := cancelled(); res != nil {
			return res
		}
		// A running instance can't adopt the channel env after the fact —
		// soft-quit then hard-terminate so the relaunch picks up SPYDER_APP_CHANNEL.
		if p, perr := device.AppPIDContext(ctx, adapter, id, bundleID); perr == nil && p > 0 {
			if res := cancelled(); res != nil {
				return res
			}
			h.softQuitRunningAppContext(ctx, id, bundleID)
			_ = h.waitUntilNotRunningContext(ctx, adapter, id, bundleID, 2*time.Second)
			if res := cancelled(); res != nil {
				return res
			}
			if terr := device.TerminateAppContext(ctx, adapter, id, bundleID); terr != nil && !isNotRunningError(terr) {
				res, _ := toolErr("ensure_session: terminate %s on %s: %v", bundleID, dev, terr)
				return res
			}
			// 🎯T176: a CoreDevice terminate returns before the process has
			// exited, and an immediate relaunch is rejected (10004). Let the
			// old instance go first; LaunchApp also retries that rejection.
			_ = h.waitUntilNotRunningContext(ctx, adapter, id, bundleID, 3*time.Second)
		}
		if res := cancelled(); res != nil {
			return res
		}
		var eerr error
		env, eerr = h.ensureAppChannelEnv(ctx, env, platform, id, bundleID)
		if eerr != nil {
			res, _ := toolErr("ensure_session: %v", eerr)
			return res
		}
		if res := cancelled(); res != nil {
			return res
		}
		claim := h.claimLaunch(ctx, adapter, id, bundleID)
		ctx := claim.ctx
		launchEnded := goios.LifecyclePhase(ctx, "ensure.launch", "device_id", id)
		grantPlayerPermissions(ctx, adapter, id, bundleID)
		claim.readBefore(ctx)
		lerr := device.LaunchAppContext(ctx, adapter, id, bundleID, env)
		launchEnded(lerr)
		if lerr != nil {
			res, _ := toolErr("ensure_session: launch %s on %s: %v", bundleID, dev, lerr)
			return res
		}
		launched = true
		claim.launched()
		var perr error
		pid, perr = waitForAppPIDContext(ctx, adapter, id, bundleID, 3*time.Second)
		if perr != nil {
			res, _ := toolErr("ensure_session: verify pid for %s on %s: %v", bundleID, dev, perr)
			return res
		}
		return nil
	}()
	if errRes != nil {
		return errRes, nil
	}

	channelEnded := goios.LifecyclePhase(ctx, "ensure.channel_hello", "device_id", id)
	s, ok := h.waitForChannelSessionContext(ctx, key, time.Time{}, wait)
	if ok {
		channelEnded(nil)
	} else {
		channelEnded(errors.New("channel unavailable"))
	}
	if !ok {
		if res := cancelled(); res != nil {
			return res, nil
		}
		return toolErr("ensure_session: %s launched on %s (pid %d) but no app-channel session formed within %s — the app may not support SPYDER_APP_CHANNEL; check app_channel_list()", bundleID, dev, pid, wait)
	}
	// After hello, wait until the app can answer a main-thread slice.
	// Channel connect ≠ main pump free (Unity cold load).
	readyEnded := goios.LifecyclePhase(ctx, "ensure.channel_ready", "device_id", id)
	ready := waitForSessionReady(ctx, s, defaultReadyWait)
	if ready {
		readyEnded(nil)
	} else {
		readyEnded(errors.New("channel not ready"))
	}
	if !ready {
		if res := cancelled(); res != nil {
			return res, nil
		}
		return toolErr("ensure_session: session %s formed but app never answered state_query within %s (main thread stalled?)", s.ID, defaultReadyWait)
	}
	return toolJSON(ensureSessionResult{
		Device:      dev,
		BundleID:    bundleID,
		SessionID:   s.ID,
		ChannelPort: s.Port,
		PID:         pid,
		Deployed:    deployed,
		Launched:    launched,
	})
}

// waitForChannelSession polls the keyed listener for (device, bundle)
// until a handshaken session newer than after appears or timeout elapses.
// A zero after accepts any session; timeout 0 means
// a single check. Returns immediately when no keyed listener exists — no
// listener means the launch never wired SPYDER_APP_CHANNEL, so nothing
// can ever connect.
func (h *Handler) waitForChannelSession(key appchannel.AppKey, after time.Time, timeout time.Duration) (*appchannel.Session, bool) {
	return h.waitForChannelSessionContext(context.Background(), key, after, timeout)
}

func (h *Handler) waitForChannelSessionContext(ctx context.Context, key appchannel.AppKey, after time.Time, timeout time.Duration) (*appchannel.Session, bool) {
	if h.appChannel == nil {
		return nil, false
	}
	l, ok := h.appChannel.LookupKeyed(key)
	if !ok {
		return nil, false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(sessionPollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return nil, false
		}
		if sessions := l.Sessions(); len(sessions) > 0 {
			// Most recent fresh session — a predecessor may still be draining.
			for i := len(sessions) - 1; i >= 0; i-- {
				if after.IsZero() || !sessions[i].StartedAt.Before(after) {
					return sessions[i], true
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-timer.C:
			return nil, false
		case <-ticker.C:
		}
	}
}

// sessionHealthy verifies the app still answers on the channel. The
// point is to detect a dead peer behind an open TCP connection, not
// capability — an app that doesn't advertise ping counts as healthy.
func sessionHealthy(ctx context.Context, s *appchannel.Session) bool {
	_, err := s.Call(ctx, appchannel.MethodPing, nil, 2*time.Second)
	if err == nil {
		return true
	}
	var rpcErr *appchannel.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == appchannel.ErrCodeUnsupported {
		return true
	}
	return false
}

// waitForSessionReady waits for one successful state_query after hello.
// Uses progress-aware Call (idle silence, not wall-clock from t0) with an
// absolute outer bound on ctx. Kit progress heartbeats keep the call alive
// while main work is queued; true silence fails after DefaultIdleSilence.
func waitForSessionReady(parent context.Context, s *appchannel.Session, absolute time.Duration) bool {
	if s == nil || absolute <= 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, absolute)
	defer cancel()
	_, err := s.Call(ctx, appchannel.MethodStateQuery,
		map[string]string{"slice": "session"}, 0)
	if err == nil {
		return true
	}
	var rpcErr *appchannel.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == appchannel.ErrCodeUnsupported {
		return true
	}
	return false
}

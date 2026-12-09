// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/simlease"
	"github.com/marcelocantos/spyder/internal/vdevidle"
)

// Idle halt (🎯T308): spyder halts emulators and simulators that nobody
// uses but that still consume the host. internal/vdevidle does the
// watching; this file supplies spyder's own use signals (verbs,
// reservations, leases, boot records), the halt itself, and the
// announcement.

// Environment overrides for the daemon.
const (
	// idleHaltEnv set to "off" (or "0", "false") records but never halts.
	idleHaltEnv = "SPYDER_IDLE_HALT"
	// idleHaltAfterEnv overrides vdevidle.DefaultIdleAfter ("45m").
	idleHaltAfterEnv = "SPYDER_IDLE_HALT_AFTER"
	// loadmonURLEnv overrides where loadmon is read for host pressure.
	loadmonURLEnv     = "SPYDER_LOADMON_URL"
	defaultLoadmonURL = "http://127.0.0.1:18746"
	// haltExitWait is how long a halt waits for the process to go.
	haltExitWait = 30 * time.Second
)

// vdevUse remembers the last verb that named each device.
type vdevUse struct {
	mu   sync.Mutex
	last map[string]vdevUseMark // by upper-case id, serial, UDID or AVD name
}

type vdevUseMark struct {
	at   time.Time
	verb string
}

func (u *vdevUse) note(ref, verb string, now time.Time) {
	if ref == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.last == nil {
		u.last = map[string]vdevUseMark{}
	}
	u.last[strings.ToUpper(ref)] = vdevUseMark{at: now, verb: verb}
}

func (u *vdevUse) get(refs ...string) (vdevUseMark, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var best vdevUseMark
	found := false
	for _, r := range refs {
		if r == "" {
			continue
		}
		if m, ok := u.last[strings.ToUpper(r)]; ok && m.at.After(best.at) {
			best, found = m, true
		}
	}
	return best, found
}

// noteVdevUse records that a verb named a device. beforeVerb calls it.
func (h *Handler) noteVdevUse(verb string, args map[string]any) {
	now := time.Now()
	for _, key := range []string{"device", "serial", "udid", "name"} {
		v := optString(args, key)
		if v == "" || (key == "name" && !strings.HasPrefix(verb, "emu_") && !strings.HasPrefix(verb, "sim_")) {
			continue
		}
		h.vdevUse.note(v, verb, now)
		if id := h.deviceIDForRef(v); id != v {
			h.vdevUse.note(id, verb, now)
		}
	}
}

// IdleHaltConfig is the daemon's idle-halt configuration.
func IdleHaltConfig() vdevidle.Config {
	cfg := vdevidle.Config{
		KeepPath:  filepath.Join(paths.Base(), "idle-keep.json"),
		AuditPath: filepath.Join(paths.Base(), "idle-halts.jsonl"),
	}
	switch strings.ToLower(os.Getenv(idleHaltEnv)) {
	case "off", "0", "false", "no":
		cfg.Disabled = true
	}
	if v := os.Getenv(idleHaltAfterEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.IdleAfter = d
		} else {
			slog.Warn("idle halt: ignoring bad "+idleHaltAfterEnv, "value", v)
		}
	}
	return cfg
}

// StartIdleHalt runs the idle-halt watcher until ctx ends.
func (h *Handler) StartIdleHalt(ctx context.Context) {
	url := os.Getenv(loadmonURLEnv)
	if url == "" {
		url = defaultLoadmonURL
	}
	w := h.NewIdleHaltWatcher(IdleHaltConfig(), vdevidle.SystemHost(url), nil, nil)
	w.Run(ctx)
}

// NewIdleHaltWatcher builds a watcher with spyder's hooks and attaches
// it for the idle_halt verb. only, when set, limits it to those devices
// (live tests); now nil means time.Now.
func (h *Handler) NewIdleHaltWatcher(cfg vdevidle.Config, host vdevidle.Host, only func(vdevidle.Device) bool, now func() time.Time) *vdevidle.Watcher {
	w := vdevidle.New(cfg, host, vdevidle.Hooks{
		LastUse:   h.vdevLastUse,
		Exempt:    h.vdevExempt,
		Halt:      h.haltVdev,
		StartedBy: h.vdevStartedBy,
		OnHalt:    h.announceHalt,
		Only:      only,
		// spyder's own adb and simctl children (battery samples, log
		// captures) are not someone using the device.
		Self: os.Getpid(),
	}, now)
	h.mu.Lock()
	h.idleHalt = w
	h.mu.Unlock()
	return w
}

func (h *Handler) simLeaseManager() *simlease.Manager {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.simLeases
}

// vdevLastUse is the latest spyder-side use: a verb naming the device, a
// reservation on it (use now), or the emulator's boot.
func (h *Handler) vdevLastUse(d vdevidle.Device) (time.Time, string) {
	var at time.Time
	why := ""
	if m, ok := h.vdevUse.get(d.ID, d.Name, d.PIDKey()); ok {
		at, why = m.at, "spyder verb "+m.verb
	}
	if h.reservations != nil {
		for _, r := range h.reservations.List() {
			id := h.deviceIDForRef(r.Device)
			for _, ref := range []string{r.Device, id} {
				if ref != "" && (strings.EqualFold(ref, d.ID) || strings.EqualFold(ref, d.Name)) {
					return time.Now(), "reserved by " + r.Owner
				}
			}
		}
	}
	if m := h.simLeaseManager(); m != nil && d.Kind == vdevidle.KindEmulator {
		if rec, ok := m.BootRecord(d.Name); ok && rec.AcquiredAt.After(at) {
			at, why = rec.AcquiredAt, "emu_boot by "+rec.Owner
		}
	}
	return at, why
}

// vdevExempt leaves a leased simulator to the lease book, whose expiry
// (renewed by activity) ends it.
func (h *Handler) vdevExempt(d vdevidle.Device) string {
	if d.Kind != vdevidle.KindSimulator {
		return ""
	}
	if m := h.simLeaseManager(); m != nil {
		if l, ok := m.ActiveLease(d.ID); ok {
			return fmt.Sprintf("simulator lease %s held by %s until %s", l.ID, l.Owner, l.ExpiresAt.Format(time.RFC3339))
		}
	}
	return ""
}

// vdevStartedBy says who started the device, from its boot record or
// lease provenance (🎯T307).
func (h *Handler) vdevStartedBy(d vdevidle.Device) string {
	m := h.simLeaseManager()
	if m == nil {
		return ""
	}
	if d.Kind == vdevidle.KindEmulator {
		if rec, ok := m.BootRecord(d.Name); ok {
			s := "emu_boot by " + rec.Owner
			if r := rec.Requester; r != nil {
				s += fmt.Sprintf(" (%s pid %d", r.Name, r.PID)
				if r.T3ThreadID != "" {
					s += ", T3 thread " + r.T3ThreadID
				}
				s += ")"
			}
			return s + " at " + rec.AcquiredAt.Format(time.RFC3339)
		}
		return "not started through spyder"
	}
	if p, ok := m.ProvenanceOf(d.ID); ok {
		switch {
		case p.LastLeasedBy != nil:
			return "last leased by " + p.LastLeasedBy.Owner
		case p.CreatedFor != nil:
			return "created by spyder for " + p.CreatedFor.Owner
		}
	}
	return "not started through spyder"
}

// haltVdev stops an emulator (adb emu kill, else SIGTERM to qemu) or
// shuts a simulator down, and waits for its process to exit.
func (h *Handler) haltVdev(ctx context.Context, d vdevidle.Device) error {
	switch d.Kind {
	case vdevidle.KindEmulator:
		var killErr error
		if strings.HasPrefix(d.ID, "emulator-") {
			killErr = h.emuOps().shutdown(d.ID)
		} else {
			killErr = errors.New("serial unknown")
		}
		if killErr != nil || !waitExit(ctx, d.PID, haltExitWait) {
			if err := syscall.Kill(d.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
				return fmt.Errorf("emu kill: %v; SIGTERM %d: %w", killErr, d.PID, err)
			}
			if !waitExit(ctx, d.PID, haltExitWait) {
				return fmt.Errorf("emulator pid %d did not exit after SIGTERM", d.PID)
			}
		}
		if m := h.simLeaseManager(); m != nil {
			m.ForgetEmulator(d.Name)
		}
		return nil
	case vdevidle.KindSimulator:
		out, err := exec.CommandContext(ctx, "xcrun", "simctl", "shutdown", d.ID).CombinedOutput()
		if err != nil && !strings.Contains(string(out), "current state: Shutdown") {
			return fmt.Errorf("simctl shutdown %s: %v: %s", d.ID, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	return fmt.Errorf("unknown device kind %q", d.Kind)
}

// waitExit polls until pid is gone or wait passes.
func waitExit(ctx context.Context, pid int, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// announceHalt publishes vdev.halted.
func (h *Handler) announceHalt(hl vdevidle.Halt) {
	state := "halted"
	if hl.Error != "" {
		state = "halt_failed"
	}
	h.publishNotification(notify.Event{Event: "vdev.halted", Device: hl.Device.Name, DeviceID: hl.Device.ID, Data: map[string]string{
		"kind": hl.Device.Kind, "state": state, "reason": hl.Reason, "idle_for": hl.IdleFor,
		"last_use": hl.LastUseBy, "started_by": hl.StartedBy, "cpu_cores": strconv.FormatFloat(hl.CPU, 'f', 2, 64),
		"rss_mb": strconv.FormatInt(hl.RSSMB, 10), "pressure": hl.Pressure, "error": hl.Error,
	}})
}

// handleIdleHalt reports the watcher's picture, or sets or drops a
// keep-alive.
func (h *Handler) handleIdleHalt(args map[string]any) (*mcpgo.CallToolResult, error) {
	h.mu.Lock()
	w := h.idleHalt
	h.mu.Unlock()
	if w == nil {
		return toolErr("idle halt is not running on this server")
	}
	action := optString(args, "action")
	dev := optString(args, "device")
	switch action {
	case "", "status":
		return toolJSON(w.Status())
	case "keep":
		if dev == "" {
			return toolErr("idle_halt keep needs device (serial, UDID, AVD or simulator name)")
		}
		k := vdevidle.Keep{Device: dev, Reason: optString(args, "reason"), Owner: optString(args, "owner")}
		switch d := optString(args, "for"); d {
		case "", "forever":
		default:
			dur, err := time.ParseDuration(d)
			if err != nil || dur <= 0 {
				return toolErr("idle_halt keep: for=%q is not a duration (\"2h\") or \"forever\"", d)
			}
			k.Until = time.Now().Add(dur)
		}
		if err := w.SetKeep(k); err != nil {
			return toolErr("idle_halt keep: %v", err)
		}
		return toolJSON(w.Status())
	case "unkeep":
		found, err := w.DropKeep(dev)
		if err != nil {
			return toolErr("idle_halt unkeep: %v", err)
		}
		if !found {
			return toolErr("idle_halt unkeep: no keep-alive on %q", dev)
		}
		return toolJSON(w.Status())
	}
	return toolErr("idle_halt: unknown action %q (status, keep or unkeep)", action)
}

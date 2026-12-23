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

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/simlease"
	"github.com/marcelocantos/spyder/internal/streamrelay"
	"github.com/marcelocantos/spyder/internal/vdevidle"
)

// Idle halt (🎯T308): spyder halts emulators and simulators that nobody
// uses but that still consume the host. internal/vdevidle does the
// watching; this file supplies spyder's own use signals (verbs,
// app-channel calls, reservations, leases, boot records, stream
// sessions), the halt itself, and the announcement: a log line, the
// vdev.halted event, and a message to the T3 thread that started the
// device.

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
		h.vdevUse.note(v, "spyder verb "+verb, now)
		if id := h.deviceIDForRef(v); id != v {
			h.vdevUse.note(id, "spyder verb "+verb, now)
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
		Peers:     h.vdevPeers,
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
		at, why = m.at, m.verb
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
	if why := h.streamOnDevice(d); why != "" {
		return time.Now(), why
	}
	return at, why
}

// streamSessions lists the relay's live player↔server sessions.
func (h *Handler) streamSessions() []streamrelay.SessionInfo {
	r, ok := h.streamRelay.(interface {
		Sessions() []streamrelay.SessionInfo
	})
	if !ok {
		return nil
	}
	return r.Sessions()
}

// vdevPeers is every connection of a live stream session. The watcher
// finds which device's process tree holds each one: the game serving
// from a simulator, or a player running on an emulator.
func (h *Handler) vdevPeers() []vdevidle.Peer {
	var peers []vdevidle.Peer
	for _, s := range h.streamSessions() {
		why := fmt.Sprintf("stream session %s (%s)", s.ID, s.ServerName)
		for _, addr := range []string{s.ServerRemote, s.WireRemote, s.PlayerRemote} {
			if addr != "" {
				peers = append(peers, vdevidle.Peer{Addr: addr, Why: why})
			}
		}
	}
	return peers
}

// streamOnDevice catches what vdevPeers cannot: a game on an emulator
// reaches the relay through adb reverse, so its connection belongs to
// adb, not the emulator. When an app on d has an app-channel session
// whose name is the stream server's, a player watching that server is
// using d.
func (h *Handler) streamOnDevice(d vdevidle.Device) string {
	if h.appChannel == nil {
		return ""
	}
	streams := h.streamSessions()
	if len(streams) == 0 {
		return ""
	}
	for _, s := range h.appChannel.Sessions() {
		l, hello := s.Listener(), s.HelloInfo()
		// A dial-in session's hello is the app's word, not a device fact:
		// it never keeps a simulator or emulator awake.
		if l == nil || s.DialIn || hello == nil || hello.AppName == "" {
			continue
		}
		if !strings.EqualFold(l.Key.DeviceID, d.ID) && !strings.EqualFold(l.Key.DeviceID, d.Name) {
			continue
		}
		for _, st := range streams {
			if strings.EqualFold(st.ServerName, hello.AppName) {
				return fmt.Sprintf("stream session %s (%s) watching its app", st.ID, st.ServerName)
			}
		}
	}
	return ""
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
	guard := func(ctx context.Context) error {
		if d.Kind == vdevidle.KindEmulator && strings.HasPrefix(d.ID, "emulator-") && device.Operation(ctx) == "emulator shutdown" && h.emuOps().avdName(d.ID) != d.Name {
			return errors.New("emulator serial changed")
		}
		return vdevidle.CheckHalt(ctx, d)
	}
	return device.Mutate(device.WithUnattended(ctx), d.ID, "shutdown", guard, func(ctx context.Context) (device.Staged, error) {
		return device.Staged{}, h.shutdownVdev(ctx, d)
	})
}
func (h *Handler) shutdownVdev(ctx context.Context, d vdevidle.Device) error {
	switch d.Kind {
	case vdevidle.KindEmulator:
		var killErr error
		if strings.HasPrefix(d.ID, "emulator-") {
			killErr = device.ShutdownEmulator(ctx, d.ID)
		} else {
			killErr = errors.New("serial unknown")
		}
		if killErr != nil || !waitExit(ctx, d.PID, haltExitWait) {
			if err := device.StopEmulatorProcess(ctx, d.ID, d.PID); err != nil && !errors.Is(err, syscall.ESRCH) {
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
		err := device.ShutdownSimulator(ctx, d.ID)
		if err != nil && !strings.Contains(err.Error(), "current state: Shutdown") {
			return err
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

// announceHalt publishes vdev.halted and tells the T3 thread that
// started the device, when one is known.
func (h *Handler) announceHalt(hl vdevidle.Halt) {
	state := "halted"
	if hl.Error != "" {
		state = "halt_failed"
	}
	thread := h.vdevStarterThread(hl.Device)
	h.publishNotification(notify.Event{Event: "vdev.halted", Device: hl.Device.Name, DeviceID: hl.Device.ID, Data: map[string]string{
		"kind": hl.Device.Kind, "state": state, "reason": hl.Reason, "idle_for": hl.IdleFor,
		"last_use": hl.LastUseBy, "started_by": hl.StartedBy, "cpu_cores": strconv.FormatFloat(hl.CPU, 'f', 2, 64),
		"rss_mb": strconv.FormatInt(hl.RSSMB, 10), "mem_mb": strconv.FormatInt(hl.MemMB, 10),
		"pressure": hl.Pressure, "error": hl.Error, "t3_thread": thread,
	}})
	if thread != "" && hl.Error == "" {
		msg := haltNotice(hl)
		go func() {
			if err := t3ThreadSend(thread, msg); err != nil {
				slog.Warn("idle halt: telling the thread that started the device failed", "thread", thread, "device", hl.Device.ID, "error", err)
			}
		}()
	}
}

// vdevStarterThread is the T3 thread that booted the emulator or leased
// the simulator (🎯T307), or "".
func (h *Handler) vdevStarterThread(d vdevidle.Device) string {
	m := h.simLeaseManager()
	if m == nil {
		return ""
	}
	if d.Kind == vdevidle.KindEmulator {
		if rec, ok := m.BootRecord(d.Name); ok && rec.Requester != nil {
			return rec.Requester.T3ThreadID
		}
		return ""
	}
	if p, ok := m.ProvenanceOf(d.ID); ok {
		for _, party := range []*simlease.Party{p.LastLeasedBy, p.CreatedFor} {
			if party != nil && party.Requester != nil && party.Requester.T3ThreadID != "" {
				return party.Requester.T3ThreadID
			}
		}
	}
	return ""
}

// haltNotice is the message the starting thread receives.
func haltNotice(hl vdevidle.Halt) string {
	what := hl.Device.Name
	if hl.Device.ID != "" && hl.Device.ID != hl.Device.Name {
		what += " (" + hl.Device.ID + ")"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "spyder halted idle %s %s: %s.", hl.Device.Kind, what, hl.Reason)
	switch {
	case hl.LastUseBy != "" && !hl.LastUse.IsZero():
		fmt.Fprintf(&b, " Last use: %s at %s.", hl.LastUseBy, hl.LastUse.Format(time.RFC3339))
	case hl.LastUseBy != "":
		fmt.Fprintf(&b, " Last use: %s.", hl.LastUseBy)
	}
	if hl.Pressure != "" {
		fmt.Fprintf(&b, " Host under pressure (%s).", hl.Pressure)
	}
	if hl.StartedBy != "" {
		fmt.Fprintf(&b, " Started by %s.", hl.StartedBy)
	}
	fmt.Fprintf(&b, " Boot it again when you need it; to keep it up while idle, run `spyder idle-halt keep %s --for 2h`.", hl.Device.PIDKey())
	return b.String()
}

// t3ThreadSend posts msg to a T3 Code thread with `t3 thread send`. A
// variable so tests can capture it.
var t3ThreadSend = func(thread, msg string) error {
	cli := t3CLI()
	if cli == "" {
		return errors.New("t3 command not found")
	}
	// The id is a command-line word: one starting with a dash would be
	// read as an option.
	if !validT3Thread(thread) {
		return fmt.Errorf("t3 thread send: %q is not a thread id", truncateRunes(thread, 80))
	}
	ctx, cancel := context.WithTimeout(context.Background(), t3SendTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, "thread", "send", thread, msg)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("t3 thread send: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// validT3Thread reports whether s has the shape of a T3 thread id:
// letters, digits and the punctuation ids carry (mcp:ae7f…-…), not
// starting with a dash.
func validT3Thread(s string) bool {
	if s == "" || len(s) > 200 || s[0] == '-' {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == ':', c == '.':
		default:
			return false
		}
	}
	return true
}

// t3SendTimeout bounds one `t3 thread send`.
const t3SendTimeout = 60 * time.Second

// t3CLI finds the t3 command: T3CODE_CLI_PATH, then PATH, then T3
// Code's default install (launchd gives the daemon neither of the first
// two).
func t3CLI() string {
	if p := os.Getenv("T3CODE_CLI_PATH"); p != "" {
		return p
	}
	if p, err := exec.LookPath("t3"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".t3", "bin", "t3")
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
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

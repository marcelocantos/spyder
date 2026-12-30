// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/lanprobe"
	"github.com/marcelocantos/spyder/internal/notify"
	"github.com/marcelocantos/spyder/internal/sever"
)

// LAN reachability monitoring (🎯T260). Every lanProbeInterval the daemon
// probes each USB-attached Android device in both directions and settles
// the result in h.lan; device rows and device_state show it, and a
// settled change publishes lan.reachability.

// lanProbeInterval is how often each Android device is probed.
const lanProbeInterval = time.Minute

// lanFresh is how long a probe result is shown on device rows.
const lanFresh = 3 * lanProbeInterval

// lanProbeParallel bounds concurrent device probes.
const lanProbeParallel = 3

// wifiReconnectWait is how long wifi_reconnect waits for Wi-Fi to have
// an address again.
// It allows for a phone reached only over Wi-Fi: wireless debugging has
// to come back on and be found again.
const wifiReconnectWait = 45 * time.Second

// lanState is the daemon's LAN probe machinery. Nil until
// StartLANProbe opens the beacon listener.
type lanState struct {
	monitor *lanprobe.Monitor
	prober  *lanprobe.Prober
	// probeMu serialises probes of one device: a manual lan_check or
	// wifi_reconnect must not interleave with the background tick.
	probeMu sync.Map // device id → *sync.Mutex
	// submit sends wifi_reconnect's one write.
	submit func(ctx context.Context, serial, script string) (stdout []byte, notSent bool, err error)
}

func (l *lanState) deviceLock(id string) *sync.Mutex {
	m, _ := l.probeMu.LoadOrStore(id, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// selectAttachment picks the way to a device now. A test replaces it.
var selectAttachment = adbserver.Select

// reconnectAdb is run for a reconnect's reads and for the probe after it.
// A phone reached only over Wi-Fi comes back on another port, under
// another transport, so each read picks the attachment afresh and lifts
// any delay on connecting.
func reconnectAdb(run lanprobe.Adb) lanprobe.Adb {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) < 3 || args[0] != "-s" || device.Unattended(ctx) {
			return run(ctx, args...)
		}
		id := args[1]
		out, err := run(ctx, append(selectAttachment(ctx, id), args[2:]...)...)
		if err != nil {
			adbserver.Resume(id)
		}
		return out, err
	}
}

// runAdbLAN runs adb under ctx in its own process group so a deadline
// reaps the child.
func runAdbLAN(ctx context.Context, args ...string) ([]byte, error) {
	if device.Unattended(ctx) {
		return nil, device.ErrOutsideStage
	}
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "adb", args...)
	cmd.Stdout = &out
	cmd.Stderr = &errb
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return out.Bytes(), fmt.Errorf("%w: %s", err, msg)
		}
		return out.Bytes(), err
	}
	return out.Bytes(), nil
}

// StartLANProbe opens the beacon listener and probes Android devices
// every lanProbeInterval until ctx ends.
func (h *Handler) StartLANProbe(ctx context.Context) {
	if h == nil {
		return
	}
	b, err := lanprobe.ListenBeacon()
	if err != nil {
		slog.Warn("lan: beacon listener unavailable; LAN reachability disabled", "error", err)
		return
	}
	defer b.Close()
	h.setLAN(&lanState{
		monitor: lanprobe.NewMonitor(),
		prober:  &lanprobe.Prober{Adb: runAdbLAN, Beacon: b},
		submit:  device.SubmitWiFiBounce,
	})
	slog.Info("lan: reachability probe started", "beacon_port", b.Port(), "interval", lanProbeInterval)

	t := time.NewTicker(lanProbeInterval)
	defer t.Stop()
	for {
		h.probeLANOnce(ctx, "")
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SetLANProberForTest installs a LAN prober without the background loop.
// The reconnect's write goes to the prober's adb too.
func (h *Handler) SetLANProberForTest(p *lanprobe.Prober) {
	read := reconnectAdb(p.Adb)
	h.setLAN(&lanState{monitor: lanprobe.NewMonitor(), prober: p,
		submit: func(ctx context.Context, serial, script string) ([]byte, bool, error) {
			out, err := read(ctx, "-s", serial, "shell", script)
			return out, false, err
		}})
}

func (h *Handler) setLAN(l *lanState) {
	h.lanMu.Lock()
	h.lan = l
	h.lanMu.Unlock()
}

func (h *Handler) lanState() *lanState {
	h.lanMu.Lock()
	defer h.lanMu.Unlock()
	return h.lan
}

// lanTargets lists the Android devices to probe: USB-attached and
// online, not emulators. only, when set, restricts it to one id.
func (h *Handler) lanTargets(only string) []device.Info {
	h.mu.Lock()
	android := h.android
	h.mu.Unlock()
	if android == nil {
		return nil
	}
	infos, err := listWiredAndroid(android)
	if err != nil {
		slog.Warn("lan: android list failed", "error", err)
		return nil
	}
	var out []device.Info
	for _, d := range infos {
		if only != "" && d.UUID != only {
			continue
		}
		if d.WirelessADB || strings.HasPrefix(d.UUID, "emulator-") || d.Model == "" {
			// Emulators have no Wi-Fi of their own; an empty model means
			// adb lists the device as unauthorized or offline.
			continue
		}
		out = append(out, d)
	}
	return out
}

// probeLANOnce probes the target devices and records the results. It
// returns each probed device's status.
func (h *Handler) probeLANOnce(ctx context.Context, only string) map[string]lanprobe.Status {
	l := h.lanState()
	if l == nil {
		return nil
	}
	targets := h.lanTargets(only)
	results := map[string]lanprobe.Status{}
	var mu sync.Mutex
	sem := make(chan struct{}, lanProbeParallel)
	var wg sync.WaitGroup
	for _, d := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(d device.Info) {
			defer wg.Done()
			defer func() { <-sem }()
			st := h.probeLANDevice(ctx, l, l.prober, d.UUID, false)
			mu.Lock()
			results[d.UUID] = st
			mu.Unlock()
		}(d)
	}
	wg.Wait()
	return results
}

// probeLANDevice probes one device with p and records the result. force
// skips the two-probe confirmation, for use right after a reconnect.
func (h *Handler) probeLANDevice(ctx context.Context, l *lanState, p *lanprobe.Prober, id string, force bool) lanprobe.Status {
	lock := l.deviceLock(id)
	lock.Lock()
	defer lock.Unlock()

	obs := p.ProbeAndroid(ctx, id, l.monitor.PlayerCursor(id))
	now := time.Now()
	var ch lanprobe.Change
	var changed bool
	if force {
		ch, changed = l.monitor.Set(id, obs, now)
	} else {
		ch, changed = l.monitor.Observe(id, obs, now)
	}
	if changed {
		h.reportLANChange(ch)
	}
	st, _ := l.monitor.Get(id, now, lanFresh)
	return st
}

// reportLANChange logs and publishes a settled change. A first sighting
// in the ok state is not news.
func (h *Handler) reportLANChange(ch lanprobe.Change) {
	if ch.From.State == "" && ch.To.State == lanprobe.StateOK {
		return
	}
	data := map[string]string{
		"from":        ch.From.State,
		"state":       ch.To.State,
		"to_device":   ch.To.ToDevice,
		"from_device": ch.To.FromDevice,
		"detail":      ch.To.Detail,
	}
	if w := ch.To.WiFi; w != nil {
		data["ssid"], data["bssid"], data["band"] = w.SSID, w.BSSID, w.Band
		data["frequency_mhz"], data["rssi"], data["ip"] = strconv.Itoa(w.FrequencyMHz), strconv.Itoa(w.RSSI), w.IP
	}
	if w := ch.From.WiFi; w != nil {
		data["prev_bssid"], data["prev_band"] = w.BSSID, w.Band
		data["prev_frequency_mhz"], data["prev_rssi"] = strconv.Itoa(w.FrequencyMHz), strconv.Itoa(w.RSSI)
	}
	slog.Info("lan: reachability changed", "device", ch.DeviceID, "from", ch.From.State, "state", ch.To.State,
		"bssid", data["bssid"], "band", data["band"], "prev_bssid", data["prev_bssid"], "prev_band", data["prev_band"], "detail", ch.To.Detail)
	h.publishNotification(notify.Event{Event: "lan.reachability", DeviceID: ch.DeviceID, Data: data})
}

// annotateLAN copies each device's fresh LAN status onto its row.
func (h *Handler) annotateLAN(devices []device.Info) {
	l := h.lanState()
	if l == nil {
		return
	}
	now := time.Now()
	for i := range devices {
		if st, ok := l.monitor.Get(devices[i].UUID, now, lanFresh); ok {
			devices[i].LAN = &st
		}
	}
}

// lanStatusFor returns id's fresh LAN status, or nil.
func (h *Handler) lanStatusFor(id string) *lanprobe.Status {
	l := h.lanState()
	if l == nil {
		return nil
	}
	st, ok := l.monitor.Get(id, time.Now(), lanFresh)
	if !ok {
		return nil
	}
	return &st
}

// lanDevice resolves a device argument to an Android serial for the LAN
// verbs.
func (h *Handler) lanDevice(dev string) (string, *mcpgo.CallToolResult) {
	h.mu.Lock()
	_, platform, id, err := h.resolveAdapter(dev)
	h.mu.Unlock()
	if err != nil {
		res, _ := toolErr("%v", err)
		return "", res
	}
	if platform != "android" {
		res, _ := toolErr("unsupported: LAN reachability covers Android devices; %s is %s (iOS: 🎯T260.1)", dev, platform)
		return "", res
	}
	return id, nil
}

// handleLANCheck probes now, one device or every Android device, and
// returns the settled statuses.
func (h *Handler) handleLANCheck(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	l := h.lanState()
	if l == nil {
		return toolErr("LAN reachability is not running in this daemon")
	}
	only := ""
	if dev := optString(args, "device"); dev != "" {
		id, res := h.lanDevice(dev)
		if res != nil {
			return res, nil
		}
		only = id
	}
	results := h.probeLANOnce(ctx, only)
	if only != "" && len(results) == 0 {
		return toolErr("%s is not an online USB-attached Android device", optString(args, "device"))
	}
	type row struct {
		Device string `json:"device"`
		Alias  string `json:"alias,omitempty"`
		lanprobe.Status
	}
	rows := make([]row, 0, len(results))
	for id, st := range results {
		r := row{Device: id, Status: st}
		if h.inventory != nil {
			r.Alias = h.inventory.DisplayName(id)
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Device < rows[j].Device })
	return toolJSON(rows)
}

// handleWiFiResume drops the delays on automatic wireless reconnects. It
// needs no reservation and no USB: the phone need not be reachable yet.
func (h *Handler) handleWiFiResume(args map[string]any) (*mcpgo.CallToolResult, error) {
	dev := optString(args, "device")
	id := ""
	if dev != "" {
		var res *mcpgo.CallToolResult
		if id, res = h.lanDevice(dev); res != nil {
			return res, nil
		}
	}
	resumed := adbserver.Resume(id)
	slog.Info("adb: wifi_resume", "device", id, "resumed", resumed)
	out := map[string]any{"resumed": append([]string{}, resumed...)}
	if dev != "" {
		out["device"] = dev
		if why := adbserver.WirelessBlocker(id); why != "" {
			out["blocked"] = why
		}
	}
	return toolJSON(out)
}

// wifiNotTouched turns a refusal made before anything was sent to the
// device into wifi_reconnect's own answer with outcome "refused". It is
// still an error result. A caller that spends something on each bounce can
// tell it from every other error, which may come after the bounce began
// (the dispatch deadline answers while the handler is still running): only
// outcome "refused" says the device's Wi-Fi was left alone.
func wifiNotTouched(dev string, refusal *mcpgo.CallToolResult) *mcpgo.CallToolResult {
	data, err := json.MarshalIndent(map[string]any{"device": dev, "outcome": sever.Refused, "error": toolResultText(refusal)}, "", "  ")
	if err != nil {
		return refusal
	}
	return mcpgo.NewToolResultError(string(data))
}

// handleWiFiReconnect toggles an Android device's Wi-Fi off and on, then
// probes it again. It runs only when asked, and refuses a device another
// owner holds.
func (h *Handler) handleWiFiReconnect(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	dev, err := requireString(args, "device")
	if err != nil {
		return nil, err
	}
	owner := optString(args, "owner")
	if res := h.authorize(dev, owner); res != nil {
		return wifiNotTouched(dev, res), nil
	}
	id, res := h.lanDevice(dev)
	if res != nil {
		return wifiNotTouched(dev, res), nil
	}
	l := h.lanState()
	link := lanprobe.Link{Read: reconnectAdb(runAdbLAN), Submit: device.SubmitWiFiBounce}
	if l != nil && l.prober.Adb != nil {
		link.Read = reconnectAdb(l.prober.Adb)
	}
	if l != nil && l.submit != nil {
		link.Submit = l.submit
	}
	before := h.lanStatusFor(id)
	r := lanprobe.ReconnectAndroid(ctx, link, id, wifiReconnectWait)
	slog.Info("lan: wifi_reconnect", "device", id, "owner", owner, "outcome", r.Outcome, "bssid", r.WiFi.BSSID,
		"error", r.Error, "note", r.Note, "journal", strings.Join(r.Journal, " | "))
	out := map[string]any{"device": dev, "wifi": r.WiFi, "outcome": r.Outcome}
	if before != nil {
		out["before"] = before
	}
	if len(r.Journal) > 0 {
		out["journal"] = r.Journal
	}
	if r.DeviceStartedS != 0 {
		out["device_started_s"] = r.DeviceStartedS
	}
	if r.DeviceOnS != 0 {
		out["device_on_s"] = r.DeviceOnS
	}
	if r.DeviceOnMS != 0 {
		out["device_on_ms"] = r.DeviceOnMS
	}
	if r.Note != "" {
		out["note"] = r.Note
	}
	if r.Error != "" {
		out["error"] = r.Error
		return toolJSON(out)
	}
	if l != nil {
		// The phone may have come back under another transport, so the
		// probe finds its way as the reconnect's reads did, and not by
		// the serial the background probe uses.
		p := *l.prober
		p.Adb = link.Read
		out["after"] = h.probeLANDevice(ctx, l, &p, id, true)
	}
	return toolJSON(out)
}

func listWiredAndroid(android device.Adapter) ([]device.Info, error) {
	if a, ok := android.(*device.AndroidAdapter); ok {
		return a.ListWired()
	}
	return android.List()
}

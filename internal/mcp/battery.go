// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"log/slog"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/battery"
	"github.com/marcelocantos/spyder/internal/device"
)

type batteryHistoryResult struct {
	Since   time.Time        `json:"since"`
	Until   time.Time        `json:"until"`
	BucketS int64            `json:"bucket_s,omitempty"`
	Samples []battery.Sample `json:"samples"`
	Latest  []battery.Sample `json:"latest"`
}

// StartBatterySampler opens the telemetry database if needed and runs
// the connected-device charge sampler until ctx is cancelled (🎯T137).
func (h *Handler) StartBatterySampler(ctx context.Context) {
	if h == nil {
		return
	}
	store, err := h.openTelemetry()
	if err != nil {
		slog.Warn("battery: store unavailable; history disabled", "error", err)
		return
	}
	slog.Info("battery: sampler started",
		"db", store.DB().Path(), "interval", battery.DefaultInterval)
	h.newSampler(store).Run(ctx)
}

func (h *Handler) newSampler(store *battery.Store) *battery.Sampler {
	rec := h.linkRecorder()
	args := battery.SamplerArgs{
		Store:     store,
		List:      h.listMobileDevices,
		State:     h.stateForBattery,
		AfterTick: h.afterBatteryTick,
	}
	if rec != nil {
		args.Link = rec.Link
		args.AfterTick = func(now time.Time, samples []battery.Sample) {
			h.refineLinks(rec, now, samples)
			h.afterBatteryTick(now, samples)
		}
	}
	return battery.NewSampler(args)
}

func (h *Handler) handleBatteryHistory(args map[string]any) (*mcpgo.CallToolResult, error) {
	sampleNow, _ := args["sample"].(bool)
	if sampleNow {
		h.sampleBatteriesOnce()
	}

	until := time.Now().UTC()
	since := until.Add(-24 * time.Hour)
	if v := optString(args, "since"); v != "" {
		t, err := parseTimeArg(v)
		if err != nil {
			return toolErr("since: %v", err)
		}
		since = t.UTC()
	}
	if v := optString(args, "until"); v != "" {
		t, err := parseTimeArg(v)
		if err != nil {
			return toolErr("until: %v", err)
		}
		until = t.UTC()
	}

	var matchID string
	if dev := optString(args, "device"); dev != "" {
		h.mu.Lock()
		_, _, id, err := h.resolveAdapter(dev)
		h.mu.Unlock()
		if err != nil {
			return toolErr("%v", err)
		}
		matchID = id
	}

	h.mu.Lock()
	store := h.batteryStore
	h.mu.Unlock()

	result := batteryHistoryResult{
		Since:   since,
		Until:   until,
		BucketS: optNumber(args, "bucket_s"),
		Samples: []battery.Sample{},
		Latest:  []battery.Sample{},
	}
	if store == nil {
		return toolJSON(result)
	}

	samples, err := store.Query(battery.Query{
		Since:    since,
		Until:    until,
		DeviceID: matchID,
	})
	if err != nil {
		return toolErr("battery history: %v", err)
	}
	// Alias match: the caller may have passed an alias that didn't
	// resolve onto the stored device_id (inventory miss). Also keep
	// samples whose alias equals the original device argument.
	if dev := optString(args, "device"); dev != "" && matchID != "" {
		filtered := samples[:0]
		for _, sm := range samples {
			if sm.DeviceID == matchID || sm.Alias == dev || sm.DeviceID == dev {
				filtered = append(filtered, sm)
			}
		}
		samples = filtered
	}
	result.Latest = battery.Latest(samples)
	if result.BucketS > 0 {
		samples = battery.Downsample(samples, time.Duration(result.BucketS)*time.Second)
	}
	if samples == nil {
		samples = []battery.Sample{}
	}
	if result.Latest == nil {
		result.Latest = []battery.Sample{}
	}
	h.applyBatteryDisplayNames(samples)
	h.applyBatteryDisplayNames(result.Latest)
	result.Samples = samples
	return toolJSON(result)
}

func (h *Handler) applyBatteryDisplayNames(samples []battery.Sample) {
	if h == nil || h.inventory == nil {
		return
	}
	for i := range samples {
		if name := h.inventory.DisplayName(samples[i].DeviceID); name != "" {
			samples[i].Alias = name
		}
	}
}

func (h *Handler) sampleBatteriesOnce() {
	h.mu.Lock()
	store := h.batteryStore
	h.mu.Unlock()
	if store == nil {
		return
	}
	_ = h.newSampler(store).Tick(context.Background())
}

func (h *Handler) listMobileDevices() ([]device.Info, error) {
	h.mu.Lock()
	ios, android, inv := h.ios, h.android, h.inventory
	h.mu.Unlock()

	var devices []device.Info
	if ios != nil {
		ds, err := ios.List()
		if err != nil {
			slog.Warn("battery: ios list failed", "error", err)
		} else {
			devices = append(devices, ds...)
		}
	}
	if android != nil {
		ds, err := listWiredAndroid(android)
		if err != nil {
			slog.Warn("battery: android list failed", "error", err)
		} else {
			for _, d := range ds {
				if !d.WirelessADB {
					devices = append(devices, d)
				}
			}
		}
	}
	if inv != nil {
		for i := range devices {
			if a := inv.DisplayName(devices[i].UUID); a != "" {
				devices[i].Alias = a
			}
		}
	}
	// 🎯T347: each sample records the live USB speed and host port.
	h.annotateUSB(devices)
	return devices, nil
}

func (h *Handler) stateForBattery(id string) (device.State, error) {
	h.mu.Lock()
	adapter, _, resolved, err := h.resolveAdapter(id)
	h.mu.Unlock()
	if err != nil {
		return device.State{}, err
	}
	var st device.State
	if android, ok := adapter.(*device.AndroidAdapter); ok {
		st, err = android.StateContext(context.Background(), resolved)
	} else {
		st, err = adapter.State(resolved)
	}
	if err == nil && st.Power != nil {
		p := *st.Power
		h.powerMu.Lock()
		if h.lastPower == nil {
			h.lastPower = map[string]powerReading{}
		}
		h.lastPower[resolved] = powerReading{power: p, at: time.Now()}
		h.powerMu.Unlock()
	}
	return st, err
}

// powerReading is the sampler's latest power reading for one device.
type powerReading struct {
	power device.Power
	at    time.Time
}

// powerFresh is how long a sampled reading is shown in devices: a few
// sampler intervals, so one slow probe does not blank it.
const powerFresh = 3 * battery.DefaultInterval

// annotatePower copies each device's fresh power reading onto its row.
func (h *Handler) annotatePower(devices []device.Info) {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	for i := range devices {
		r, ok := h.lastPower[devices[i].UUID]
		if !ok || time.Since(r.at) > powerFresh {
			continue
		}
		p := r.power
		devices[i].Power = &p
	}
}

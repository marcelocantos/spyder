// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/notify"
)

// An adb server restart drops every `adb reverse` mapping, so a running
// Android app loses its app channel. spyder remembers the mappings it
// made and puts them back when the server returns (🎯T194.5).

// reverseRestoreWait is how long a device has to reconnect after the
// server restarts before its mapping is given up.
const reverseRestoreWait = 30 * time.Second

type adbReverse struct {
	deviceID string
	port     int
}

func (h *Handler) noteReverse(deviceID string, port int, live bool) {
	h.reverseMu.Lock()
	defer h.reverseMu.Unlock()
	if h.reverses == nil {
		h.reverses = map[adbReverse]bool{}
	}
	if live {
		h.reverses[adbReverse{deviceID, port}] = true
	} else {
		delete(h.reverses, adbReverse{deviceID, port})
	}
}

// OnADBServerRestart restores spyder's reverse mappings and publishes
// adb.server_restarted. It returns at once; restoring runs in the
// background while devices reconnect.
func (h *Handler) OnADBServerRestart(ev adbserver.Event) {
	h.reverseMu.Lock()
	var pending []adbReverse
	for r := range h.reverses {
		pending = append(pending, r)
	}
	h.reverseMu.Unlock()
	go h.restoreReverses(ev, pending)
}

func (h *Handler) restoreReverses(ev adbserver.Event, pending []adbReverse) {
	var failed []string
	restored := 0
	deadline := time.Now().Add(reverseRestoreWait)
nextMapping:
	for _, r := range pending {
		var err error
		for {
			// A listener may have been unwound since the restart. Hold
			// its registration through one send so cleanup always wins.
			h.reverseMu.Lock()
			if !h.reverses[r] {
				h.reverseMu.Unlock()
				continue nextMapping
			}
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			err = device.Mutate(device.WithUnattended(ctx), r.deviceID, "launch", func(ctx context.Context) error {
				if !h.reverses[r] || device.Operation(ctx) != "port reverse" {
					return device.ErrOutsideStage
				}
				return ctx.Err()
			}, func(ctx context.Context) (device.Staged, error) {
				return device.Staged{}, reverseAppChannel(ctx, r.deviceID, r.port)
			})
			cancel()
			h.reverseMu.Unlock()
			if err == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(time.Second)
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s:%d: %v", r.deviceID, r.port, err))
			continue
		}
		restored++
	}
	data := map[string]string{
		"reverses": fmt.Sprintf("restored %d of %d", restored, len(pending)),
		"evidence": ev.Evidence,
	}
	if !ev.Up.IsZero() {
		data["down_ms"] = strconv.FormatInt(ev.Up.Sub(ev.Down).Milliseconds(), 10)
	}
	var errs []string
	if ev.Err != nil {
		errs = append(errs, ev.Err.Error())
	}
	errs = append(errs, failed...)
	if len(errs) > 0 {
		data["error"] = strings.Join(errs, "; ")
	}
	slog.Info("adb server restart handled", "reverses_restored", restored, "reverses", len(pending), "errors", errs)
	h.publishNotification(notify.Event{Event: "adb.server_restarted", Data: data})
}

// QuiesceADB takes every barrier a restart of the adb server must hold
// (🎯T196.1): the reservation store's host hold (every path that takes a
// device acquires through it), a pause on standing-order checks,
// reverseMu, and the device-change gate. With those held it checks what
// no barrier covers: recordings, log streams, player forwards, adb
// reverse and forward mappings, stream servers and other adb clients.
// Any of them, or any probe that cannot answer, means a device may be in
// use, so it gives everything back and says what is busy. On success the
// caller restarts the server and then calls release.
//
// Lock order, everywhere: reverseMu before the device-change gate.
// restoreReverses holds reverseMu across Mutate (which holds the gate
// shared), so this takes reverseMu first too, and holds it to the end:
// no reverse mapping can be added or restored mid-restart.
func (h *Handler) QuiesceADB() (release func(), busy string) {
	var undo []func()
	giveBack := func() {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
		undo = nil
	}
	done := false
	defer func() {
		if !done { // a refusal or a panic part-way gives back what it took
			giveBack()
		}
	}()
	if h.reservations == nil {
		return nil, "no reservation store to hold the host with"
	}
	{
		r, err := h.reservations.HoldHost("restarting the adb server to regain Local Network access", adbHoldTTL)
		if err != nil {
			return nil, "reservation: " + err.Error()
		}
		undo = append(undo, r)
	}
	if h.standing != nil {
		r, n := h.standing.Pause()
		if r == nil {
			return nil, fmt.Sprintf("%d standing-order check(s) under way", n)
		}
		undo = append(undo, r)
	}
	h.reverseMu.Lock()
	undo = append(undo, h.reverseMu.Unlock)
	r, ok := device.Quiesce()
	if !ok {
		return nil, "a device change is under way"
	}
	undo = append(undo, r)
	if why := h.adbUntrackedBusyLocked(); why != "" {
		return nil, why
	}
	done = true
	var once sync.Once
	return func() { once.Do(giveBack) }, ""
}

// hostBusy probes adb use outside Spyder's own tracking (a seam for tests).
var hostBusy = adbserver.HostBusy

// adbHoldTTL bounds the host hold if the restart never releases it.
const adbHoldTTL = 90 * time.Second

// adbUntrackedBusyLocked names device use that holds no reservation.
// The caller holds reverseMu.
func (h *Handler) adbUntrackedBusyLocked() string {
	var busy []string
	if h.recordings != nil {
		if n := h.recordings.Count(); n > 0 {
			busy = append(busy, fmt.Sprintf("%d recording(s)", n))
		}
	}
	if h.logCapture != nil {
		if n := len(h.logCapture.List()); n > 0 {
			busy = append(busy, fmt.Sprintf("%d log stream(s)", n))
		}
	}
	if n := h.playerForwards.count(); n > 0 {
		busy = append(busy, fmt.Sprintf("%d player forward(s)", n))
	}
	if nrev := len(h.reverses); nrev > 0 {
		busy = append(busy, fmt.Sprintf("%d adb reverse mapping(s)", nrev))
	}
	if h.streamRelay != nil {
		if n := len(h.streamRelay.Servers()); n > 0 {
			busy = append(busy, fmt.Sprintf("%d stream server(s)", n))
		}
	}
	if why := hostBusy(context.Background()); why != "" {
		busy = append(busy, why)
	}
	return strings.Join(busy, ", ")
}

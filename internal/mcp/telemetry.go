// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/battery"
	"github.com/marcelocantos/spyder/internal/linkhistory"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/telemetry"
)

// importedSuffix names the pre-🎯T347 battery directory once its JSONL
// has been carried into the database. The files stay, as a backup.
const importedSuffix = ".imported"

// OpenTelemetry opens the telemetry database (~/.spyder/telemetry.db),
// importing the old battery JSONL on first use. The daemon calls it
// before starting anything that records, so the adb supervisor can be
// given its frame hook. It is idempotent.
func (h *Handler) OpenTelemetry() error {
	_, err := h.openTelemetry()
	return err
}

func (h *Handler) openTelemetry() (*battery.Store, error) {
	// telOpenMu keeps a second caller from opening and importing at the
	// same time; h.mu is held only to read and set the field, so the
	// import's copy does not stall every other verb.
	h.telOpenMu.Lock()
	defer h.telOpenMu.Unlock()
	h.mu.Lock()
	st := h.batteryStore
	h.mu.Unlock()
	if st != nil {
		return st, nil
	}
	st, err := battery.Open(paths.Base())
	if err != nil {
		return nil, err
	}
	importBatteryJSONL(st, paths.BatteryDir())
	h.mu.Lock()
	if h.batteryStore != nil { // injected while the import ran
		existing := h.batteryStore
		h.mu.Unlock()
		_ = st.Close()
		return existing, nil
	}
	h.batteryStore = st
	h.mu.Unlock()
	return st, nil
}

// importBatteryJSONL carries the old daily files into the database and
// renames their directory so the import never runs twice.
func importBatteryJSONL(st *battery.Store, dir string) {
	n, err := st.ImportJSONL(dir)
	if err != nil {
		slog.Warn("telemetry: battery JSONL import failed; leaving the files", "dir", dir, "error", err)
		return
	}
	if _, serr := os.Stat(dir); serr != nil {
		return
	}
	if err := os.Rename(dir, dir+importedSuffix); err != nil {
		slog.Warn("telemetry: could not rename imported battery dir", "dir", dir, "error", err)
		return
	}
	slog.Info("telemetry: battery JSONL directory set aside", "added", n, "from", dir, "to", dir+importedSuffix)
}

// linkRecorder returns the link recorder, creating it over the open
// database. It is nil when there is no database.
func (h *Handler) linkRecorder() *linkhistory.Recorder {
	h.mu.Lock()
	store := h.batteryStore
	h.mu.Unlock()
	h.linkMu.Lock()
	defer h.linkMu.Unlock()
	if h.linkRec != nil {
		return h.linkRec
	}
	if store == nil {
		return nil
	}
	rec, err := linkhistory.New(linkhistory.Args{
		DB: store.DB(),
		Names: func(id string) string {
			if h.inventory == nil {
				return ""
			}
			return h.inventory.DisplayName(id)
		},
	})
	if err != nil {
		slog.Warn("linkhistory: recorder unavailable", "error", err)
		return nil
	}
	h.linkRec = rec
	return rec
}

// LinkFrame is the adb supervisor's frame hook: it wakes the Android
// link observer. It never blocks.
func (h *Handler) LinkFrame() func() {
	wake := h.linkWakeChan()
	return func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func (h *Handler) linkWakeChan() chan struct{} {
	h.linkMu.Lock()
	defer h.linkMu.Unlock()
	if h.linkWake == nil {
		h.linkWake = make(chan struct{}, 1)
	}
	return h.linkWake
}

// StartLinkHistory records connection changes until ctx ends: adb frames
// for Android, usbmuxd's stream for iOS. Only the daemon that owns the
// lab runs it; a guest would write the same events twice.
func (h *Handler) StartLinkHistory(ctx context.Context) {
	if _, err := h.openTelemetry(); err != nil {
		slog.Warn("linkhistory: database unavailable; connection history disabled", "error", err)
		return
	}
	rec := h.linkRecorder()
	if rec == nil {
		return
	}
	h.linkLive.Store(true)
	defer h.linkLive.Store(false)
	slog.Info("linkhistory: recording device connection changes")
	done := make(chan struct{})
	go func() {
		defer close(done)
		linkhistory.WatchIOS(ctx, linkhistory.IOSArgs{Recorder: rec})
	}()
	linkhistory.WatchAndroid(ctx, linkhistory.AndroidArgs{
		Recorder: rec, Inventory: h.inventory, Trigger: h.linkWakeChan(), USBCensus: h.readUSBCensus,
	})
	<-done
}

// refineLinks gives the recorder the minute sample's USB speed and port,
// the one place a speed renegotiation shows. Only the recording daemon
// does so.
func (h *Handler) refineLinks(rec *linkhistory.Recorder, now time.Time, samples []battery.Sample) {
	if !h.linkLive.Load() {
		return
	}
	for _, sm := range samples {
		if sm.USBSpeed != "" || sm.USBPort != "" {
			rec.Refine(sm.DeviceID, now, sm.USBSpeed, sm.USBPort)
		}
	}
}

// deviceHistoryResult is device_history's answer.
type deviceHistoryResult struct {
	Since  time.Time                 `json:"since"`
	Until  time.Time                 `json:"until"`
	Events []deviceHistoryEvent      `json:"events"`
	Flaps  []telemetry.Flap          `json:"flaps"`
	Now    map[string]telemetry.Link `json:"now,omitempty"`
}

// deviceHistoryEvent is one link event as a caller reads it.
type deviceHistoryEvent struct {
	TS       time.Time      `json:"ts"`
	DeviceID string         `json:"device_id"`
	Alias    string         `json:"alias,omitempty"`
	Kind     string         `json:"kind"`
	Source   string         `json:"source"`
	Before   telemetry.Link `json:"before"`
	After    telemetry.Link `json:"after"`
	Detail   string         `json:"detail,omitempty"`
}

const (
	defaultHistoryLimit = 500
	// maxHistoryLimit caps one device_history answer: a caller cannot ask
	// for the whole 90 days of events in a single reply.
	maxHistoryLimit = 5000
)

func (h *Handler) handleDeviceHistory(args map[string]any) (*mcpgo.CallToolResult, error) {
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
	limit := int(optNumber(args, "limit"))
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	limit = min(limit, maxHistoryLimit)
	kind := optString(args, "kind")

	h.mu.Lock()
	store := h.batteryStore
	h.mu.Unlock()
	result := deviceHistoryResult{Since: since, Until: until, Events: []deviceHistoryEvent{}, Flaps: []telemetry.Flap{}}
	if store == nil {
		return toolJSON(result)
	}
	db := store.DB()

	q := telemetry.EventQuery{Since: since, Until: until}
	if dev := optString(args, "device"); dev != "" {
		ids := h.historyDeviceIDs(db, dev)
		if len(ids) == 0 {
			return toolErr("no history for device %q: it matches no inventory entry and no recorded device", dev)
		}
		q.DeviceIDs = ids
	}
	events, err := db.Events(q)
	if err != nil {
		return toolErr("device history: %v", err)
	}
	// Flaps count the whole window, before the kind filter and the limit.
	result.Flaps = telemetry.Flaps(events)
	for _, e := range events {
		if kind != "" && e.Kind != kind {
			continue
		}
		result.Events = append(result.Events, deviceHistoryEvent{
			TS: e.TS, DeviceID: e.DeviceID, Alias: h.historyAlias(e), Kind: e.Kind, Source: e.Source,
			Before: e.Before, After: e.After, Detail: e.Detail,
		})
	}
	if len(result.Events) > limit {
		// Keep the newest: a postmortem starts from the latest trouble.
		result.Events = result.Events[len(result.Events)-limit:]
	}
	if rec := h.linkRecorder(); rec != nil {
		result.Now = map[string]telemetry.Link{}
		for _, f := range result.Flaps {
			if l, ok := rec.Link(f.DeviceID); ok {
				result.Now[f.DeviceID] = l
			}
		}
		if len(result.Now) == 0 {
			result.Now = nil
		}
	}
	return toolJSON(result)
}

func (h *Handler) historyAlias(e telemetry.LinkEvent) string {
	if h.inventory != nil {
		if a := h.inventory.DisplayName(e.DeviceID); a != "" {
			return a
		}
	}
	return e.Alias
}

// historyDeviceIDs resolves a device reference to every id the history
// may hold it under: the inventory entry's ids, the reference itself,
// and any recorded device with that alias.
func (h *Handler) historyDeviceIDs(db *telemetry.DB, ref string) []string {
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if h.inventory != nil {
		if e, ok := h.inventory.Lookup(ref); ok {
			add(e.IOSUUID)
			add(e.AndroidSerial)
		}
	}
	rows, err := db.SQL().Query(`SELECT device_id FROM devices WHERE device_id = ? OR alias = ? COLLATE NOCASE`, ref, ref)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				add(id)
			}
		}
	}
	// A device known to the inventory but never seen has no rows; the
	// caller gets an empty window, not an error.
	if len(ids) == 0 && h.inventory != nil {
		if _, ok := h.inventory.Lookup(ref); ok {
			return []string{ref}
		}
	}
	return ids
}

// handleTelemetryQuery is the Starlark-bridge form: no caller context.
func (h *Handler) handleTelemetryQuery(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleTelemetryQueryContext(context.Background(), args)
}

// handleTelemetryQueryContext runs the query under the caller's context,
// so the statement ends when the dispatch deadline does and the client
// and the database agree on when the call is over.
func (h *Handler) handleTelemetryQueryContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	query := optString(args, "sql")
	if strings.TrimSpace(query) == "" {
		return toolErr("sql is required: one SELECT statement")
	}
	h.mu.Lock()
	store := h.batteryStore
	h.mu.Unlock()
	if store == nil {
		return toolErr("the telemetry database is not open")
	}
	timeout := time.Duration(optNumber(args, "timeout_s")) * time.Second
	res, err := store.DB().ReadOnly(ctx, query, int(optNumber(args, "max_rows")), timeout)
	if err != nil {
		return toolErr("telemetry_query: %v", err)
	}
	return toolJSON(res)
}

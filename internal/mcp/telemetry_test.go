// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/battery"
	"github.com/marcelocantos/spyder/internal/linkhistory"
	"github.com/marcelocantos/spyder/internal/paths"
	"github.com/marcelocantos/spyder/internal/telemetry"
)

func historyHandler(t *testing.T) (*Handler, *battery.Store) {
	t.Helper()
	h := newTestHandler(t)
	st, err := battery.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.SetBatteryStore(st)
	return h, st
}

// seedFlap records the S24's USB dropping three times in two minutes.
func seedFlap(t *testing.T, st *battery.Store, serial string, start time.Time) {
	t.Helper()
	rec, err := linkhistory.New(linkhistory.Args{DB: st.DB(), Names: func(string) string { return "Raspberry" }})
	if err != nil {
		t.Fatal(err)
	}
	usb := telemetry.Link{Transport: telemetry.TransportUSB, Auth: "device", USBSpeed: "5 Gb/s", USBPort: "14:2.1"}
	wifi := telemetry.Link{Transport: telemetry.TransportWireless, Auth: "device"}
	for i, l := range []telemetry.Link{usb, wifi, usb, wifi, usb, wifi} {
		rec.Observe(linkhistory.SourceADB, "android", start.Add(time.Duration(i*20)*time.Second), map[string]telemetry.Link{serial: l})
	}
}

func TestDeviceHistory_FlapSummaryAndEvents(t *testing.T) {
	h, st := historyHandler(t)
	seedFlap(t, st, "R5CR112X76K", time.Now().Add(-time.Hour))

	body := dispatchJSONMap(t, h, "device_history", map[string]any{"device": "Raspberry", "since": "-6h"})
	flaps := body["flaps"].([]any)
	if len(flaps) != 1 {
		t.Fatalf("flaps = %v", flaps)
	}
	f := flaps[0].(map[string]any)
	if f["usb_drops"].(float64) != 3 || f["flaky"] != true || f["worst_burst"].(float64) != 3 {
		t.Errorf("flap = %v", f)
	}
	events := body["events"].([]any)
	if len(events) != 6 {
		t.Fatalf("events = %d, want 6: %v", len(events), events)
	}
	first := events[0].(map[string]any)
	if first["kind"] != "connected" || first["alias"] != "Raspberry" {
		t.Errorf("first = %v", first)
	}
	drop := events[1].(map[string]any)
	if drop["kind"] != "transport_changed" || drop["before"].(map[string]any)["usb_port"] != "14:2.1" || drop["after"].(map[string]any)["transport"] != "wireless" {
		t.Errorf("drop = %v", drop)
	}
}

func TestDeviceHistory_KindFilterKeepsFlapCounts(t *testing.T) {
	h, st := historyHandler(t)
	seedFlap(t, st, "R5CR112X76K", time.Now().Add(-time.Hour))
	body := dispatchJSONMap(t, h, "device_history", map[string]any{"kind": "connected"})
	if got := len(body["events"].([]any)); got != 1 {
		t.Errorf("connected events = %d", got)
	}
	if body["flaps"].([]any)[0].(map[string]any)["usb_drops"].(float64) != 3 {
		t.Errorf("flaps lost with the filter: %v", body["flaps"])
	}
}

func TestDeviceHistory_WindowAndUnknownDevice(t *testing.T) {
	h, st := historyHandler(t)
	seedFlap(t, st, "R5CR112X76K", time.Now().Add(-48*time.Hour))
	body := dispatchJSONMap(t, h, "device_history", map[string]any{})
	if len(body["events"].([]any)) != 0 {
		t.Errorf("default 24h window held old events: %v", body["events"])
	}
	body = dispatchJSONMap(t, h, "device_history", map[string]any{"since": "-72h", "limit": 2})
	if got := len(body["events"].([]any)); got != 2 {
		t.Errorf("limit 2 returned %d", got)
	}
	r := dispatchJSON(t, h, "device_history", map[string]any{"device": "no-such-phone"})
	if !r.IsError {
		t.Error("an unknown device should be an error, not an empty history")
	}
	r = dispatchJSON(t, h, "device_history", map[string]any{"since": "garbage"})
	if !r.IsError {
		t.Error("bad since accepted")
	}
}

func TestTelemetryQuery_SelectOnly(t *testing.T) {
	h, st := historyHandler(t)
	seedFlap(t, st, "R5CR112X76K", time.Now().Add(-time.Hour))

	r := dispatchJSON(t, h, "telemetry_query", map[string]any{"sql": `SELECT kind, count(*) AS n FROM event_log GROUP BY kind ORDER BY kind`})
	if r.IsError {
		t.Fatal(resultText(t, &r))
	}
	var res struct {
		Columns  []string `json:"columns"`
		Rows     [][]any  `json:"rows"`
		RowCount int      `json:"row_count"`
	}
	if err := json.Unmarshal([]byte(resultText(t, &r)), &res); err != nil {
		t.Fatal(err)
	}
	if res.RowCount != 2 || res.Columns[1] != "n" || res.Rows[0][0] != "connected" || res.Rows[1][1].(float64) != 5 {
		t.Errorf("result = %+v", res)
	}

	for _, q := range []string{`DELETE FROM link_events`, `SELECT 1; DROP TABLE samples`, `PRAGMA user_version=5`, ``} {
		if r := dispatchJSON(t, h, "telemetry_query", map[string]any{"sql": q}); !r.IsError {
			t.Errorf("accepted %q", q)
		}
	}
	// And the history survived all that.
	if body := dispatchJSONMap(t, h, "device_history", map[string]any{}); len(body["events"].([]any)) != 6 {
		t.Errorf("events after refused writes: %v", body["events"])
	}
}

func TestOpenTelemetry_ImportsOldBatteryJSONLOnce(t *testing.T) {
	h := newTestHandler(t) // sets HOME to a temp dir
	old := paths.BatteryDir()
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"ts":"2026-12-22T12:00:00Z","device_id":"R5CR112X76K","alias":"Raspberry","platform":"android","battery_level":64,"charging":true,"details":{"level":64}}` + "\n"
	if err := os.WriteFile(filepath.Join(old, "2026-12-22.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.OpenTelemetry(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old dir still there: %v", err)
	}
	if _, err := os.Stat(old + importedSuffix); err != nil {
		t.Errorf("backup missing: %v", err)
	}
	got, err := h.batteryStore.Query(battery.Query{})
	if err != nil || len(got) != 1 || *got[0].BatteryLevel != 64 || got[0].Alias != "Raspberry" {
		t.Fatalf("imported = %+v, %v", got, err)
	}
	// A second open has nothing to import and must not duplicate.
	if err := h.OpenTelemetry(); err != nil {
		t.Fatal(err)
	}
	got, _ = h.batteryStore.Query(battery.Query{})
	if len(got) != 1 {
		t.Errorf("duplicated on reopen: %d", len(got))
	}
}

// A crash between the import's commit and the rename leaves the old
// directory behind with its samples already in the database. The next
// start imports it again and adds nothing.
func TestOpenTelemetry_ReimportAfterCrashBeforeRenameAddsNothing(t *testing.T) {
	h := newTestHandler(t)
	old := paths.BatteryDir()
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := `{"ts":"2026-12-22T12:00:00Z","device_id":"R5CR112X76K","battery_level":64}` + "\n" +
		`{"ts":"2026-12-22T12:01:00Z","device_id":"R5CR112X76K","battery_level":63}` + "\n"
	if err := os.WriteFile(filepath.Join(old, "2026-12-22.jsonl"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	// First run: imports, then "crashes" before the rename.
	st, err := battery.Open(paths.Base())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := st.ImportJSONL(old); err != nil || n != 2 {
		t.Fatalf("first import = %d, %v", n, err)
	}
	_ = st.Close()
	// Second run: the directory is still there.
	if err := h.OpenTelemetry(); err != nil {
		t.Fatal(err)
	}
	got, err := h.batteryStore.Query(battery.Query{})
	if err != nil || len(got) != 2 {
		t.Fatalf("after re-import: %d samples, %v; want 2", len(got), err)
	}
	if _, err := os.Stat(old + importedSuffix); err != nil {
		t.Errorf("directory not set aside: %v", err)
	}
}

// telemetry_query runs under the dispatch context: when the caller's
// deadline passes, the statement stops then, not at its own timeout_s.
func TestTelemetryQuery_HonoursTheDispatchDeadline(t *testing.T) {
	h, _ := historyHandler(t)
	slow := `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c`
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := h.dispatch(ctx, "telemetry_query", map[string]any{"sql": slow, "timeout_s": float64(20)})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("statement ran %s past a 150ms dispatch deadline", took)
	}
	if !res.IsError {
		t.Fatal("slow query returned success")
	}
	text := ""
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(mcpgo.TextContent); ok {
			text = tc.Text
		}
	}
	if !strings.Contains(text, "exceeded") || strings.Contains(text, "20s") {
		t.Errorf("error = %q", text)
	}
}

func TestTelemetryQueryHasItsOwnDeadlineClass(t *testing.T) {
	if got, want := toolDeadlineClass("telemetry_query"), telemetry.MaxTimeout; got <= want {
		t.Errorf("telemetry_query deadline %s does not cover its %s ceiling", got, want)
	}
}

func TestDeviceHistory_LimitHasACeiling(t *testing.T) {
	h, st := historyHandler(t)
	now := time.Now().Unix()
	if _, err := st.DB().SQL().Exec(`INSERT INTO devices VALUES ('D','android','',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().SQL().Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 5400)
		INSERT INTO link_events (device_id, ts, kind, source, transport, prev_transport)
		SELECT 'D', ?1 - 6000 + i, 'transport_changed', 'adb', 'usb', 'wireless' FROM n`, now); err != nil {
		t.Fatal(err)
	}
	body := dispatchJSONMap(t, h, "device_history", map[string]any{"limit": float64(1000000), "since": "-24h"})
	if n := len(body["events"].([]any)); n != maxHistoryLimit {
		t.Errorf("events = %d, want the ceiling %d", n, maxHistoryLimit)
	}
}

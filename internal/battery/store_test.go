// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package battery

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStore_AppendQueryRoundTrip(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 9, 26, 15, 4, 5, 0, time.UTC)
	l := 81
	chg := true
	if err := st.Append(Sample{TS: t0, DeviceID: "pad", Alias: "iPad", Platform: "ios", BatteryLevel: &l, Charging: &chg}); err != nil {
		t.Fatal(err)
	}
	l2 := 40
	if err := st.Append(Sample{TS: t0.Add(time.Minute), DeviceID: "phone", Alias: "S24", Platform: "android", BatteryLevel: &l2}); err != nil {
		t.Fatal(err)
	}
	all, err := st.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("Query all = %d, want 2", len(all))
	}
	if all[0].DeviceID != "pad" || all[1].DeviceID != "phone" {
		t.Errorf("order = %s, %s", all[0].DeviceID, all[1].DeviceID)
	}
	if all[0].BatteryLevel == nil || *all[0].BatteryLevel != 81 {
		t.Errorf("level = %v", all[0].BatteryLevel)
	}

	only, err := st.Query(Query{DeviceID: "phone"})
	if err != nil {
		t.Fatal(err)
	}
	if len(only) != 1 || only[0].DeviceID != "phone" {
		t.Fatalf("device filter = %+v", only)
	}

	window, err := st.Query(Query{Since: t0.Add(30 * time.Second), Until: t0.Add(2 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if len(window) != 1 || window[0].DeviceID != "phone" {
		t.Fatalf("window = %+v", window)
	}
}

func TestStore_ImportJSONLSkipsMalformedLine(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old := t.TempDir()
	day := filepath.Join(old, "2026-09-26.jsonl")
	if err := os.WriteFile(day, []byte("not json\n{\"ts\":\"2026-09-26T12:00:00Z\",\"device_id\":\"ok\",\"alias\":\"Pad\",\"platform\":\"ios\",\"battery_level\":7,\"details\":{\"level\":7},\"power\":{\"source\":\"usb\",\"temperature_c\":31.5}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := st.ImportJSONL(old)
	if err != nil || n != 1 {
		t.Fatalf("import = %d, %v", n, err)
	}
	got, err := st.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].DeviceID != "ok" || got[0].Alias != "Pad" || got[0].Platform != "ios" {
		t.Fatalf("got %+v", got)
	}
	if got[0].Power == nil || got[0].Power.Source != "usb" || got[0].Details["level"] == nil {
		t.Errorf("power/details lost: %+v", got[0])
	}
	var temp float64
	if err := st.DB().SQL().QueryRow(`SELECT temperature_c FROM samples`).Scan(&temp); err != nil || temp != 31.5 {
		t.Errorf("temperature column = %v, %v", temp, err)
	}
}

func TestStore_LinkFieldsRoundTrip(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := 50
	in := Sample{TS: time.Unix(1_700_000_000, 0), DeviceID: "s24", Alias: "S24", Platform: "android", BatteryLevel: &l,
		Transport: "both", USBSpeed: "5 Gb/s", USBCeiling: "5 Gb/s", USBPort: "14:2.1"}
	if err := st.Append(in); err != nil {
		t.Fatal(err)
	}
	got, err := st.Query(Query{DeviceID: "s24"})
	if err != nil || len(got) != 1 {
		t.Fatalf("query = %+v, %v", got, err)
	}
	if got[0].Transport != "both" || got[0].USBSpeed != "5 Gb/s" || got[0].USBCeiling != "5 Gb/s" || got[0].USBPort != "14:2.1" {
		t.Errorf("link fields = %+v", got[0])
	}
	// A wireless sample has no speed or port: those columns stay NULL, not "".
	if err := st.Append(Sample{TS: in.TS.Add(time.Minute), DeviceID: "s24", BatteryLevel: &l, Transport: "wireless"}); err != nil {
		t.Fatal(err)
	}
	var nulls int
	if err := st.DB().SQL().QueryRow(`SELECT count(*) FROM samples WHERE transport='wireless' AND usb_speed IS NULL AND usb_port IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("null speed/port rows = %d, %v", nulls, err)
	}
}

func TestStore_PruneDropsOldDays(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	keep := time.Date(2026, 9, 26, 0, 0, 0, 0, time.UTC)
	l := 1
	if err := st.Append(Sample{TS: old, DeviceID: "a", BatteryLevel: &l}); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(Sample{TS: keep, DeviceID: "b", BatteryLevel: &l}); err != nil {
		t.Fatal(err)
	}
	if err := st.Prune(keep, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	got, err := st.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].DeviceID != "b" {
		t.Fatalf("after prune %+v", got)
	}
}

func TestOpen_EmptyDirRejected(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("expected error")
	}
}

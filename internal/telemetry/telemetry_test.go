// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTest(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "telemetry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

var t0 = time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)

func ev(at time.Duration, kind, before, after string) LinkEvent {
	return LinkEvent{TS: t0.Add(at), DeviceID: "RFCX20VKMAR", Kind: kind, Source: "adb",
		Before: Link{Transport: before, USBSpeed: speedFor(before)},
		After:  Link{Transport: after, USBSpeed: speedFor(after)}}
}

func speedFor(transport string) string {
	if transport == TransportUSB || transport == TransportBoth {
		return "5 Gb/s"
	}
	return ""
}

func TestEventsRoundTripAndWindow(t *testing.T) {
	db := openTest(t)
	if err := db.AddEvent(ev(0, KindConnected, TransportNone, TransportUSB), "S24", "android"); err != nil {
		t.Fatal(err)
	}
	if err := db.AddEvent(ev(time.Hour, KindTransportChanged, TransportUSB, TransportWireless), "", ""); err != nil {
		t.Fatal(err)
	}
	all, err := db.Events(EventQuery{})
	if err != nil || len(all) != 2 {
		t.Fatalf("events = %+v, %v", all, err)
	}
	if all[0].Alias != "S24" || all[0].Platform != "android" {
		t.Errorf("device identity lost: %+v", all[0])
	}
	// A later event without an alias must not erase the known one.
	if all[1].Alias != "S24" || all[1].Before.USBSpeed != "5 Gb/s" || all[1].After.USBSpeed != "" {
		t.Errorf("second event = %+v", all[1])
	}
	win, err := db.Events(EventQuery{Since: t0.Add(30 * time.Minute), Until: t0.Add(2 * time.Hour), DeviceIDs: []string{"RFCX20VKMAR"}})
	if err != nil || len(win) != 1 || win[0].Kind != KindTransportChanged {
		t.Fatalf("window = %+v, %v", win, err)
	}
	none, err := db.Events(EventQuery{DeviceIDs: []string{"other"}})
	if err != nil || len(none) != 0 {
		t.Fatalf("other device = %+v, %v", none, err)
	}
}

func TestLastLinksIsLatestEventAfterState(t *testing.T) {
	db := openTest(t)
	_ = db.AddEvent(ev(0, KindConnected, TransportNone, TransportUSB), "S24", "android")
	_ = db.AddEvent(ev(time.Minute, KindDisconnected, TransportUSB, TransportNone), "", "")
	got, err := db.LastLinks()
	if err != nil {
		t.Fatal(err)
	}
	dl := got["RFCX20VKMAR"]
	if dl.Platform != "android" || dl.Link.Transport != TransportNone {
		t.Fatalf("last = %+v", dl)
	}
}

// The S24 on 2026-12-23: three USB/Wi-Fi flips in two minutes.
func TestFlapsFindsTheBurst(t *testing.T) {
	events := []LinkEvent{
		ev(0, KindConnected, TransportNone, TransportUSB),
		ev(time.Hour, KindTransportChanged, TransportUSB, TransportWireless),
		ev(time.Hour+20*time.Second, KindTransportChanged, TransportWireless, TransportUSB),
		ev(time.Hour+50*time.Second, KindTransportChanged, TransportUSB, TransportWireless),
		ev(time.Hour+80*time.Second, KindTransportChanged, TransportWireless, TransportUSB),
		ev(time.Hour+110*time.Second, KindTransportChanged, TransportUSB, TransportWireless),
		ev(5*time.Hour, KindTransportChanged, TransportWireless, TransportUSB),
		ev(6*time.Hour, KindDisconnected, TransportUSB, TransportNone),
	}
	for i := range events {
		events[i].Alias = "S24"
	}
	fl := Flaps(events)
	if len(fl) != 1 {
		t.Fatalf("flaps = %+v", fl)
	}
	f := fl[0]
	if f.USBDrops != 4 || f.USBReturns != 4 || f.Connects != 1 || f.Disconnects != 1 || f.TransportChanges != 6 {
		t.Errorf("counts = %+v", f)
	}
	if f.WorstBurst != 3 || !f.Flaky || !f.WorstBurstAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("burst = %d flaky=%v at %v", f.WorstBurst, f.Flaky, f.WorstBurstAt)
	}
}

func TestFlapsSteadyDeviceIsNotFlaky(t *testing.T) {
	events := []LinkEvent{
		ev(0, KindTransportChanged, TransportUSB, TransportWireless),
		ev(time.Hour, KindTransportChanged, TransportWireless, TransportUSB),
		ev(2*time.Hour, KindTransportChanged, TransportUSB, TransportWireless),
		ev(3*time.Hour, KindTransportChanged, TransportWireless, TransportUSB),
		ev(4*time.Hour, KindTransportChanged, TransportUSB, TransportWireless),
	}
	f := Flaps(events)[0]
	if f.USBDrops != 3 || f.WorstBurst != 1 || f.Flaky {
		t.Errorf("hourly drops are not a flap: %+v", f)
	}
}

func TestPruneKeepsEventsLongerThanSamples(t *testing.T) {
	db := openTest(t)
	now := t0
	old := now.Add(-20 * 24 * time.Hour)
	_ = db.AddEvent(ev(-20*24*time.Hour, KindConnected, TransportNone, TransportUSB), "S24", "android")
	if _, err := db.SQL().Exec(`INSERT INTO samples (device_id, ts, battery_level) VALUES ('RFCX20VKMAR', ?, 50), ('RFCX20VKMAR', ?, 60)`, old.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := db.Prune(now, SampleRetention); err != nil {
		t.Fatal(err)
	}
	var samples, events int
	_ = db.SQL().QueryRow(`SELECT count(*) FROM samples`).Scan(&samples)
	_ = db.SQL().QueryRow(`SELECT count(*) FROM link_events`).Scan(&events)
	if samples != 1 || events != 1 {
		t.Errorf("after prune: %d samples, %d events; want 1 and 1", samples, events)
	}
	// The sweep is hourly: a second call right away does nothing.
	_, _ = db.SQL().Exec(`INSERT INTO samples (device_id, ts, battery_level) VALUES ('RFCX20VKMAR', ?, 70)`, old.Unix())
	_ = db.Prune(now.Add(time.Minute), SampleRetention)
	_ = db.SQL().QueryRow(`SELECT count(*) FROM samples`).Scan(&samples)
	if samples != 2 {
		t.Errorf("throttled prune ran anyway: %d samples", samples)
	}
	_ = db.Prune(now.Add(2*time.Hour), SampleRetention)
	_ = db.SQL().QueryRow(`SELECT count(*) FROM samples`).Scan(&samples)
	if samples != 1 {
		t.Errorf("prune after an hour left %d samples", samples)
	}
}

func TestReadOnlyAnswersSelectAndViews(t *testing.T) {
	db := openTest(t)
	_ = db.AddEvent(ev(0, KindConnected, TransportNone, TransportUSB), "S24", "android")
	res, err := db.ReadOnly(context.Background(), `SELECT at, alias, kind, transport_change FROM event_log WHERE alias = 'S24'`, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowCount != 1 || res.Rows[0][0] != "2026-12-23 08:00:00" || res.Rows[0][3] != "none -> usb" {
		t.Fatalf("result = %+v", res)
	}
	res, err = db.ReadOnly(context.Background(), `WITH x(n) AS (VALUES (1),(2),(3)) SELECT n FROM x`, 2, 0)
	if err != nil || res.RowCount != 2 || !res.Truncated {
		t.Fatalf("row cap = %+v, %v", res, err)
	}
	if _, err := db.ReadOnly(context.Background(), `SELECT name FROM sqlite_master WHERE type='table'`, 0, 0); err != nil {
		t.Fatalf("schema listing refused: %v", err)
	}
}

func TestReadOnlyRefusesEverythingButOneSelect(t *testing.T) {
	db := openTest(t)
	for _, q := range []string{
		`DELETE FROM samples`,
		`INSERT INTO devices VALUES ('x','','',0,0)`,
		`DROP TABLE samples`,
		`PRAGMA user_version = 9`,
		`ATTACH DATABASE '/etc/hosts' AS h`,
		`SELECT 1; DELETE FROM samples`,
		`SELECT 1; SELECT 2`,
		`  `,
		`SELECT 'unterminated`,
		`/* hidden */ DELETE FROM samples`,
		`WITH x AS (SELECT 1) DELETE FROM samples`,
		`SELECT 1 -- ok
; DROP TABLE samples`,
	} {
		if _, err := db.ReadOnly(context.Background(), q, 0, 0); err == nil {
			t.Errorf("accepted %q", q)
		}
	}
	// Quoted text that merely contains keywords or semicolons is fine.
	for _, q := range []string{
		`SELECT 'a; DROP TABLE samples' AS x`,
		`SELECT "kind" FROM link_events WHERE detail = 'it''s ok; fine'`,
		`SELECT 1;`,
		`SELECT 1 -- DELETE FROM samples`,
	} {
		if _, err := db.ReadOnly(context.Background(), q, 0, 0); err != nil {
			t.Errorf("refused %q: %v", q, err)
		}
	}
}

// Even a statement that slipped past the text check cannot write: the
// connection itself is read-only.
func TestReadOnlyHandleCannotWrite(t *testing.T) {
	db := openTest(t)
	ro, err := db.readOnlyHandle()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.Exec(`INSERT INTO devices VALUES ('x','','',0,0)`); err == nil || !strings.Contains(strings.ToLower(err.Error()), "readonly") && !strings.Contains(strings.ToLower(err.Error()), "read-only") && !strings.Contains(err.Error(), "attempt to write") && !strings.Contains(err.Error(), "not authorized") {
		t.Errorf("write through read-only handle: %v", err)
	}
}

func TestReadOnlyTimesOut(t *testing.T) {
	db := openTest(t)
	slow := `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c`
	start := time.Now()
	_, err := db.ReadOnly(context.Background(), slow, 0, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("slow query: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("took %s to give up", time.Since(start))
	}
}

func TestReadOnlyTruncatesLongCells(t *testing.T) {
	db := openTest(t)
	res, err := db.ReadOnly(context.Background(), `SELECT printf('%.*c', 10000, 'x') AS big`, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := res.Rows[0][0].(string)
	if len(got) >= 10000 || !strings.Contains(got, "more bytes") {
		t.Errorf("cell not truncated: %d bytes", len(got))
	}
}

// A database written before the unique (device, second) key existed may
// hold duplicates; opening it drops them and adds the key.
func TestOpenUpgradesV1DatabaseWithDuplicateSamples(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range schemaV1 {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO devices VALUES ('A','android','',1,1)`,
		`INSERT INTO samples (device_id, ts, battery_level) VALUES ('A',100,50),('A',100,51),('A',101,52)`,
		`PRAGMA user_version = 1`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	_ = raw.Close()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var n int
	_ = db.SQL().QueryRow(`SELECT count(*) FROM samples`).Scan(&n)
	if n != 2 {
		t.Errorf("%d samples after upgrade; want 2", n)
	}
	if _, err := db.SQL().Exec(`INSERT INTO samples (device_id, ts) VALUES ('A',100)`); err == nil {
		t.Error("duplicate (device, ts) accepted after upgrade")
	}
}

// A failed sweep does not spend the hour.
func TestPruneRetriesAfterAFailure(t *testing.T) {
	db := openTest(t)
	_, _ = db.SQL().Exec(`INSERT INTO devices VALUES ('A','','',0,0)`)
	_, _ = db.SQL().Exec(`INSERT INTO samples (device_id, ts) VALUES ('A', ?)`, t0.Add(-20*24*time.Hour).Unix())
	// The sweep fails at its first delete, with the old sample in place.
	_, _ = db.SQL().Exec(`ALTER TABLE samples RENAME TO samples_away`)
	if err := db.Prune(t0, SampleRetention); err == nil {
		t.Fatal("prune over a missing table succeeded")
	}
	_, _ = db.SQL().Exec(`ALTER TABLE samples_away RENAME TO samples`)
	if err := db.Prune(t0.Add(time.Minute), SampleRetention); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = db.SQL().QueryRow(`SELECT count(*) FROM samples`).Scan(&n)
	if n != 0 {
		t.Errorf("retry skipped for an hour: %d old samples left", n)
	}
}

// A damaged database is set aside once and replaced; recording is not
// left off with a warning on every start.
func TestOpenSetsACorruptDatabaseAsideOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "telemetry.db")
	junk := []byte(strings.Repeat("this is not a sqlite database ", 400))
	if err := os.WriteFile(path, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open over a corrupt file: %v", err)
	}
	if err := db.AddEvent(ev(0, KindConnected, TransportNone, TransportUSB), "S24", "android"); err != nil {
		t.Fatalf("fresh database unusable: %v", err)
	}
	_ = db.Close()
	moved, _ := filepath.Glob(path + ".corrupt-*")
	if len(moved) != 1 {
		t.Fatalf("set-aside files = %v", moved)
	}
	if got, _ := os.ReadFile(moved[0]); string(got) != string(junk) {
		t.Error("the damaged file was not kept intact")
	}
	// The next start finds a healthy database and moves nothing.
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if evs, err := db.Events(EventQuery{}); err != nil || len(evs) != 1 {
		t.Errorf("history not kept across a healthy reopen: %v, %v", evs, err)
	}
	if moved, _ = filepath.Glob(path + ".corrupt-*"); len(moved) != 1 {
		t.Errorf("a healthy database was moved aside: %v", moved)
	}
}

// Anything that is not corruption keeps its file where it is.
func TestOpenDoesNotMoveAFileItCannotOpenForOtherReasons(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "telemetry.db")
	if err := os.Mkdir(path, 0o700); err != nil { // a directory where the file should be
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("opened a directory")
	}
	if moved, _ := filepath.Glob(path + ".corrupt-*"); len(moved) != 0 {
		t.Errorf("moved aside for a non-corruption error: %v", moved)
	}
}

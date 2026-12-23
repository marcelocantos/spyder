// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package telemetry is the host's device-telemetry database: one SQLite
// file (~/.spyder/telemetry.db) holding what spyder observed about the
// phones and tablets it watches, so a problem can be investigated after
// the fact (🎯T137 battery history, 🎯T347 connection history).
//
// The schema models facts, not any one query:
//
//	devices        one row per physical device: stable id, platform, alias
//	samples        one row per device per minute: charge, power, link
//	link_events    one row per change in a device's link to the Mac:
//	               connect, disconnect, authorisation, transport, port, speed
//
// All timestamps are Unix seconds, UTC. The views sample_log and
// event_log show the same rows with readable times and aliases.
package telemetry

import (
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// SampleRetention is how long per-minute samples are kept. A sample
	// carries a full native battery dump, so it is the bulky table.
	SampleRetention = 14 * 24 * time.Hour
	// EventRetention is how long link events are kept. A row is about
	// 200 bytes, so a quarter of a year costs little and lets a failing
	// port show up as a trend rather than a night's noise.
	EventRetention = 90 * 24 * time.Hour

	// pruneEvery spaces the retention sweeps: the sampler asks every tick.
	pruneEvery = time.Hour

	schemaVersion = 2
)

// DB is the shared telemetry database. Writers use it through the
// battery store and the link recorder; readers through Events, Flaps and
// ReadOnly. It is safe for concurrent use.
type DB struct {
	db   *sql.DB
	path string
	ro   *sql.DB // read-only pool for ReadOnly, opened on first use

	mu        sync.Mutex
	lastPrune time.Time
}

// Open opens (creating if needed) the database at path and brings its
// schema up to date. A file SQLite reports as corrupt is moved aside to
// path.corrupt-<timestamp> (with its WAL and shared-memory files), once,
// and a fresh database takes its place: the history in it is lost, but
// recording resumes, and the damaged file stays for inspection.
func Open(path string) (*DB, error) {
	d, err := openFile(path)
	if err == nil || !isCorrupt(err) {
		return d, err
	}
	moved, merr := setAsideCorrupt(path, time.Now())
	if merr != nil {
		return nil, fmt.Errorf("%w (and it could not be set aside: %v)", err, merr)
	}
	slog.Warn("telemetry: database is corrupt; moved it aside and starting a fresh one",
		"database", path, "moved_to", moved, "error", err)
	return openFile(path)
}

func openFile(path string) (*DB, error) {
	if path == "" {
		return nil, fmt.Errorf("telemetry: empty database path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("telemetry: mkdir: %w", err)
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(on)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("telemetry: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(4)
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("telemetry: migrate %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)
	return &DB{db: db, path: path}, nil
}

// isCorrupt reports whether err is SQLite saying the file is damaged
// (SQLITE_CORRUPT, SQLITE_NOTADB), as opposed to busy, locked or
// unreadable for some other reason, which must not cost the history.
func isCorrupt(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database disk image is malformed") ||
		strings.Contains(msg, "file is not a database") ||
		strings.Contains(msg, "(11)") && strings.Contains(msg, "corrupt") ||
		strings.Contains(msg, "(26)")
}

// setAsideCorrupt renames the database and its sidecar files to
// <path>.corrupt-<timestamp>[-wal|-shm] and returns the main file's new name.
func setAsideCorrupt(path string, now time.Time) (string, error) {
	suffix := ".corrupt-" + now.UTC().Format("20060102T150405Z")
	for _, ext := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(path + ext); err != nil {
			continue
		}
		if err := os.Rename(path+ext, path+suffix+ext); err != nil {
			return "", err
		}
	}
	return path + suffix, nil
}

// Close releases the database.
func (d *DB) Close() error {
	if d == nil || d.db == nil {
		return nil
	}
	if d.ro != nil {
		_ = d.ro.Close()
	}
	return d.db.Close()
}

// Path is the database file.
func (d *DB) Path() string {
	if d == nil {
		return ""
	}
	return d.path
}

// SQL exposes the handle to the stores built on this database.
func (d *DB) SQL() *sql.DB { return d.db }

func migrate(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v < 1 {
		for _, stmt := range schemaV1 {
			if _, err := db.Exec(stmt); err != nil {
				return fmt.Errorf("%w in %.60q", err, stmt)
			}
		}
		if _, err := db.Exec(`PRAGMA user_version = 1`); err != nil {
			return err
		}
	}
	if v < 2 {
		// One sample per device per second: the key that makes a re-import
		// of the old JSONL (a crash between its commit and the rename of
		// its directory) add nothing. Duplicates a v1 database may hold
		// are dropped, keeping the first.
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`DELETE FROM samples WHERE id NOT IN (SELECT min(id) FROM samples GROUP BY device_id, ts)`); err != nil {
			return fmt.Errorf("dedupe samples: %w", err)
		}
		if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS samples_device_ts_unique ON samples(device_id, ts)`); err != nil {
			return fmt.Errorf("unique samples key: %w", err)
		}
		if _, err := tx.Exec(`DROP INDEX IF EXISTS samples_device_ts`); err != nil {
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	// Views are cheap and may improve between versions: always recreate.
	for _, stmt := range views {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("%w in %.60q", err, stmt)
		}
	}
	return nil
}

var schemaV1 = []string{
	`CREATE TABLE IF NOT EXISTS devices (
		device_id  TEXT PRIMARY KEY,           -- serial (Android) or UDID (iOS)
		platform   TEXT NOT NULL DEFAULT '',   -- ios | android
		alias      TEXT NOT NULL DEFAULT '',   -- inventory alias when known
		first_seen INTEGER NOT NULL,
		last_seen  INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS samples (
		id            INTEGER PRIMARY KEY,
		device_id     TEXT NOT NULL REFERENCES devices(device_id),
		ts            INTEGER NOT NULL,        -- Unix seconds, UTC
		battery_level INTEGER,                 -- 0..100
		charging      INTEGER,                 -- 1 charging, 0 not
		power_source  TEXT,                    -- usb | ac | wireless | battery ...
		temperature_c REAL,
		transport     TEXT,                    -- usb | wireless | both; absent if unknown
		usb_speed     TEXT,                    -- live link speed, e.g. '5 Gb/s'; absent off USB
		usb_ceiling   TEXT,                    -- fastest speed ever seen for this device
		usb_port      TEXT,                    -- host USB port, e.g. '14:2.1'; absent off USB
		power         TEXT,                    -- JSON: spyder's power and lock reading
		details       TEXT                     -- JSON: the platform's native battery dump
	)`,
	`CREATE INDEX IF NOT EXISTS samples_device_ts ON samples(device_id, ts)`,
	`CREATE INDEX IF NOT EXISTS samples_ts ON samples(ts)`,
	`CREATE TABLE IF NOT EXISTS link_events (
		id             INTEGER PRIMARY KEY,
		device_id      TEXT NOT NULL REFERENCES devices(device_id),
		ts             INTEGER NOT NULL,       -- Unix seconds, UTC
		kind           TEXT NOT NULL,          -- connected | disconnected | transport_changed | port_changed | auth_changed | speed_changed
		source         TEXT NOT NULL,          -- adb | usbmux | sample | startup: which observer saw it
		transport      TEXT NOT NULL,          -- after: usb | wireless | both | none
		auth           TEXT NOT NULL DEFAULT '',  -- after: adb state (device, unauthorized, offline); '' for iOS
		usb_speed      TEXT NOT NULL DEFAULT '',  -- after
		usb_port       TEXT NOT NULL DEFAULT '',  -- after
		prev_transport TEXT NOT NULL,          -- before
		prev_auth      TEXT NOT NULL DEFAULT '',
		prev_usb_speed TEXT NOT NULL DEFAULT '',
		prev_usb_port  TEXT NOT NULL DEFAULT '',
		detail         TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS link_events_device_ts ON link_events(device_id, ts)`,
	`CREATE INDEX IF NOT EXISTS link_events_ts ON link_events(ts)`,
}

var views = []string{
	`DROP VIEW IF EXISTS sample_log`,
	`CREATE VIEW sample_log AS
		SELECT datetime(s.ts, 'unixepoch') AS at, d.alias, s.device_id, d.platform,
		       s.battery_level, s.charging, s.power_source, s.temperature_c,
		       s.transport, s.usb_speed, s.usb_ceiling, s.usb_port, s.ts
		FROM samples s JOIN devices d USING (device_id)`,
	`DROP VIEW IF EXISTS event_log`,
	`CREATE VIEW event_log AS
		SELECT datetime(e.ts, 'unixepoch') AS at, d.alias, e.device_id, e.kind,
		       e.prev_transport || ' -> ' || e.transport AS transport_change,
		       e.prev_auth || ' -> ' || e.auth AS auth_change,
		       e.prev_usb_speed || ' -> ' || e.usb_speed AS speed_change,
		       e.prev_usb_port || ' -> ' || e.usb_port AS port_change,
		       e.source, e.detail, e.ts
		FROM link_events e JOIN devices d USING (device_id)`,
}

// Touch records that a device exists and was seen at ts (Unix seconds). A
// non-empty alias or platform replaces what was stored.
func Touch(ex Execer, id, platform, alias string, ts int64) error {
	_, err := ex.Exec(`INSERT INTO devices (device_id, platform, alias, first_seen, last_seen)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET
			platform = CASE WHEN excluded.platform != '' THEN excluded.platform ELSE devices.platform END,
			alias    = CASE WHEN excluded.alias    != '' THEN excluded.alias    ELSE devices.alias END,
			last_seen = MAX(devices.last_seen, excluded.last_seen)`,
		id, platform, alias, ts, ts)
	return err
}

// Execer is a *sql.DB or *sql.Tx.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Prune deletes samples older than sampleRetention and link events older
// than EventRetention. It does the work at most once an hour; callers
// may ask every tick.
func (d *DB) Prune(now time.Time, sampleRetention time.Duration) error {
	d.mu.Lock()
	if !d.lastPrune.IsZero() && now.Sub(d.lastPrune) < pruneEvery {
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()
	if _, err := d.db.Exec(`DELETE FROM samples WHERE ts < ?`, now.Add(-sampleRetention).UTC().Unix()); err != nil {
		return fmt.Errorf("telemetry: prune samples: %w", err)
	}
	if _, err := d.db.Exec(`DELETE FROM link_events WHERE ts < ?`, now.Add(-EventRetention).UTC().Unix()); err != nil {
		return fmt.Errorf("telemetry: prune events: %w", err)
	}
	// The hour is spent only once the sweep has worked: a failure is
	// retried on the next tick, not skipped for an hour.
	d.mu.Lock()
	d.lastPrune = now
	d.mu.Unlock()
	return nil
}

// UnixCeil is t in Unix seconds, rounded up. Rows carry whole seconds, so
// an exclusive upper bound of "now" must reach the end of the current
// second or a row stamped in it would vanish from its own window.
func UnixCeil(t time.Time) int64 {
	u := t.UTC()
	n := u.Unix()
	if u.Nanosecond() > 0 {
		n++
	}
	return n
}

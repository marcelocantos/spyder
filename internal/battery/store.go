// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package battery

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/telemetry"
)

// DBFile is the telemetry database's name inside the store directory.
const DBFile = "telemetry.db"

// Store is the sample history, kept in the telemetry database
// (~/.spyder/telemetry.db). Before 🎯T347 it was daily JSONL files under
// ~/.spyder/battery/; ImportJSONL carries those over.
type Store struct {
	dir string
	db  *telemetry.DB
}

// Query selects samples from the store. Zero Since/Until mean no bound
// on that side. DeviceID, when set, matches Sample.DeviceID exactly.
type Query struct {
	Since    time.Time
	Until    time.Time
	DeviceID string
}

// Open opens the telemetry database in dir, creating it if needed.
func Open(dir string) (*Store, error) {
	if dir == "" {
		return nil, fmt.Errorf("battery: empty store dir")
	}
	db, err := telemetry.Open(filepath.Join(dir, DBFile))
	if err != nil {
		return nil, fmt.Errorf("battery: %w", err)
	}
	return &Store{dir: dir, db: db}, nil
}

// Dir returns the store root.
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// DB is the telemetry database underneath, shared with the link-event
// history and the read-only query verb.
func (s *Store) DB() *telemetry.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// Close releases the database.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	return s.db.Close()
}

// Append writes one sample.
func (s *Store) Append(sm Sample) error {
	if s == nil {
		return fmt.Errorf("battery: nil store")
	}
	return s.insert(s.db.SQL(), sm)
}

func (s *Store) insert(ex telemetry.Execer, sm Sample) error {
	if sm.TS.IsZero() {
		sm.TS = time.Now()
	}
	ts := sm.TS.UTC().Unix()
	if err := telemetry.Touch(ex, sm.DeviceID, sm.Platform, sm.Alias, ts); err != nil {
		return err
	}
	var power, details, source *string
	var temp *float64
	if sm.Power != nil {
		b, err := json.Marshal(sm.Power)
		if err != nil {
			return err
		}
		p := string(b)
		power = &p
		if sm.Power.Source != "" {
			source = &sm.Power.Source
		}
		temp = sm.Power.TemperatureC
	}
	if len(sm.Details) > 0 {
		b, err := json.Marshal(sm.Details)
		if err != nil {
			return err
		}
		d := string(b)
		details = &d
	}
	_, err := ex.Exec(`INSERT INTO samples
		(device_id, ts, battery_level, charging, power_source, temperature_c,
		 transport, usb_speed, usb_ceiling, usb_port, power, details)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		sm.DeviceID, ts, sm.BatteryLevel, sm.Charging, source, temp,
		nullString(sm.Transport), nullString(sm.USBSpeed), nullString(sm.USBCeiling), nullString(sm.USBPort),
		power, details)
	return err
}

func nullString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Query returns samples in [Since, Until), sorted by timestamp then
// device_id.
func (s *Store) Query(q Query) ([]Sample, error) {
	if s == nil {
		return nil, fmt.Errorf("battery: nil store")
	}
	var conds []string
	var args []any
	if !q.Since.IsZero() {
		conds = append(conds, "s.ts >= ?")
		args = append(args, q.Since.UTC().Unix())
	}
	if !q.Until.IsZero() {
		conds = append(conds, "s.ts < ?")
		args = append(args, telemetry.UnixCeil(q.Until))
	}
	if q.DeviceID != "" {
		conds = append(conds, "s.device_id = ?")
		args = append(args, q.DeviceID)
	}
	query := `SELECT s.ts, s.device_id, d.alias, d.platform, s.battery_level, s.charging,
		s.transport, s.usb_speed, s.usb_ceiling, s.usb_port, s.power, s.details
		FROM samples s JOIN devices d USING (device_id)`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY s.ts, s.device_id, s.id"
	rows, err := s.db.SQL().Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Sample
	for rows.Next() {
		var sm Sample
		var ts int64
		var level, charging sql.NullInt64
		var transport, speed, ceiling, port, power, details sql.NullString
		if err := rows.Scan(&ts, &sm.DeviceID, &sm.Alias, &sm.Platform, &level, &charging,
			&transport, &speed, &ceiling, &port, &power, &details); err != nil {
			return nil, err
		}
		sm.TS = time.Unix(ts, 0).UTC()
		if level.Valid {
			v := int(level.Int64)
			sm.BatteryLevel = &v
		}
		if charging.Valid {
			v := charging.Int64 != 0
			sm.Charging = &v
		}
		sm.Transport, sm.USBSpeed, sm.USBCeiling, sm.USBPort = transport.String, speed.String, ceiling.String, port.String
		if power.Valid {
			var p device.Power
			if json.Unmarshal([]byte(power.String), &p) == nil {
				sm.Power = &p
			}
		}
		if details.Valid {
			var m map[string]any
			if json.Unmarshal([]byte(details.String), &m) == nil {
				sm.Details = m
			}
		}
		out = append(out, sm)
	}
	return out, rows.Err()
}

// Prune deletes samples older than now-retention, and link events past
// their own retention. The sweep runs at most hourly.
func (s *Store) Prune(now time.Time, retention time.Duration) error {
	if s == nil {
		return fmt.Errorf("battery: nil store")
	}
	if retention <= 0 {
		return nil
	}
	return s.db.Prune(now, retention)
}

// ImportJSONL moves the pre-🎯T347 daily JSONL history in dir into the
// database, in one transaction, and returns how many samples it read.
// Malformed lines are skipped. Calling it again imports again, so the
// caller renames or removes dir once it succeeds.
func (s *Store) ImportJSONL(dir string) (int, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	var files []string
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		files = append(files, filepath.Join(dir, e.Name()))
	}
	sort.Strings(files)
	tx, err := s.db.SQL().Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	n := 0
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return 0, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var sm Sample
			if json.Unmarshal([]byte(line), &sm) != nil || sm.DeviceID == "" || sm.TS.IsZero() {
				continue
			}
			if err := s.insert(tx, sm); err != nil {
				_ = f.Close()
				return 0, err
			}
			n++
		}
		serr := sc.Err()
		_ = f.Close()
		if serr != nil {
			return 0, serr
		}
	}
	return n, tx.Commit()
}

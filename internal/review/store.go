// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// The facts of a review. They are state, not a queue: a run, the verdict on
// each step for each device it names, and where each device's pass stands.
// Every row is keyed by what it is: a step by its id in the checklist, never
// by its line or its text. The ticks in the checklist file are worked out
// from these rows (conduct.go, reconcile); nothing is "sent".
const schema = `
CREATE TABLE review_run (
    id INTEGER PRIMARY KEY,
    app TEXT NOT NULL,
    checklist TEXT NOT NULL,
    opened_at INTEGER NOT NULL,
    closed_at INTEGER,
    options TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX review_run_open ON review_run (app) WHERE closed_at IS NULL;
CREATE TABLE review_step (
    run INTEGER NOT NULL,
    step TEXT NOT NULL,
    device TEXT NOT NULL,
    section TEXT NOT NULL DEFAULT '',
    ord INTEGER NOT NULL DEFAULT 0,
    verdict TEXT NOT NULL DEFAULT 'none',
    decided_at INTEGER,
    ticked_by_run INTEGER NOT NULL DEFAULT 0,
    restarts INTEGER NOT NULL DEFAULT 0,
    cue_missing INTEGER NOT NULL DEFAULT 0,
    passed_by TEXT NOT NULL DEFAULT '',
    build TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run, step, device)
);
CREATE TABLE review_place (
    run INTEGER NOT NULL,
    device TEXT NOT NULL,
    step TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT 'step',
    walking INTEGER NOT NULL DEFAULT 0,
    heard TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run, device)
);
CREATE TABLE review_check (
    run INTEGER NOT NULL,
    step TEXT NOT NULL,
    device TEXT NOT NULL,
    n INTEGER NOT NULL,
    said TEXT NOT NULL,
    state TEXT NOT NULL,
    looked TEXT NOT NULL DEFAULT '',
    seen TEXT NOT NULL DEFAULT '',
    picture TEXT NOT NULL DEFAULT '',
    build TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL,
    PRIMARY KEY (run, step, device, n)
);
CREATE TABLE review_pass (
    run INTEGER NOT NULL,
    device TEXT NOT NULL,
    state TEXT NOT NULL,
    step TEXT NOT NULL DEFAULT '',
    why TEXT NOT NULL DEFAULT '',
    build TEXT NOT NULL DEFAULT '',
    heard INTEGER NOT NULL DEFAULT 0,
    begun_at INTEGER NOT NULL DEFAULT 0,
    ended_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (run, device)
);
CREATE TABLE review_press (
    run INTEGER NOT NULL,
    id TEXT NOT NULL,
    device TEXT NOT NULL,
    button TEXT NOT NULL,
    at INTEGER NOT NULL,
    PRIMARY KEY (run, id)
);
`

// A step's verdict for one device.
const (
	VerdictNone    = "none"
	VerdictPassed  = "passed"  // reached and left with "next"
	VerdictFinding = "finding" // something was said on it (slice 3)
	VerdictSkipped = "skipped" // "can't do this one now"
	VerdictByHand  = "by-hand" // cannot be done inside a run
)

// Where a pass stands: at a step, at a section's opening words, at a group
// of steps to do by hand, or past its last step.
const (
	KindStep   = "step"
	KindIntro  = "intro"
	KindByHand = "by-hand"
	KindDone   = "done"
	KindReport = "report" // what the machine pass found
)

// Who passed a step.
const (
	ByReviewer = "reviewer"
	ByMachine  = "machine" // every check it has was met in the machine pass
	ByNeeds    = "needs"   // the steps it restates have passed
)

// The states of a device's machine pass. No row: it has never been asked for.
const (
	PassArmed     = "armed"     // begins, once, when the app is next there
	PassRunning   = "running"   // the machine has the app
	PassRestoring = "restoring" // over, and the app has yet to be put back
	PassEnded     = "ended"
)

// Run is one review of one app.
type Run struct {
	ID        int64
	App       string
	Checklist string
	OpenedAt  time.Time
	Closed    bool
	ClosedAt  time.Time
	Options   RunOptions
}

// RunOptions are how a run is conducted. They are the run's, so that it is
// conducted the same way when the daemon has started again.
type RunOptions struct {
	// Quiet: nothing is spoken; the captions stay.
	Quiet bool `json:"quiet,omitempty"`
	// Owner is the spyder reservation the devices are held under, if any.
	Owner string `json:"owner,omitempty"`
	// Devices stand in for the configured ones: a checklist's word for a
	// device to the spyder name of what is used in its place. With any
	// given, the run reaches those and no others.
	Devices map[string]string `json:"devices,omitempty"`
}

// StepFact is one row of review_step.
type StepFact struct {
	Step, Device, Verdict string
	Decided               bool // the verdict was given in this run, not read from the file
	TickedByRun           bool
	Restarts              int
	By                    string // who passed it; empty when it was read from the file
	Build                 string // the build a machine verdict was seen on
}

// CheckFact is one row of review_check: a check's result, on a build.
type CheckFact struct {
	Result
	Build string
}

// PassFact is one row of review_pass.
type PassFact struct {
	State string
	// Step is the step the machine is on, or was on when the pass was cut
	// short; Why says what cut it short, and is empty for one that finished.
	Step, Why string
	Build     string
	// Heard says the game could be heard when the pass began, and is to be
	// heard again after it.
	Heard        bool
	Begun, Ended time.Time
}

// Place is one row of review_place.
type Place struct {
	Step    string
	Kind    string
	Walking bool
	// Heard is the section headings (by first step) already spoken, so a
	// section's prose is said once.
	Heard string
}

// Store is the conductor's database.
type Store struct {
	db   *database
	path string
	// wrote is told of every write that changed a row; nil for nobody.
	wrote func()
}

const schemaVersion = 1

// OpenStore opens (and migrates) the facts at path.
func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("review: %w", err)
	}
	dsn := (&url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath(),
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("review: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1) // the writes are small and serial
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("review: open %s: %w", path, err)
	}
	s := &Store{path: path}
	s.db = &database{DB: db, wrote: s.touched}
	return s, nil
}

func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	switch {
	case version > schemaVersion:
		return fmt.Errorf("its rows are version %d, and this spyder reads up to %d: it was written by a newer spyder", version, schemaVersion)
	case version == schemaVersion:
		return nil
	}
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// database is the driver with the two calls this file makes of it.
type database struct {
	*sql.DB
	wrote func()
}

// Exec runs one statement, and says so when it changed something.
func (d *database) Exec(query string, args ...any) error {
	res, err := d.DB.Exec(query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		d.wrote()
	}
	return nil
}

// row is one row of an answer, or the error that ended it.
type row struct {
	cells []any
	err   error
}

func (r row) Err() error { return r.err }

func (r row) Int64(i int) int64 {
	switch v := r.cells[i].(type) {
	case int64:
		return v
	case bool:
		if v {
			return 1
		}
	}
	return 0
}

func (r row) Text(i int) string {
	switch v := r.cells[i].(type) {
	case string:
		return v
	case []byte:
		return string(v)
	}
	return ""
}

// Rows is a query's rows. A failure is its last row.
func (d *database) Rows(query string, args ...any) iter.Seq[row] {
	return func(yield func(row) bool) {
		rows, err := d.DB.Query(query, args...)
		if err != nil {
			yield(row{err: err})
			return
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			yield(row{err: err})
			return
		}
		for rows.Next() {
			cells, into := make([]any, len(cols)), make([]any, len(cols))
			for i := range cells {
				into[i] = &cells[i]
			}
			if err := rows.Scan(into...); err != nil {
				yield(row{err: err})
				return
			}
			if !yield(row{cells: cells}) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(row{err: err})
		}
	}
}

func (s *Store) Close() error { return s.db.Close() }

// touched tells whoever watches that something a reader sees has changed,
// for what is not a row.
func (s *Store) touched() {
	if s.wrote != nil {
		s.wrote()
	}
}

const runColumns = `SELECT id, app, checklist, opened_at, closed_at, options FROM review_run`

func (s *Store) runs(where string, args ...any) ([]Run, error) {
	var out []Run
	for row := range s.db.Rows(runColumns+` `+where, args...) {
		if err := row.Err(); err != nil {
			return nil, err
		}
		r := Run{ID: row.Int64(0), App: row.Text(1), Checklist: row.Text(2), OpenedAt: time.Unix(row.Int64(3), 0)}
		if at := row.Int64(4); at != 0 {
			r.Closed, r.ClosedAt = true, time.Unix(at, 0)
		}
		if o := row.Text(5); o != "" {
			if err := json.Unmarshal([]byte(o), &r.Options); err != nil {
				return nil, fmt.Errorf("review: run %d's options: %w", r.ID, err)
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func one(runs []Run, err error) (*Run, error) {
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	return &runs[0], nil
}

// OpenRun returns the app's open run, or nil.
func (s *Store) OpenRun(app string) (*Run, error) {
	return one(s.runs(`WHERE app = ? AND closed_at IS NULL ORDER BY id DESC LIMIT 1`, app))
}

// Run returns a run, open or closed, or nil.
func (s *Store) Run(id int64) (*Run, error) { return one(s.runs(`WHERE id = ?`, id)) }

// LastRun returns the app's newest run, open or closed, or nil.
func (s *Store) LastRun(app string) (*Run, error) {
	return one(s.runs(`WHERE app = ? ORDER BY id DESC LIMIT 1`, app))
}

// OpenRuns is every open run.
func (s *Store) OpenRuns() ([]Run, error) { return s.runs(`WHERE closed_at IS NULL ORDER BY id`) }

// NewRun opens a run. An app has one open run: a second is an error.
func (s *Store) NewRun(app, checklist string, opt RunOptions, now time.Time) (*Run, error) {
	if open, err := s.OpenRun(app); err != nil {
		return nil, err
	} else if open != nil {
		return nil, fmt.Errorf("review: run %d of %s is still open", open.ID, app)
	}
	raw, err := json.Marshal(opt)
	if err != nil {
		return nil, err
	}
	if err := s.db.Exec(`INSERT INTO review_run (app, checklist, opened_at, options) VALUES (?, ?, ?, ?)`, app, checklist, now.Unix(), string(raw)); err != nil {
		return nil, err
	}
	run, err := s.OpenRun(app)
	if err == nil && run == nil {
		err = errors.New("review: the new run cannot be read back")
	}
	return run, err
}

// CloseRun closes a run. Its rows stay: "what did build 19 fail on" has an
// answer.
func (s *Store) CloseRun(id int64, now time.Time) error {
	return s.db.Exec(`UPDATE review_run SET closed_at = ? WHERE id = ? AND closed_at IS NULL`, now.Unix(), id)
}

// Ensure makes sure a step has a row for a device, and keeps its section
// and order current with the file.
func (s *Store) Ensure(run int64, step, device, section string, ord int, verdict string) error {
	if err := s.db.Exec(`INSERT OR IGNORE INTO review_step (run, step, device, section, ord, verdict) VALUES (?, ?, ?, ?, ?, ?)`,
		run, step, device, section, ord, verdict); err != nil {
		return err
	}
	return s.db.Exec(`UPDATE review_step SET section = ?, ord = ? WHERE run = ? AND step = ? AND device = ? AND (section <> ? OR ord <> ?)`,
		section, ord, run, step, device, section, ord)
}

// SetVerdict records a verdict. decided is false for one read from the file
// (a box ticked by hand), true for one the reviewer gave in this run.
func (s *Store) SetVerdict(run int64, step, device, verdict string, decided bool, now time.Time) error {
	if decided {
		by := ""
		if verdict == VerdictPassed {
			by = ByReviewer
		}
		return s.SetPassed(run, step, device, verdict, by, "", now)
	}
	return s.db.Exec(`UPDATE review_step SET verdict = ?, decided_at = NULL, passed_by = '', build = '' WHERE run = ? AND step = ? AND device = ?`,
		verdict, run, step, device)
}

// SetPassed records a verdict given in this run, with who gave it and the
// build it was seen on.
func (s *Store) SetPassed(run int64, step, device, verdict, by, build string, now time.Time) error {
	return s.db.Exec(`UPDATE review_step SET verdict = ?, decided_at = ?, passed_by = ?, build = ? WHERE run = ? AND step = ? AND device = ?`,
		verdict, now.Unix(), by, build, run, step, device)
}

// SetChecks records what became of a step's checks, in place of what was
// recorded before.
func (s *Store) SetChecks(run int64, step, device, build string, rs []Result, now time.Time) error {
	if err := s.DropChecks(run, step, device); err != nil {
		return err
	}
	for i, r := range rs {
		if err := s.db.Exec(`INSERT INTO review_check (run, step, device, n, said, state, looked, seen, picture, build, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			run, step, device, i, r.Said, r.State, r.Looked, r.Seen, r.Picture, build, now.Unix()); err != nil {
			return err
		}
	}
	return nil
}

// DropChecks forgets what was seen of a step.
func (s *Store) DropChecks(run int64, step, device string) error {
	return s.db.Exec(`DELETE FROM review_check WHERE run = ? AND step = ? AND device = ?`, run, step, device)
}

// Checks is every check's result in a run, in order, by step and device.
func (s *Store) Checks(run int64) (map[string]map[string][]CheckFact, error) {
	out := map[string]map[string][]CheckFact{}
	for row := range s.db.Rows(`SELECT step, device, said, state, looked, seen, picture, build FROM review_check WHERE run = ? ORDER BY step, device, n`, run) {
		if err := row.Err(); err != nil {
			return nil, err
		}
		step, device := row.Text(0), row.Text(1)
		if out[step] == nil {
			out[step] = map[string][]CheckFact{}
		}
		out[step][device] = append(out[step][device], CheckFact{Build: row.Text(7),
			Result: Result{Said: row.Text(2), State: row.Text(3), Looked: row.Text(4), Seen: row.Text(5), Picture: row.Text(6)}})
	}
	return out, nil
}

// Passes is every device's machine pass in a run.
func (s *Store) Passes(run int64) (map[string]PassFact, error) {
	out := map[string]PassFact{}
	for row := range s.db.Rows(`SELECT device, state, step, why, build, heard, begun_at, ended_at FROM review_pass WHERE run = ?`, run) {
		if err := row.Err(); err != nil {
			return nil, err
		}
		out[row.Text(0)] = PassFact{State: row.Text(1), Step: row.Text(2), Why: row.Text(3), Build: row.Text(4),
			Heard: row.Int64(5) != 0, Begun: time.Unix(row.Int64(6), 0), Ended: time.Unix(row.Int64(7), 0)}
	}
	return out, nil
}

// SetPass records where a device's machine pass stands.
func (s *Store) SetPass(run int64, device string, p PassFact) error {
	heard := 0
	if p.Heard {
		heard = 1
	}
	at := func(t time.Time) int64 {
		if t.IsZero() {
			return 0
		}
		return t.Unix()
	}
	return s.db.Exec(`INSERT INTO review_pass (run, device, state, step, why, build, heard, begun_at, ended_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (run, device) DO UPDATE SET state = excluded.state, step = excluded.step, why = excluded.why, build = excluded.build,
			heard = excluded.heard, begun_at = excluded.begun_at, ended_at = excluded.ended_at`,
		run, device, p.State, p.Step, p.Why, p.Build, heard, at(p.Begun), at(p.Ended))
}

// Pressed records a press by its caller's id. It is false for one that was
// recorded before.
func (s *Store) Pressed(run int64, id, device, button string, now time.Time) (bool, error) {
	res, err := s.db.DB.Exec(`INSERT OR IGNORE INTO review_press (run, id, device, button, at) VALUES (?, ?, ?, ?, ?)`, run, id, device, button, now.Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetTicked records whether this run ticked a step's box: it unticks only
// what it ticked.
func (s *Store) SetTicked(run int64, step string, ticked bool) error {
	v := 0
	if ticked {
		v = 1
	}
	return s.db.Exec(`UPDATE review_step SET ticked_by_run = ? WHERE run = ? AND step = ?`, v, run, step)
}

// NoteRestart counts an app restart against the step it happened in.
func (s *Store) NoteRestart(run int64, step, device string) error {
	return s.db.Exec(`UPDATE review_step SET restarts = restarts + 1 WHERE run = ? AND step = ? AND device = ?`, run, step, device)
}

// Steps is every step fact of a run, keyed by step id then device.
func (s *Store) Steps(run int64) (map[string]map[string]StepFact, error) {
	out := map[string]map[string]StepFact{}
	var err error
	for row := range s.db.Rows(`SELECT step, device, verdict, decided_at IS NOT NULL, ticked_by_run, restarts, passed_by, build FROM review_step WHERE run = ?`, run) {
		if err = row.Err(); err != nil {
			break
		}
		f := StepFact{Step: row.Text(0), Device: row.Text(1), Verdict: row.Text(2), Decided: row.Int64(3) != 0,
			TickedByRun: row.Int64(4) != 0, Restarts: int(row.Int64(5)), By: row.Text(6), Build: row.Text(7)}
		if out[f.Step] == nil {
			out[f.Step] = map[string]StepFact{}
		}
		out[f.Step][f.Device] = f
	}
	return out, err
}

// PlaceOf is where a device's pass stands; ok is false before it began.
func (s *Store) PlaceOf(run int64, device string) (p Place, ok bool, err error) {
	for row := range s.db.Rows(`SELECT step, kind, walking, heard FROM review_place WHERE run = ? AND device = ?`, run, device) {
		if err = row.Err(); err != nil {
			break
		}
		p, ok = Place{Step: row.Text(0), Kind: row.Text(1), Walking: row.Int64(2) != 0, Heard: row.Text(3)}, true
	}
	return p, ok, err
}

// SetPlace records where a device's pass stands.
func (s *Store) SetPlace(run int64, device string, p Place) error {
	w := 0
	if p.Walking {
		w = 1
	}
	return s.db.Exec(`INSERT INTO review_place (run, device, step, kind, walking, heard) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (run, device) DO UPDATE SET step = excluded.step, kind = excluded.kind, walking = excluded.walking, heard = excluded.heard`,
		run, device, p.Step, p.Kind, w, p.Heard)
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package stayawake reads and restores Android's "stay awake while
// plugged in" setting on lab devices (🎯T318).
//
// Lab phones with a PIN stay usable only while stay-awake keeps them
// from sleeping after the owner unlocked them once: a phone that sleeps
// comes back behind its keyguard and drops out of the lab pool until
// someone types the PIN. Agent rigs clear the setting at teardown
// (`svc power stayon false`), so spyder owns it: it reads the setting on
// a short cycle and puts it back when anything clears it.
package stayawake

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Setting is the global setting svc power stayon writes.
const Setting = "stay_on_while_plugged_in"

// Battery-plug bits Android ORs into Setting (BatteryManager.BATTERY_PLUGGED_*).
const (
	PluggedAC       = 1
	PluggedUSB      = 2
	PluggedWireless = 4
	PluggedDock     = 8
)

// DefaultValue is what spyder restores when it has never seen the
// device's own value: every plug source, as `svc power stayon true` sets
// (AC, USB and wireless) plus dock.
const DefaultValue = PluggedAC | PluggedUSB | PluggedWireless | PluggedDock

// Covers reports whether value v keeps the device awake on every plug
// source want names. A rig's `svc power stayon usb` writes 2 over an
// owner's 15: not off, but no longer awake on AC or dock, so it does not
// cover.
func Covers(v, want int) bool { return v != 0 && v&want == want }

// Learn widens want with every plug source the device has been seen to
// stay awake on: its current value and every value in its settings
// history. The owner's value is the widest one; rigs only narrow or
// clear it.
func Learn(want, current int, history []Change) int {
	want |= current
	for _, c := range history {
		want |= c.Old | c.New
	}
	return want
}

// Adb runs adb with the given arguments (including -s SERIAL).
type Adb func(ctx context.Context, args ...string) ([]byte, error)

// Read returns the device's current Setting value.
func Read(ctx context.Context, adb Adb, serial string) (int, error) {
	out, err := adb(ctx, "-s", serial, "shell", "settings get global "+Setting)
	if err != nil {
		return 0, err
	}
	v := strings.TrimSpace(string(out))
	if v == "null" || v == "" {
		return 0, nil // never set: Android treats it as off
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("unexpected %s value %q", Setting, v)
	}
	return n, nil
}

// Write sets Setting to v.
func Write(ctx context.Context, adb Adb, serial string, v int) error {
	out, err := adb(ctx, "-s", serial, "shell", "settings put global "+Setting+" "+strconv.Itoa(v))
	if err != nil {
		return err
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return fmt.Errorf("settings put: %s", msg)
	}
	return nil
}

// Change is one entry from Android's settings history for Setting.
type Change struct {
	At      time.Time `json:"at"`
	Old     int       `json:"old"`
	New     int       `json:"new"`
	Package string    `json:"package,omitempty"` // "android" for svc power stayon
}

// historyScript prints the history block for Setting. The full
// `dumpsys settings` runs to tens of thousands of lines; grep on the
// device keeps the transfer small. Android keeps the last few changes.
const historyScript = `dumpsys settings | grep -A 24 "History (` + Setting + `)"`

// History reads the recent changes to Setting, oldest first. now and loc
// place the year-less device timestamps; lab devices share the Mac's
// time zone.
func History(ctx context.Context, adb Adb, serial string, now time.Time, loc *time.Location) ([]Change, error) {
	out, err := adb(ctx, "-s", serial, "shell", historyScript)
	if err != nil {
		return nil, err
	}
	return ParseHistory(string(out), now, loc), nil
}

// ParseHistory parses the lines after "History (stay_on_while_plugged_in)":
//
//	time:12-13 18:25:09.543 mode:update oldValue:2 newValue:0 package:android
//
// It stops at the first line that is not a history entry, and returns
// the entries sorted oldest first.
func ParseHistory(out string, now time.Time, loc *time.Location) []Change {
	var changes []Change
	in := false
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "History (") {
			in = strings.Contains(line, "("+Setting+")")
			continue
		}
		if !in {
			continue
		}
		if !strings.HasPrefix(line, "time:") {
			in = false
			continue
		}
		c, ok := parseEntry(line, now, loc)
		if ok {
			changes = append(changes, c)
		}
	}
	// Android lists newest last on most builds; sort to be sure.
	for i := 1; i < len(changes); i++ {
		for j := i; j > 0 && changes[j].At.Before(changes[j-1].At); j-- {
			changes[j], changes[j-1] = changes[j-1], changes[j]
		}
	}
	return changes
}

func parseEntry(line string, now time.Time, loc *time.Location) (Change, bool) {
	fields := map[string]string{}
	// time:MM-DD HH:MM:SS.mmm has a space inside the value.
	rest := strings.TrimPrefix(line, "time:")
	date, rest, ok := strings.Cut(rest, " ")
	if !ok {
		return Change{}, false
	}
	clock, rest, _ := strings.Cut(rest, " ")
	for _, f := range strings.Fields(rest) {
		k, v, ok := strings.Cut(f, ":")
		if ok {
			fields[k] = v
		}
	}
	if fields["mode"] != "update" && fields["mode"] != "insert" {
		return Change{}, false
	}
	at, err := deviceTime(date+" "+clock, now, loc)
	if err != nil {
		return Change{}, false
	}
	c := Change{At: at, Package: fields["package"]}
	c.Old, _ = strconv.Atoi(fields["oldValue"]) // "null" reads as 0 (off)
	c.New, err = strconv.Atoi(fields["newValue"])
	if err != nil {
		return Change{}, false
	}
	return c, true
}

// deviceTime parses "MM-DD HH:MM:SS.mmm" in loc, choosing the year that
// puts it at or before now (a December entry read in January is last
// year's).
func deviceTime(s string, now time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.Local
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05.000", strconv.Itoa(now.In(loc).Year())+"-"+s, loc)
	if err != nil {
		return time.Time{}, err
	}
	if t.After(now.Add(24 * time.Hour)) {
		t = t.AddDate(-1, 0, 0)
	}
	return t, nil
}

// LastClear returns the most recent change that turned the setting off
// or narrowed it (dropped a plug source), if any.
func LastClear(changes []Change) (Change, bool) {
	for i := len(changes) - 1; i >= 0; i-- {
		if changes[i].Old != 0 && !Covers(changes[i].New, changes[i].Old) {
			return changes[i], true
		}
	}
	return Change{}, false
}

// Asleep reports whether the screen is off and whether the device is
// still unlocked (inside the grace period before its keyguard locks).
// It reads `dumpsys power` and `dumpsys trust` in one round trip.
func Asleep(ctx context.Context, adb Adb, serial string) (asleep, unlocked bool, err error) {
	out, err := adb(ctx, "-s", serial, "shell",
		`dumpsys power | grep -E "mWakefulness="; dumpsys trust | grep "(current)"`)
	if err != nil {
		return false, false, err
	}
	return ParseAsleep(string(out))
}

// ParseAsleep parses Asleep's output.
func ParseAsleep(out string) (asleep, unlocked bool, err error) {
	wake, locked := "", ""
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "mWakefulness=") && wake == "":
			wake = strings.TrimPrefix(line, "mWakefulness=")
		case strings.Contains(line, "(current)") && strings.Contains(line, "deviceLocked="):
			_, v, _ := strings.Cut(line, "deviceLocked=")
			locked, _, _ = strings.Cut(v, ",")
			locked = strings.TrimSpace(locked)
		}
	}
	if wake == "" {
		return false, false, fmt.Errorf("no wakefulness in dumpsys power")
	}
	return wake != "Awake", locked == "0", nil
}

// Wake wakes the screen. spyder calls it only on a device whose
// stay-awake it has just restored and that is still unlocked, so the
// phone comes back before its keyguard locks behind the PIN.
func Wake(ctx context.Context, adb Adb, serial string) error {
	_, err := adb(ctx, "-s", serial, "shell", "input keyevent KEYCODE_WAKEUP")
	return err
}

// Status is what spyder knows about one managed device's stay-awake, as
// shown on device rows and device_state.
type Status struct {
	// Value is the setting as last read; Want is the value spyder keeps.
	Value int `json:"value"`
	Want  int `json:"want"`
	// Restores counts the times spyder put the setting back since the
	// daemon started.
	Restores       int        `json:"restores,omitempty"`
	LastRestoredAt *time.Time `json:"last_restored_at,omitempty"`
	// LastClearedAt and LastClearedBy say when the setting was last
	// cleared and who spyder thinks did it.
	LastClearedAt *time.Time `json:"last_cleared_at,omitempty"`
	LastClearedBy string     `json:"last_cleared_by,omitempty"`
	// Woke is true when spyder woke the screen after the last restore,
	// before the keyguard locked.
	Woke bool `json:"woke,omitempty"`
	// Error is the last failure to read or restore the setting.
	Error string `json:"error,omitempty"`
	// CheckedAt is when spyder last read the setting.
	CheckedAt time.Time `json:"checked_at"`
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package inventory resolves symbolic device names (e.g. "iPad") to
// platform-specific UUIDs. Backed by a JSON file at ~/.spyder/inventory.json.
//
// The store re-reads the file when its size or mtime changes, so edits to
// inventory.json take effect without restarting the daemon.
package inventory

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/paths"
)

// iOS hardware UDID: 8 hex, dash, 16 hex. Emitted by `ios list` (go-ios)
// and `xcrun xctrace list devices`.
var iosHardwareUDID = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{16}$`)

// Standard UUID (8-4-4-4-12). iOS 17+ CoreDevice UUIDs from devicectl
// follow this form.
var standardUUID = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// Entry records a known device with its platform-specific identifiers.
type Entry struct {
	Alias string `json:"alias"`
	// Short is an optional compact label for dense UI (the battery
	// chart). Alias remains the canonical identifier for tools and
	// scripts.
	Short         string `json:"short,omitempty"`
	Platform      string `json:"platform"`                 // "ios" or "android"
	IOSUUID       string `json:"ios_uuid,omitempty"`       // go-ios / xctrace
	IOSCoreDevice string `json:"ios_coredevice,omitempty"` // devicectl
	AndroidSerial string `json:"android_serial,omitempty"` // adb
	// ExecutablePath is the binary spyder launches for a platform="desktop"
	// entry; it doubles as the desktop "device id" (analogous to ios_uuid /
	// android_serial). WorkingDir optionally overrides the launched process's
	// cwd (default: the binary's own directory).
	ExecutablePath string `json:"executable_path,omitempty"`
	WorkingDir     string `json:"working_dir,omitempty"`
	Notes          string `json:"notes,omitempty"`
	// ExpectedPresent marks a fleet device that should trigger needs_attention when absent (🎯T99.6).
	ExpectedPresent bool              `json:"expected_present,omitempty"`
	Tags            []string          `json:"tags,omitempty"`  // free-form labels for selector matching
	Attrs           map[string]string `json:"attrs,omitempty"` // key/value pairs for exact-match selector predicates
	// USBMax is an optional seed for the USB speed ceiling (🎯T131.1),
	// e.g. "5 Gb/s". Spyder's persist file under ~/.spyder/ is the
	// source of truth; this field does not ratchet down a higher
	// observed ceiling and is never written back here.
	USBMax string `json:"usb_max,omitempty"`
}

// Store holds the inventory, reloaded from disk when inventory.json changes.
type Store struct {
	mu      sync.Mutex
	entries []Entry
	// Last successfully applied inventory.json identity (size + mtime).
	// fileSize == -1 means the file was missing at last check.
	fileMod  time.Time
	fileSize int64

	// recheck, when positive, limits how often inventory.json is checked
	// (🎯T168). Every reservation, alias and resolve call looks the
	// inventory up; with recheck set, at most one caller per interval
	// checks the file, outside the lock, while the others answer from
	// the loaded entries, so a slow filesystem cannot queue them. Zero
	// (the default) checks the file on every lookup.
	recheck    time.Duration
	loaded     bool
	checkedAt  time.Time
	refreshing bool
}

// SetRecheckInterval limits how often the file is checked for changes
// once it has been loaded; see Store.recheck. The daemon uses one second.
func (s *Store) SetRecheckInterval(d time.Duration) {
	s.mu.Lock()
	s.recheck = d
	s.mu.Unlock()
}

// syncLocked brings entries up to date before a read. Callers hold s.mu;
// it may release and reacquire it while checking the file.
func (s *Store) syncLocked() {
	if s.recheck <= 0 || !s.loaded {
		s.loadLocked()
		return
	}
	if s.refreshing || time.Since(s.checkedAt) < s.recheck {
		return
	}
	s.refreshing = true
	s.checkedAt = time.Now()
	mod, size := s.fileMod, s.fileSize
	s.mu.Unlock()
	entries, newMod, newSize, changed := readInventoryIfChanged(mod, size)
	s.mu.Lock()
	if changed {
		s.entries, s.fileMod, s.fileSize = entries, newMod, newSize
	}
	s.refreshing = false
}

// New creates an empty inventory store.
func New() *Store { return &Store{fileSize: -1} }

// Path returns the on-disk location of the inventory file.
func (s *Store) Path() string { return paths.InventoryPath() }

// Lookup finds an entry by alias (case-insensitive) or by any known UUID.
func (s *Store) Lookup(ref string) (Entry, bool) {
	e, ok, err := s.Resolve(ref)
	return e, ok && err == nil
}

// Resolve is Lookup that says when a reference is ambiguous: it is one
// entry's alias and another entry's hardware id. Such a reference names
// two devices, and whichever came first in the file used to win, so an
// entry given another device's serial as its alias could take that
// device's place. An ambiguous reference resolves to nothing, with an
// error naming both entries.
func (s *Store) Resolve(ref string) (Entry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()

	var found []Entry
	for _, e := range s.entries {
		if strings.EqualFold(e.Alias, ref) ||
			e.IOSUUID == ref ||
			e.IOSCoreDevice == ref ||
			e.AndroidSerial == ref {
			found = append(found, e)
		}
	}
	switch len(found) {
	case 0:
		return Entry{}, false, nil
	case 1:
		return found[0], true, nil
	}
	return Entry{}, false, fmt.Errorf("device reference %q is ambiguous in the inventory: it matches %q and %q (an alias must not equal another device's id, and no two entries may share an alias or id)", ref, found[0].Alias, found[1].Alias)
}

// ByAlias returns the entry whose alias is exactly alias (case folded).
// It never matches a hardware id, so it answers "what does this name
// mean now" without the id of one device standing in for another's name.
// Two entries with the same alias are an error.
func (s *Store) ByAlias(alias string) (Entry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()

	var found []Entry
	for _, e := range s.entries {
		if strings.EqualFold(e.Alias, alias) {
			found = append(found, e)
		}
	}
	switch len(found) {
	case 0:
		return Entry{}, false, nil
	case 1:
		return found[0], true, nil
	}
	return Entry{}, false, fmt.Errorf("alias %q is used by %d inventory entries", alias, len(found))
}

// ClaimsOf lists the aliases of entries that hold id as a hardware id
// or, wrongly, as their alias. A pinned id is safe to act on only when
// this is at most the one entry it was pinned from.
func (s *Store) ClaimsOf(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()

	var out []string
	for _, e := range s.entries {
		if strings.EqualFold(e.Alias, id) || e.IOSUUID == id || e.IOSCoreDevice == id || e.AndroidSerial == id {
			out = append(out, e.Alias)
		}
	}
	return out
}

// ClassifyRaw echoes a raw identifier back as an Entry with the input
// placed in the field that best matches its format. Use when Lookup
// misses — callers (e.g. the resolve tool) can treat any input as a
// pass-through identifier rather than erroring.
func ClassifyRaw(raw string) Entry {
	switch {
	case iosHardwareUDID.MatchString(raw):
		return Entry{Platform: "ios", IOSUUID: raw}
	case standardUUID.MatchString(raw):
		return Entry{Platform: "ios", IOSCoreDevice: raw}
	default:
		return Entry{Platform: "android", AndroidSerial: raw}
	}
}

// AliasFor returns the alias registered for a UUID, or "" if unknown.
func (s *Store) AliasFor(uuid string) string {
	if e, ok := s.entryByUUID(uuid); ok {
		return e.Alias
	}
	return ""
}

// DisplayName returns Short if set, otherwise Alias, or "" if unknown.
func (s *Store) DisplayName(uuid string) string {
	if e, ok := s.entryByUUID(uuid); ok {
		return e.DisplayName()
	}
	return ""
}

// DisplayName is Short if set, otherwise Alias.
func (e Entry) DisplayName() string {
	if s := strings.TrimSpace(e.Short); s != "" {
		return s
	}
	return e.Alias
}

func (s *Store) entryByUUID(uuid string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	for _, e := range s.entries {
		if e.IOSUUID == uuid || e.IOSCoreDevice == uuid || e.AndroidSerial == uuid {
			return e, true
		}
	}
	return Entry{}, false
}

// Entries returns a snapshot of all inventory entries. Used by the
// selector resolver to build the candidate list.
func (s *Store) Entries() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	out := make([]Entry, len(s.entries))
	copy(out, s.entries)
	return out
}

// loadLocked reloads ~/.spyder/inventory.json when its size or mtime
// differs from the last successful load. Callers must hold s.mu.
//
// Missing file → empty inventory. Unreadable or invalid JSON keeps the
// previous snapshot (so a half-written editor save does not blank aliases).
func (s *Store) loadLocked() {
	entries, mod, size, changed := readInventoryIfChanged(s.fileMod, s.fileSize)
	if changed {
		s.entries, s.fileMod, s.fileSize = entries, mod, size
	}
	s.loaded = true
	s.checkedAt = time.Now()
}

// readInventoryIfChanged reads inventory.json when its size or mtime
// differs from (mod, size). Missing file → empty inventory (size -1).
// Unreadable or invalid JSON reports no change, keeping the previous
// snapshot (so a half-written editor save does not blank aliases).
func readInventoryIfChanged(mod time.Time, size int64) ([]Entry, time.Time, int64, bool) {
	path := paths.InventoryPath()
	fi, err := os.Stat(path)
	if err != nil {
		// Gone or never present.
		return nil, time.Time{}, -1, size != -1 || !mod.IsZero()
	}
	newMod, newSize := fi.ModTime(), fi.Size()
	if size == newSize && mod.Equal(newMod) {
		return nil, mod, size, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, mod, size, false // keep previous snapshot
	}
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, mod, size, false // keep previous snapshot (mid-write / syntax error)
	}
	return entries, newMod, newSize, true
}

// StableAndroidID excludes endpoints whose next connection may be a
// different phone, including adb's mDNS TLS service names.
func StableAndroidID(id string) bool {
	return id != "" && !strings.Contains(id, ":") && !strings.Contains(strings.ToLower(id), "_adb-tls-")
}

// Personal reports whether the owner uses this device as their own.
func (e Entry) Personal() bool {
	return e.Attrs["availability"] == "personal-daily" || slices.Contains(e.Tags, "personal")
}

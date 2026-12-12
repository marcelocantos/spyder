// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// buildLedger is the durable record of the builds spyder installed
// (🎯T315): for each app on each device, which artifact and when it was
// built. Every install goes through installOn, so installs made by an
// agent, a pending action or a standing order all land here, and a
// standing order knows what a pending action just put on the device.
// It outlives the daemon, unlike artifactRecord, which ensure_session
// uses to distrust anything installed before it started.
type buildLedger struct {
	path string
	mu   sync.Mutex
	m    map[string]ledgerEntry
}

type ledgerEntry struct {
	Device      string    `json:"device"`
	BundleID    string    `json:"bundle_id"`
	Path        string    `json:"path"`
	Fingerprint string    `json:"fingerprint"`
	BuiltAt     time.Time `json:"built_at"`
	InstalledAt time.Time `json:"installed_at"`
}

// openBuildLedger loads the ledger at path. An unreadable file is
// treated as empty: the cost is one redundant install, never a skipped one.
func openBuildLedger(path string) *buildLedger {
	l := &buildLedger{path: path, m: map[string]ledgerEntry{}}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &l.m)
		if l.m == nil {
			l.m = map[string]ledgerEntry{}
		}
	}
	return l
}

func ledgerKey(id, bundleID string) string { return id + "|" + bundleID }

// note records an install of the artifact at path.
func (l *buildLedger) note(id, bundleID, path string) {
	if l == nil || bundleID == "" {
		return
	}
	fp, err := artifactFingerprint(path)
	if err != nil {
		return
	}
	built, err := artifactBuiltAt(path)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.m[ledgerKey(id, bundleID)] = ledgerEntry{Device: id, BundleID: bundleID, Path: path, Fingerprint: fp, BuiltAt: built, InstalledAt: time.Now()}
	_ = l.saveLocked()
}

func (l *buildLedger) last(id, bundleID string) (ledgerEntry, bool) {
	if l == nil {
		return ledgerEntry{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.m[ledgerKey(id, bundleID)]
	return e, ok
}

func (l *buildLedger) saveLocked() error {
	if l.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(l.m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.path)
}

// artifactBuiltAt is when a build was made: the modification time of a
// file, or the newest of a bundle's files.
func artifactBuiltAt(path string) (time.Time, error) {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}, err
	}
	if !info.IsDir() {
		return info.ModTime(), nil
	}
	newest := info.ModTime()
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, err
	}
	return newest, nil
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
)

// buildLedger is the durable record of the builds spyder installed
// (🎯T315): for each app on each device, which artifact and when it was
// built. Every install goes through installOn, so installs made by an
// agent, a pending action or a standing order all land here, and a
// standing order knows what a pending action just put on the device.
// It outlives the daemon, unlike artifactRecord, which ensure_session
// uses to distrust anything installed before it started.
//
// An entry is written only after every part of the install is on the
// device, and it names the bytes that were sent, not whatever is at the
// path afterwards.
type buildLedger struct {
	path string
	mu   sync.Mutex
	m    map[string]ledgerEntry
	// loadErr is why the file could not be read at start, when it could
	// not. The ledger then starts empty, and says so.
	loadErr error
}

type ledgerEntry struct {
	Device         string    `json:"device"`
	BundleID       string    `json:"bundle_id"`
	Path           string    `json:"path"`
	Fingerprint    string    `json:"fingerprint"`
	BuiltAt        time.Time `json:"built_at"`
	InstalledAt    time.Time `json:"installed_at,omitzero"`
	VerifiedSHA256 string    `json:"verified_sha256,omitempty"` // APK observed independently on the device
	VerifiedPath   string    `json:"verified_path,omitempty"`   // where the device kept that APK
	// Incomplete marks an install whose app went on but whose expansion
	// files did not: the device holds the app, and the build still has to
	// be installed again.
	Incomplete bool `json:"incomplete,omitempty"`
}

// installedBuild is what the ledger records about an artifact: the
// path it was built at, its fingerprint and its build time.
type installedBuild struct {
	Path        string
	Fingerprint string
	BuiltAt     time.Time
}

// obbMark separates the artifact's fingerprint from its OBB files' in a
// build's fingerprint.
const obbMark = "|obb:"

// identifyBuild reads a build's identity as it is on disk now. A build
// is the artifact and, for an APK, its expansion files (the ones listed
// in parts, or else the ones beside it): an OBB that arrives late or is
// rebuilt makes it a different build, built when its newest part was.
func identifyBuild(path string, parts []string) (installedBuild, error) {
	fp, err := artifactFingerprint(path)
	if err != nil {
		return installedBuild{}, err
	}
	built, err := artifactBuiltAt(path)
	if err != nil {
		return installedBuild{}, err
	}
	obbs, err := device.ExpansionParts(path, parts)
	if err != nil {
		return installedBuild{}, err
	}
	for _, o := range obbs {
		info, err := os.Stat(o.Local)
		if err != nil {
			return installedBuild{}, err
		}
		fp += fmt.Sprintf("%s%s:%s:%d:%d", obbMark, o.Kind, filepath.Base(o.Local), info.Size(), info.ModTime().UnixNano())
		if info.ModTime().After(built) {
			built = info.ModTime()
		}
	}
	return installedBuild{Path: path, Fingerprint: fp, BuiltAt: built}, nil
}

// openBuildLedger loads the ledger at path. A file that is there but
// cannot be read or decoded is not silently treated as empty: the error
// is logged and kept (Err), and an undecodable file is moved aside
// instead of being overwritten by the next install, so what it held can
// be recovered. Starting empty costs redundant installs and, on iOS, the
// record a downgrade check relies on, which is why it is said out loud.
func openBuildLedger(path string) *buildLedger {
	l := &buildLedger{path: path, m: map[string]ledgerEntry{}}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return l
	case err != nil:
		l.loadErr = fmt.Errorf("read %s: %w", path, err)
	default:
		if err := json.Unmarshal(b, &l.m); err != nil {
			aside := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
			l.loadErr = fmt.Errorf("decode %s: %w", path, err)
			if rerr := os.Rename(path, aside); rerr == nil {
				l.loadErr = fmt.Errorf("decode %s: %w (moved aside to %s)", path, err, aside)
			}
		}
		if l.m == nil {
			l.m = map[string]ledgerEntry{}
		}
	}
	if l.loadErr != nil {
		slog.Error("build ledger unreadable; starting with no record of installed builds", "error", l.loadErr)
	}
	return l
}

// Err is why the ledger started empty although its file was there.
func (l *buildLedger) Err() error {
	if l == nil {
		return nil
	}
	return l.loadErr
}

func ledgerKey(id, bundleID string) string { return id + "|" + bundleID }

// record writes that b was installed as bundleID on id. The entry is kept
// in memory even when the file cannot be written, so a failed write does
// not make a standing order install the same build again; the error is
// returned for the caller to show.
func (l *buildLedger) record(id, bundleID string, b installedBuild, incomplete bool) error {
	if l == nil || bundleID == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.m[ledgerKey(id, bundleID)] = ledgerEntry{Device: id, BundleID: bundleID, Path: b.Path, Fingerprint: b.Fingerprint, BuiltAt: b.BuiltAt, InstalledAt: time.Now(), Incomplete: incomplete}
	if err := l.saveLocked(); err != nil {
		return fmt.Errorf("record the install in %s: %w", l.path, err)
	}
	return nil
}

// reconcile commits an observation only if no install or adoption wrote
// while the device was being read. A failed save must be retried, never
// mistaken for a durable proof on the next check.
func (l *buildLedger) reconcile(before, observed ledgerEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := ledgerKey(observed.Device, observed.BundleID)
	cur, had := l.m[key]
	if cur != before {
		return errors.New("the install record changed during verification")
	}
	if cur == observed {
		return nil
	}
	l.m[key] = observed
	if err := l.saveLocked(); err != nil {
		if had {
			l.m[key] = cur
		} else {
			delete(l.m, key)
		}
		return fmt.Errorf("save verified build: %w", err)
	}
	return nil
}

// note records the artifact at path, as it is now, as installed. It is
// for a caller that vouches the device already holds it (adopt).
func (l *buildLedger) note(id, bundleID, path string) error {
	if l == nil {
		return nil
	}
	b, err := identifyBuild(path, nil)
	if err != nil {
		return err
	}
	return l.record(id, bundleID, b, false)
}

// adoption is one write made by adopt, and what it replaced.
type adoption struct {
	id, bundleID string
	wrote        ledgerEntry
	prev         ledgerEntry
	had          bool
}

// adopt records b as installed on id, on the caller's word that the
// device already holds it, and returns what is needed to take exactly
// that write back.
func (l *buildLedger) adopt(id, bundleID string, b installedBuild) (adoption, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := ledgerKey(id, bundleID)
	a := adoption{id: id, bundleID: bundleID}
	a.prev, a.had = l.m[key]
	a.wrote = ledgerEntry{Device: id, BundleID: bundleID, Path: b.Path, Fingerprint: b.Fingerprint, BuiltAt: b.BuiltAt, InstalledAt: time.Now()}
	l.m[key] = a.wrote
	if err := l.saveLocked(); err != nil {
		if a.had {
			l.m[key] = a.prev
		} else {
			delete(l.m, key)
		}
		return adoption{}, fmt.Errorf("record the adopted build in %s: %w", l.path, err)
	}
	return a, nil
}

// revoke takes an adoption back, but only if the ledger still holds
// that adoption's own write. An install that finished meanwhile wrote a
// newer, true record, and that one stays.
func (l *buildLedger) revoke(a adoption) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := ledgerKey(a.id, a.bundleID)
	if cur, ok := l.m[key]; !ok || cur != a.wrote {
		return nil
	}
	if a.had {
		l.m[key] = a.prev
	} else {
		delete(l.m, key)
	}
	return l.saveLocked()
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

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
)

// An unattended install sends a private copy of the build, never the
// build's own files (🎯T315). A build directory is rewritten in place by
// the next build, so the bytes at a path can change between the moment an
// install was decided and the end of the transfer; the device would then
// hold a mix, or the ledger would name a build that was never sent. The
// copy cannot change, and the ledger records the identity the copy was
// taken from.

// buildSettle is how long a build's newest file must have been untouched
// before it is copied, so a build that is still being written is not
// taken half-made. A variable so tests can shorten it.
var buildSettle = 2 * time.Second

// snapshotAttempts bounds retries when the build changes during the copy.
const snapshotAttempts = 3

// errBuildMoving says the build never held still long enough to copy.
var errBuildMoving = errors.New("the build is still being written")

// buildSnapshots maps the path of each live copy to the identity of the
// build it was taken from, so installOn can record the right build.
type buildSnapshots struct {
	mu sync.Mutex
	m  map[string]installedBuild
}

func (s *buildSnapshots) add(path string, b installedBuild) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]installedBuild{}
	}
	s.m[path] = b
}

func (s *buildSnapshots) forget(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, path)
}

func (s *buildSnapshots) source(path string) (installedBuild, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.m[path]
	return b, ok
}

// buildSnapshot is one private copy.
type buildSnapshot struct {
	// Path is the copy of the artifact; Parts are the copies of its OBB
	// files, in the order given or found.
	Path  string
	Parts []string
	// Source is the identity of the build the copy was taken from.
	Source installedBuild
	dir    string
}

// snapshotRoot is where copies live. It is emptied when the handler
// first uses it: a copy left by a daemon that stopped mid-install is of
// no use to anyone.
func (h *Handler) snapshotRoot() (string, error) {
	h.snapshotOnce.Do(func() {
		root := h.snapshotDir
		if root == "" {
			root, h.snapshotErr = os.MkdirTemp("", "spyder-builds-")
			h.snapshotDir = root
			return
		}
		_ = os.RemoveAll(root)
		h.snapshotErr = os.MkdirAll(root, 0o700)
	})
	return h.snapshotDir, h.snapshotErr
}

// SetSnapshotDir says where private copies of builds are kept.
func (h *Handler) SetSnapshotDir(dir string) { h.snapshotDir = dir }

// snapshotBuild copies the artifact at src, and the OBB files that go
// with it, to a private directory and returns the copy with the identity
// of what was copied. It waits for a build that was written moments ago
// to settle, and takes the copy again when the build changed while it was
// being copied; a build that never holds still is errBuildMoving. The
// caller removes the copy with drop.
func (h *Handler) snapshotBuild(ctx context.Context, src string, parts []string) (*buildSnapshot, error) {
	root, err := h.snapshotRoot()
	if err != nil {
		return nil, fmt.Errorf("snapshot directory: %w", err)
	}
	for range snapshotAttempts {
		before, err := identifyBuild(src)
		if err != nil {
			return nil, err
		}
		if wait := buildSettle - time.Since(before.BuiltAt); wait > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		obbs, err := device.ExpansionParts(src, parts)
		if err != nil {
			return nil, err
		}
		dir, err := os.MkdirTemp(root, "build-")
		if err != nil {
			return nil, err
		}
		snap := &buildSnapshot{Path: filepath.Join(dir, filepath.Base(src)), Source: before, dir: dir}
		err = copyTree(src, snap.Path)
		var partPrints []string
		for _, o := range obbs {
			if err != nil {
				break
			}
			fp, ferr := artifactFingerprint(o.Local)
			if ferr != nil {
				err = ferr
				break
			}
			partPrints = append(partPrints, fp)
			// Unity's sibling name is kept, so the OBBs are found beside
			// the copied APK exactly as they were beside the original.
			dst := filepath.Join(dir, filepath.Base(o.Local))
			snap.Parts = append(snap.Parts, dst)
			err = copyTree(o.Local, dst)
		}
		if err != nil {
			_ = os.RemoveAll(dir)
			if errors.Is(err, fs.ErrNotExist) {
				continue // a file vanished mid-copy: the build is being rewritten
			}
			return nil, fmt.Errorf("copy %s: %w", filepath.Base(src), err)
		}
		after, err := identifyBuild(src)
		stable := err == nil && after.Fingerprint == before.Fingerprint
		for i, o := range obbs {
			fp, ferr := artifactFingerprint(o.Local)
			stable = stable && ferr == nil && fp == partPrints[i]
		}
		if !stable {
			_ = os.RemoveAll(dir)
			continue
		}
		h.snapshots.add(snap.Path, before)
		return snap, nil
	}
	return nil, errBuildMoving
}

// drop removes a copy.
func (h *Handler) dropSnapshot(s *buildSnapshot) {
	if s == nil {
		return
	}
	h.snapshots.forget(s.Path)
	_ = os.RemoveAll(s.dir)
}

// copyTree copies a file or a directory tree, keeping modes and symbolic
// links. Files are cloned where the filesystem can (APFS), so a copy of
// a large build on the same volume costs nothing.
func copyTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return copyEntry(src, dst, info)
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, fi.Mode().Perm()|0o700)
		}
		return copyEntry(p, target, fi)
	})
}

func copyEntry(src, dst string, info fs.FileInfo) error {
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		link, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(link, dst)
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", src)
	}
	if cloneFile(src, dst) == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/androidobb"
	"github.com/marcelocantos/spyder/internal/device"
)

// An unattended install sends a private copy of the build, never the
// build's own files (🎯T315). A build directory is rewritten in place by
// the next build, so the bytes at a path can change between the moment an
// install was decided and the end of the transfer; the device would then
// hold a mix, or the ledger would name a build that was never sent. The
// copy cannot change, it is what says which app and version is being
// installed, and the ledger records the identity it was taken from. It
// is compared with the build by content when it is taken, and with
// itself by content immediately before it is sent.

// buildSettle is how long a build's newest file must have been untouched
// before it is copied, so a build that is still being written is not
// taken half-made.
var buildSettle = 2 * time.Second

// snapshotAttempts bounds retries when the build changes during the copy.
const snapshotAttempts = 3

// errBuildMoving says the build never held still long enough to read.
var errBuildMoving = errors.New("the build is still being written")

// buildIdentity is what a build says it is.
type buildIdentity struct {
	BundleID    string
	VersionCode string
}

// apkIdentity reads an APK's package and versionCode. A variable so
// tests can read their stand-in APKs without aapt.
var apkIdentity = device.ReadAPKIdentity

// readArtifactIdentity reads what the artifact at path says it is, from
// its own bytes.
func readArtifactIdentity(path string) (buildIdentity, error) {
	switch platformForArtifact(path) {
	case "android":
		a, err := apkIdentity(path)
		if err != nil {
			return buildIdentity{}, err
		}
		version := a.LongVersionCode
		if version == "" {
			version = a.VersionCode
		}
		return buildIdentity{BundleID: a.Package, VersionCode: version}, nil
	case "ios":
		bundle, err := iosBundleIDFromApp(path)
		if err != nil {
			return buildIdentity{}, err
		}
		// CFBundleVersion is what the device reports for the installed
		// app, so the two can be ordered.
		return buildIdentity{BundleID: bundle, VersionCode: iosBundleVersionFromApp(path)}, nil
	}
	return buildIdentity{}, fmt.Errorf("%s is not an .apk or .app", path)
}

// buildInfo is one consistent reading of a build: which bytes
// (installedBuild) and what they say they are.
type buildInfo struct {
	installedBuild
	buildIdentity
}

// describeBuild reads a build's fingerprint and its identity as one
// reading: the fingerprint is taken before and after the identity is
// read, and a build that changed in between is errBuildMoving, so a
// bundle id or version is never paired with the fingerprint of other
// bytes.
func describeBuild(path string, parts []string) (buildInfo, error) {
	before, err := identifyBuild(path, parts)
	if err != nil {
		return buildInfo{}, err
	}
	// What a fingerprint was read as is remembered, so a check of an
	// unchanged build never runs aapt or plutil again.
	identityCache.mu.Lock()
	id, cached := identityCache.m[before.Fingerprint]
	identityCache.mu.Unlock()
	if !cached {
		if id, err = readArtifactIdentity(path); err != nil {
			return buildInfo{}, err
		}
	}
	after, err := identifyBuild(path, parts)
	if err != nil || after.Fingerprint != before.Fingerprint {
		return buildInfo{}, errBuildMoving
	}
	if !cached {
		identityCache.mu.Lock()
		identityCache.m[before.Fingerprint] = id
		identityCache.mu.Unlock()
	}
	return buildInfo{installedBuild: before, buildIdentity: id}, nil
}

// identityCache remembers what a build's fingerprint was read as.
var identityCache = struct {
	mu sync.Mutex
	m  map[string]buildIdentity
}{m: map[string]buildIdentity{}}

// buildSnapshot is one private copy.
type buildSnapshot struct {
	// Path is the copy of the artifact; Parts are the copies of its OBB
	// files.
	Path  string
	Parts []string
	// Source is the identity of the build the copy was taken from, and
	// buildIdentity is what the copy itself says it is.
	Source installedBuild
	buildIdentity
	dir string
	// digest is the copy's content digest when it was taken (treeDigest).
	digest string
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

// snapshotBuild copies the build at src (the artifact and the OBB files
// that go with it) to a private directory. It waits for a build that was
// written moments ago to settle, and takes the copy again when the build
// changed while it was being copied; a build that never holds still is
// errBuildMoving. The copy then answers for itself: it has the files and
// sizes the build had, and its own bytes name the app and version the
// build was read as. The caller removes the copy with dropSnapshot.
func (h *Handler) snapshotBuild(ctx context.Context, src string, parts []string) (*buildSnapshot, error) {
	root, err := h.snapshotRoot()
	if err != nil {
		return nil, fmt.Errorf("snapshot directory: %w", err)
	}
	// A build path that is a link is followed once, here: the copy is of
	// what it points at.
	given := src
	if real, err := filepath.EvalSymlinks(src); err == nil {
		src = real
	}
	for attempt := range snapshotAttempts {
		before, err := describeBuild(src, parts)
		if errors.Is(err, errBuildMoving) {
			if !pauseCtx(ctx, buildSettle) {
				return nil, ctx.Err()
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if wait := buildSettle - time.Since(before.BuiltAt); wait > 0 {
			slog.Info("build copy: waiting for a build that was just written to settle", "build", src, "wait", wait.Round(time.Millisecond), "attempt", attempt+1)
			if !pauseCtx(ctx, wait) {
				return nil, ctx.Err()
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
		snap := &buildSnapshot{Path: filepath.Join(dir, filepath.Base(src)), Source: before.installedBuild, dir: dir}
		snap.Source.Path = given
		err = copyTree(src, snap.Path)
		for _, o := range obbs {
			if err != nil {
				break
			}
			// Unity's sibling name is kept, so the OBBs are found beside
			// the copied APK exactly as they were beside the original.
			dst := filepath.Join(dir, filepath.Base(o.Local))
			snap.Parts = append(snap.Parts, dst)
			err = copyTree(o.Local, dst)
		}
		if err == nil {
			err = snap.matches(src, obbs)
		}
		if err == nil {
			// The build must not have moved while it was copied.
			if after, aerr := identifyBuild(src, parts); aerr != nil || after.Fingerprint != before.Fingerprint {
				err = errBuildMoving
			}
		}
		if err == nil {
			snap.buildIdentity, err = readArtifactIdentity(snap.Path)
			if err == nil && snap.buildIdentity != before.buildIdentity {
				err = fmt.Errorf("the copy says it is %s version %q but the build was read as %s version %q", snap.BundleID, snap.VersionCode, before.BundleID, before.VersionCode)
			}
		}
		if err == nil {
			// Every link checked again where it now lives: a link that
			// stayed inside the build at its old place must stay inside
			// the copy at its new one.
			err = linksStayInside(dir)
		}
		if err == nil {
			snap.digest, err = treeDigest(dir)
		}
		switch {
		case err == nil:
			return snap, nil
		case errors.Is(err, errBuildMoving), errors.Is(err, fs.ErrNotExist):
			_ = os.RemoveAll(dir) // rewritten under the copy: take it again
			continue
		}
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("copy %s: %w", filepath.Base(src), err)
	}
	return nil, errBuildMoving
}

// matches reports whether the copy is, byte for byte, the build: the
// same files, modes and links, with the same contents.
func (s *buildSnapshot) matches(src string, obbs []androidobb.File) error {
	want, err := treeDigest(src)
	if err != nil {
		return err
	}
	got, err := treeDigest(s.Path)
	if err != nil {
		return err
	}
	if want != got {
		return errBuildMoving
	}
	for i, o := range obbs {
		a, err := treeDigest(o.Local)
		if err != nil {
			return err
		}
		b, err := treeDigest(s.Parts[i])
		if err != nil {
			return err
		}
		if a != b {
			return errBuildMoving
		}
	}
	return nil
}

// intact reports whether the copy is still, byte for byte, what it was
// when it was taken. It is asked immediately before the copy is sent.
func (s *buildSnapshot) intact() error {
	digest, err := treeDigest(s.dir)
	if err != nil {
		return fmt.Errorf("the private copy of the build is unreadable: %w", err)
	}
	if digest != s.digest {
		return errors.New("the private copy of the build changed after it was taken")
	}
	return nil
}

// treeDigest is a digest of a file or tree: the relative name, kind and
// permissions of everything in it, the target of every link and the
// contents of every file. Two trees with the same digest hold the same
// bytes under the same names.
func treeDigest(path string) (string, error) {
	sum := sha256.New()
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(path, p)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			fmt.Fprintf(sum, "d %q\n", rel)
		case fi.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			fmt.Fprintf(sum, "l %q %q\n", rel, link)
		default:
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			content := sha256.New()
			n, err := io.Copy(content, f)
			if err != nil {
				return err
			}
			// Only whether it can be executed: a clone and a plain copy
			// agree on that, and it is what an install cares about.
			fmt.Fprintf(sum, "f %q %v %d %x\n", rel, fi.Mode().Perm()&0o111 != 0, n, content.Sum(nil))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// linksStayInside checks every symbolic link under root, followed to
// where it really leads, against root itself.
func linksStayInside(root string) error {
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return fmt.Errorf("in the copy, %s is a symbolic link that cannot be followed: %v", p, err)
		}
		rel, err := filepath.Rel(rootReal, real)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("in the copy, %s leads to %s, outside it", p, real)
		}
		return nil
	})
}

// dropSnapshot removes a copy.
func (h *Handler) dropSnapshot(s *buildSnapshot) {
	if s != nil {
		_ = os.RemoveAll(s.dir)
	}
}

// pauseCtx waits d or until ctx ends; it reports false when ctx ended.
func pauseCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// copyTree copies a file or a directory tree, keeping modes and the
// symbolic links that stay inside the tree. Files are cloned where the
// filesystem can (APFS), so a copy of a large build on the same volume
// costs nothing.
func copyTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return copyEntry(src, src, dst, info)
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
		return copyEntry(src, p, target, fi)
	})
}

// copyEntry copies one file or link of the tree rooted at root. A link
// is kept only when it is relative and resolves inside the tree, as a
// framework's Versions/Current does. An absolute link, or one that
// climbs out, would leave the copy pointing at files that can still
// change (or at anything else on the host), so the build is refused.
func copyEntry(root, src, dst string, info fs.FileInfo) error {
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		link, err := os.Readlink(src)
		if err != nil {
			return err
		}
		outside := fmt.Errorf("%s is a symbolic link to %s, which is not inside the build; a build must be self-contained", src, link)
		if filepath.IsAbs(link) || src == root {
			return outside
		}
		// Where the link really leads, followed through every link on
		// the way, not where its text appears to point: a link to a
		// second link that leaves the build leaves the build.
		real, err := filepath.EvalSymlinks(src)
		if err != nil {
			// Not wrapped: a dangling link is a broken build, not a file
			// that vanished because the build is being rewritten.
			return fmt.Errorf("%s is a symbolic link to %s, which cannot be followed: %v", src, link, err)
		}
		rootReal, err := filepath.EvalSymlinks(root)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(rootReal, real)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return outside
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

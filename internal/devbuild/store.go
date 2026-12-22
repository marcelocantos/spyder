// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package devbuild keeps the latest published development build of each
// Android app, so a running dev build can see it is behind and pull the new
// one over its own app channel (🎯T345).
//
// Layout, under paths.Base()/builds/android:
//
//	<package>/current.json   the publication: version, sha256, size, time
//	<package>/<sha256>.apk   its bytes, mode 0600
//
// `spyder publish-build` is the only writer. It copies the APK in, then
// replaces current.json atomically, so a reader sees the old publication or
// the new one, never a half. Neither an app nor a URL can name a file: the
// app sends its package (the session key) and the hash it was offered, and
// the store serves bytes only when that hash is the current publication.
package devbuild

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// MaxSize bounds a published APK. A dev build bigger than this is a mistake
// worth hearing about, not bytes to stream to a phone.
const MaxSize = 512 << 20

// MaxChunk bounds one build_chunk reply, well under the channel's 16 MiB
// frame limit. With the channel's bound on handlers running at once
// (appchannel.maxAppRequestsTotal) it bounds what serving builds may hold.
const MaxChunk = 1 << 20

// Build is one publication. It is the offer an app sees.
type Build struct {
	Package   string `json:"package" msgpack:"package"`
	Version   int64  `json:"version" msgpack:"version"`
	SHA256    string `json:"sha256" msgpack:"sha256"`
	Size      int64  `json:"size" msgpack:"size"`
	Published int64  `json:"published" msgpack:"published"` // unix ms
}

var (
	packageName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`)
	digest      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ErrNone means no build is published for the package.
var ErrNone = errors.New("no build published")

// ValidPackage reports whether p is an Android package name. Every path the
// store builds from a package passes this first, so a hello cannot walk out
// of the store.
func ValidPackage(p string) bool { return len(p) <= 255 && packageName.MatchString(p) }

func (b Build) valid() error {
	switch {
	case !ValidPackage(b.Package):
		return fmt.Errorf("invalid package %q", b.Package)
	case b.Version < 1 || b.Version > 1<<62:
		return fmt.Errorf("invalid version %d", b.Version)
	case !digest.MatchString(b.SHA256):
		return errors.New("invalid sha256")
	case b.Size < 1 || b.Size > MaxSize:
		return fmt.Errorf("invalid size %d", b.Size)
	case b.Published < 1:
		return errors.New("invalid publication time")
	}
	return nil
}

// Store is the build directory for one platform.
type Store struct{ Root string }

func (s Store) dir(pkg string) string { return filepath.Join(s.Root, pkg) }

// Current returns the publication for pkg, or ErrNone.
func (s Store) Current(pkg string) (Build, error) {
	if !ValidPackage(pkg) {
		return Build{}, fmt.Errorf("invalid package %q", pkg)
	}
	data, err := os.ReadFile(filepath.Join(s.dir(pkg), "current.json"))
	if errors.Is(err, os.ErrNotExist) {
		return Build{}, ErrNone
	}
	if err != nil {
		return Build{}, err
	}
	var b Build
	if err := json.Unmarshal(data, &b); err != nil {
		return Build{}, fmt.Errorf("current.json: %w", err)
	}
	if err := b.valid(); err != nil {
		return Build{}, fmt.Errorf("current.json: %w", err)
	}
	if b.Package != pkg {
		return Build{}, fmt.Errorf("current.json names %q, not %q", b.Package, pkg)
	}
	return b, nil
}

// Stamp returns a value that changes whenever pkg's publication may have
// changed (current.json's mtime and size), without reading it.
func (s Store) Stamp(pkg string) string {
	if !ValidPackage(pkg) {
		return ""
	}
	fi, err := os.Stat(filepath.Join(s.dir(pkg), "current.json"))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d/%d", fi.ModTime().UnixNano(), fi.Size())
}

// ReadChunk returns up to n bytes at offset of pkg's current build, which
// must have the given hash. A superseded hash is refused, so an app never
// splices two builds into one file.
func (s Store) ReadChunk(pkg, sha string, offset, n int64) ([]byte, error) {
	b, err := s.Current(pkg)
	if err != nil {
		return nil, err
	}
	if sha != b.SHA256 {
		return nil, errors.New("build superseded")
	}
	if offset < 0 || offset > b.Size {
		return nil, fmt.Errorf("offset %d outside 0..%d", offset, b.Size)
	}
	if n <= 0 || n > MaxChunk {
		n = MaxChunk
	}
	n = min(n, b.Size-offset)
	root, err := os.OpenRoot(s.dir(pkg))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(b.SHA256 + ".apk")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() != b.Size {
		return nil, errors.New("published file does not match its publication")
	}
	buf := make([]byte, n)
	// ReadAt returns io.EOF with a full read that ends at the file's end, and
	// a shorter count with any error: the file shrank or failed. Serve only
	// bytes actually read, never the buffer's zero padding.
	got, err := f.ReadAt(buf, offset)
	if int64(got) != n {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("published file short at %d: %w", offset+int64(got), err)
	}
	return buf, nil
}

// Identity is what the publisher reads from an APK's manifest.
type Identity struct {
	Package string
	Version int64
}

// Publish copies apk into the store as pkg's current build. A version not
// above the current one is refused unless force is set: an app ignores an
// older build, so publishing one is almost always a mistake (the lab uses it
// to prove that refusal). Everything that can be checked before the copy is,
// and concurrent publishers of one package take turns (an flock on the
// package directory), so the version check and the switch are one step.
func (s Store) Publish(apk string, id Identity, force bool, now time.Time) (Build, error) {
	if !ValidPackage(id.Package) {
		return Build{}, fmt.Errorf("invalid package %q", id.Package)
	}
	if id.Version < 1 || id.Version > 1<<62 {
		return Build{}, fmt.Errorf("invalid version %d", id.Version)
	}
	src, err := os.Open(apk)
	if err != nil {
		return Build{}, err
	}
	defer src.Close()
	fi, err := src.Stat()
	if err != nil {
		return Build{}, err
	}
	if !fi.Mode().IsRegular() || fi.Size() < 1 || fi.Size() > MaxSize {
		return Build{}, fmt.Errorf("%s: not a regular file of 1..%d bytes", apk, int64(MaxSize))
	}
	dir := s.dir(id.Package)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Build{}, err
	}
	unlock, err := lockDir(dir)
	if err != nil {
		return Build{}, err
	}
	defer unlock()
	if prev, err := s.Current(id.Package); err == nil && id.Version <= prev.Version && !force {
		return Build{}, fmt.Errorf("version %d is not above the published %d (stamp a newer versionCode, or -force)",
			id.Version, prev.Version)
	}
	tmp, err := os.CreateTemp(dir, ".incoming-*")
	if err != nil {
		return Build{}, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(src, MaxSize+1))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Build{}, err
	}
	b := Build{Package: id.Package, Version: id.Version, SHA256: hex.EncodeToString(h.Sum(nil)),
		Size: size, Published: now.UnixMilli()}
	if err := b.valid(); err != nil {
		return Build{}, err
	}
	if size != fi.Size() {
		return Build{}, fmt.Errorf("%s changed while it was copied (%d bytes, then %d)", apk, fi.Size(), size)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, b.SHA256+".apk")); err != nil {
		return Build{}, err
	}
	data, _ := json.MarshalIndent(b, "", "  ")
	if err := writeAtomic(filepath.Join(dir, "current.json"), append(data, '\n')); err != nil {
		return Build{}, err
	}
	// Only the current build is served; older bytes are dead weight.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, ".apk") && name != b.SHA256+".apk" {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	return b, nil
}

// lockDir takes an exclusive flock on dir/.publish.lock until unlock.
func lockDir(dir string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, ".publish.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".current-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

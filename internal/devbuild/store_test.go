// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package devbuild

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeAPK(t *testing.T, body []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPublishServesChunksOfTheCurrentBuildOnly(t *testing.T) {
	s := Store{Root: t.TempDir()}
	const pkg = "com.squz.tiltbuggy.dev"
	if _, err := s.Current(pkg); !errors.Is(err, ErrNone) {
		t.Fatalf("empty store: %v", err)
	}
	body := bytes.Repeat([]byte("apk!"), 3000)
	b, err := s.Publish(writeAPK(t, body), Identity{pkg, 100}, false, time.UnixMilli(5))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if b.SHA256 != hex.EncodeToString(sum[:]) || b.Size != int64(len(body)) || b.Version != 100 {
		t.Fatalf("publication %+v", b)
	}
	if got, err := s.Current(pkg); err != nil || got != b {
		t.Fatalf("current %+v %v", got, err)
	}
	var out []byte
	for off := int64(0); off < b.Size; {
		c, err := s.ReadChunk(pkg, b.SHA256, off, 5000)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c...)
		off += int64(len(c))
	}
	if !bytes.Equal(out, body) {
		t.Fatal("chunks do not reassemble the build")
	}
	if c, err := s.ReadChunk(pkg, b.SHA256, b.Size, 10); err != nil || len(c) != 0 {
		t.Fatalf("read at end: %d %v", len(c), err)
	}

	// A lower or equal version is refused unless forced.
	if _, err := s.Publish(writeAPK(t, []byte("older")), Identity{pkg, 99}, false, time.UnixMilli(6)); err == nil {
		t.Fatal("published a lower version without force")
	}
	next, err := s.Publish(writeAPK(t, []byte("newer build")), Identity{pkg, 101}, false, time.UnixMilli(7))
	if err != nil {
		t.Fatal(err)
	}
	// The superseded hash is no longer served, and its bytes are gone.
	if _, err := s.ReadChunk(pkg, b.SHA256, 0, 10); err == nil {
		t.Fatal("served a superseded build")
	}
	if _, err := os.Stat(filepath.Join(s.Root, pkg, b.SHA256+".apk")); !os.IsNotExist(err) {
		t.Fatalf("old bytes kept: %v", err)
	}
	if c, err := s.ReadChunk(pkg, next.SHA256, 0, 0); err != nil || string(c) != "newer build" {
		t.Fatalf("new build: %q %v", c, err)
	}
	fi, _ := os.Stat(filepath.Join(s.Root, pkg, next.SHA256+".apk"))
	if fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("published bytes readable by others: %v", fi.Mode())
	}
}

func TestStoreRefusesPathsFromThePeer(t *testing.T) {
	s := Store{Root: t.TempDir()}
	for _, pkg := range []string{"", "..", "../etc", "com/evil", "com.x/../y", "nodots", ".com.x"} {
		if _, err := s.Current(pkg); err == nil || errors.Is(err, ErrNone) {
			t.Errorf("Current(%q) = %v, want invalid", pkg, err)
		}
		if _, err := s.ReadChunk(pkg, "00", 0, 1); err == nil {
			t.Errorf("ReadChunk(%q) succeeded", pkg)
		}
	}
}

func TestReadChunkRefusesBytesThatDoNotMatchThePublication(t *testing.T) {
	s := Store{Root: t.TempDir()}
	const pkg = "com.example.app"
	b, err := s.Publish(writeAPK(t, []byte("0123456789")), Identity{pkg, 1}, false, time.UnixMilli(1))
	if err != nil {
		t.Fatal(err)
	}
	// Truncated on disk: refuse rather than serve a short build.
	if err := os.WriteFile(filepath.Join(s.Root, pkg, b.SHA256+".apk"), []byte("01234"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadChunk(pkg, b.SHA256, 0, 10); err == nil {
		t.Fatal("served a file whose size differs from the publication")
	}
}

// Publish refuses what it can see is wrong before it copies a byte or
// creates the package's directory.
func TestPublishValidatesBeforeCopying(t *testing.T) {
	s := Store{Root: t.TempDir()}
	apk := filepath.Join(t.TempDir(), "a.apk")
	if err := os.WriteFile(apk, []byte("apk"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, try := range map[string]func() error{
		"version 0": func() error {
			_, err := s.Publish(apk, Identity{Package: "com.a.b", Version: 0}, false, time.Now())
			return err
		},
		"bad package": func() error {
			_, err := s.Publish(apk, Identity{Package: "../x", Version: 1}, false, time.Now())
			return err
		},
		"directory": func() error {
			_, err := s.Publish(t.TempDir(), Identity{Package: "com.a.b", Version: 1}, false, time.Now())
			return err
		},
		"empty file": func() error {
			empty := filepath.Join(t.TempDir(), "e.apk")
			_ = os.WriteFile(empty, nil, 0o600)
			_, err := s.Publish(empty, Identity{Package: "com.a.b", Version: 1}, false, time.Now())
			return err
		},
	} {
		if try() == nil {
			t.Errorf("%s: published", name)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Root, "com.a.b")); !os.IsNotExist(err) {
		t.Fatalf("a refused publish left %v", err)
	}
}

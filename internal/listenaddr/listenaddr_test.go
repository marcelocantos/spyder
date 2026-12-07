// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package listenaddr

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolve_Precedence(t *testing.T) {
	if got := Resolve("--addr", "env", "persisted", "fallback"); got != "--addr" {
		t.Fatalf("explicit: %q", got)
	}
	if got := Resolve("", "env", "persisted", "fallback"); got != "env" {
		t.Fatalf("env: %q", got)
	}
	if got := Resolve("", "", "127.0.0.1:4040", "fallback"); got != "127.0.0.1:4040" {
		t.Fatalf("persisted: %q", got)
	}
	// 🎯T290: a remembered address beyond loopback is never reused.
	for _, stale := range []string{":3134", "0.0.0.0:3030", "[::]:3030", "192.168.1.10:3030"} {
		if got := Resolve("", "", stale, "fallback"); got != "fallback" {
			t.Fatalf("persisted %q reused: %q", stale, got)
		}
	}
	if got := Resolve("", "", "", "fallback"); got != "fallback" {
		t.Fatalf("fallback: %q", got)
	}
}

func TestIsLoopback(t *testing.T) {
	loop := []string{"127.0.0.1:3030", "localhost:3030", "[::1]:3030"}
	open := []string{":3030", "0.0.0.0:3030", "[::]:3030", "192.168.1.10:3030"}
	for _, a := range loop {
		if !IsLoopback(a) {
			t.Errorf("IsLoopback(%q) = false; want true", a)
		}
	}
	for _, a := range open {
		if IsLoopback(a) {
			t.Errorf("IsLoopback(%q) = true; want false", a)
		}
	}
}

func TestSaveLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "listen-addr")
	if Load(path) != "" {
		t.Fatal("missing file should load empty")
	}
	if err := Save(path, "127.0.0.1:3030"); err != nil {
		t.Fatal(err)
	}
	if got := Load(path); got != "127.0.0.1:3030" {
		t.Fatalf("Load = %q want 127.0.0.1:3030", got)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "127.0.0.1:3030\n" {
		t.Fatalf("file = %q", b)
	}
}

// 🎯T290: a non-loopback bind is never written, and does not disturb what
// is already remembered.
func TestSave_IgnoresNonLoopback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "listen-addr")
	if err := Save(path, ":3134"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("non-loopback bind created the file: %v", err)
	}
	if err := Save(path, "127.0.0.1:3030"); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, "0.0.0.0:3031"); err != nil {
		t.Fatal(err)
	}
	if got := Load(path); got != "127.0.0.1:3030" {
		t.Fatalf("Load = %q; the loopback bind should remain", got)
	}
}

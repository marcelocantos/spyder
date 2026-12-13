// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package datalock

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Finding 9 of the review of 3dfa55f0..71315d9e: a data directory has
// one writer. A second holder is refused and told who the first is.
func TestOneWriterPerDataDirectory(t *testing.T) {
	dir := t.TempDir()
	// Another daemon: a separate open file description holding the lock.
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("pid 4242 (spyder serve :3030)\n"); err != nil {
		t.Fatal(err)
	}
	err = Acquire(dir, "spyder serve :3131")
	if err == nil || !strings.Contains(err.Error(), "pid 4242") {
		t.Fatalf("a second writer was admitted: %v", err)
	}
	// The first daemon goes away: the directory can be taken.
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if err := Acquire(dir, "spyder serve :3131"); err != nil {
		t.Fatal(err)
	}
	// Held by this process: asking again is not a conflict.
	if err := Acquire(dir, "spyder serve :3131"); err != nil {
		t.Fatal(err)
	}
	who, _ := os.ReadFile(filepath.Join(dir, lockName))
	if !strings.Contains(string(who), ":3131") {
		t.Fatalf("the lock does not name its holder: %q", who)
	}
}

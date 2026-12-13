// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package datalock makes one daemon the writer of a data directory's
// durable stores (🎯T315). Standing orders, pending actions and the
// record of installed builds are each a whole-file JSON store: two
// daemons on one directory would overwrite each other's changes and,
// worse, each run the same orders on the same devices. The first daemon
// to take the lock owns those stores; a later one is told who does and
// runs without them.
package datalock

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

const lockName = "writer.lock"

var (
	mu   sync.Mutex
	held = map[string]*os.File{}
)

// Acquire takes the writer lock of dir for this process, for as long as
// the process lives. It succeeds again for a directory this process
// already holds. When another process holds it, the error names what
// that process wrote about itself (its pid and what it is).
func Acquire(dir, self string) error {
	dir = filepath.Clean(dir)
	mu.Lock()
	defer mu.Unlock()
	if held[dir] != nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, lockName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		who, _ := os.ReadFile(path)
		f.Close()
		holder := strings.TrimSpace(string(who))
		if holder == "" {
			holder = "another process"
		}
		return fmt.Errorf("%s is already written by %s", dir, holder)
	}
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(fmt.Sprintf("pid %d (%s)\n", os.Getpid(), self)), 0)
	}
	held[dir] = f
	return nil
}

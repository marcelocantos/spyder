// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// flock is syscall.Flock; a test replaces it to make the lock itself fail.
var flock = syscall.Flock

// lockRun takes the lock that says "this process conducts run id": a second
// conductor of the same open run would speak over the first and write the
// same checklist. The lock is an advisory flock on a file
// beside the facts, so it goes when the process does, however it ends.
// release is safe to call more than once.
func (s *Store) lockRun(id int64, app string) (release func(), err error) {
	path := s.runLock(id)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("review: the run's lock %s: %w", path, err)
	}
	err = flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	// conducted looks at the lock by holding it for an instant: a second look
	// tells that from a conductor.
	for try := 0; try < 3 && errors.Is(err, syscall.EWOULDBLOCK); try++ {
		time.Sleep(20 * time.Millisecond)
		err = flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			// Not "someone else holds it": the lock itself failed, and the
			// run must not be called conducted by another process.
			f.Close()
			return nil, fmt.Errorf("review: the run's lock %s: %w", path, err)
		}
		holder := ""
		if b, rerr := os.ReadFile(path); rerr == nil {
			if pid := strings.TrimSpace(string(b)); pid != "" {
				holder = " (pid " + pid + ")"
			}
		}
		f.Close()
		return nil, fmt.Errorf("review: run %d of %s is already being conducted by another process%s", id, app, holder)
	}
	f.Truncate(0)
	fmt.Fprintf(f, "%d\n", os.Getpid())
	released := false
	return func() {
		if released {
			return
		}
		released = true
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

func (s *Store) runLock(id int64) string { return fmt.Sprintf("%s.run%d.lock", s.path, id) }

// conducted says some process is conducting run id. When it cannot be told,
// it says so.
func (s *Store) conducted(id int64) bool {
	f, err := os.OpenFile(s.runLock(id), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	defer f.Close() // which lets the lock go
	return flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil
}

var notInAName = regexp.MustCompile(`[^a-z0-9._-]+`)

// lockSound takes the lock that says "this one has the phone's sound", beside
// the facts and shared by every run and command that uses them. A phone has
// one lock, whatever name anybody started from, because it is named by the
// hardware. ok is false when somebody else has it.
func (s *Store) lockSound(p Phone) (release func(), ok bool, err error) {
	if p.ID == "" {
		return nil, false, errSoundUnpinned
	}
	path := fmt.Sprintf("%s.sound-%s.lock", s.path, notInAName.ReplaceAllString(strings.ToLower(p.String()), "_"))
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("review: the sound's lock %s: %w", path, err)
	}
	if err := flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("review: the sound's lock %s: %w", path, err)
	}
	return func() { f.Close() }, true, nil
}

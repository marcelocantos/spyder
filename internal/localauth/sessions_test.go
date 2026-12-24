// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package localauth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSessionLife(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	now := time.Now()
	s := NewSessions(path, "cred")
	s.now = func() time.Time { return now }
	token, err := s.Mint("")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), token) {
		t.Error("the file holds the token itself")
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	if s.check(token) == "" || s.check(token+"0") != "" || s.check("") != "" {
		t.Error("check does not tell the token from others")
	}

	// Use keeps it alive, across a restart too; disuse ends it.
	now = now.Add(SessionIdle - time.Hour)
	if s.check(token) == "" {
		t.Fatal("ended before its idle life")
	}
	s = NewSessions(path, "cred")
	s.now = func() time.Time { return now }
	now = now.Add(SessionIdle - time.Hour)
	if s.check(token) == "" {
		t.Fatal("use did not extend it")
	}
	now = now.Add(SessionIdle + time.Hour)
	if s.check(token) != "" {
		t.Error("alive after its idle life")
	}

	// Deleting the file ends every session at once.
	token, _ = s.Mint("")
	if s.check(token) == "" {
		t.Fatal("a new session does not work")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if s.check(token) != "" {
		t.Error("alive after the file was deleted")
	}

	// The least recently used goes when there are too many.
	first, _ := s.Mint("")
	for range maxSessions {
		now = now.Add(time.Second)
		if token, err = s.Mint(""); err != nil {
			t.Fatal(err)
		}
	}
	if s.check(first) != "" || s.check(token) == "" {
		t.Error("the cap did not drop the oldest")
	}
}

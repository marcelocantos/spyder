// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package reservations

import (
	"testing"
	"time"
)

func TestHoldHostExcludesEveryAcquisition(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s, err := New("", WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire("Fold", "agent", time.Minute, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HoldHost("restart", time.Minute); !IsConflict(err) {
		t.Fatalf("held the host over a live reservation: %v", err)
	}
	if err := s.Release("Fold", "agent"); err != nil {
		t.Fatal(err)
	}
	release, err := s.HoldHost("restart", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire("A23", "agent", time.Minute, ""); !IsConflict(err) {
		t.Fatalf("acquired under the host hold: %v", err)
	}
	if err := s.Authorize("A23", ""); !IsConflict(err) {
		t.Fatalf("authorized under the host hold: %v", err)
	}
	if s.HostHeld() == "" {
		t.Fatal("HostHeld empty while held")
	}
	release()
	release() // idempotent
	if _, err := s.Acquire("A23", "agent", time.Minute, ""); err != nil {
		t.Fatalf("after release: %v", err)
	}
	// A hold that is never released lapses.
	_ = s.Release("A23", "agent")
	if _, err := s.HoldHost("restart", time.Minute); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := s.Acquire("A23", "agent", time.Minute, ""); err != nil {
		t.Fatalf("hold did not lapse: %v", err)
	}
}

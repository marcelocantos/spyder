// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package reservations

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Round 2 of the review of the standing-orders branch (🎯T315), P2.11: a
// daemon that is not the writer of its data directory sees the leases
// that were there when it started and never writes the file.
func TestWithoutPersistenceReadsOnceAndNeverWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reservations.json")
	writer, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Acquire("Fold", "office", time.Hour, "journeys"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(path, WithoutPersistence())
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := second.Get("Fold"); !ok || r.Owner != "office" {
		t.Fatalf("the second daemon does not see the writer's lease: %+v ok=%v", r, ok)
	}
	unchanged := func(when string) {
		t.Helper()
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Fatalf("the second daemon rewrote the writer's file %s:\n%s", when, after)
		}
	}
	if _, err := second.Acquire("Lab", "dev", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	unchanged("when it took a lease")
	if r, ok := second.Get("Lab"); !ok || r.Owner != "dev" {
		t.Fatal("the second daemon does not hold its own lease in memory")
	}
	if err := second.Release("Fold", "office"); err != nil {
		t.Fatal(err)
	}
	unchanged("when it released a lease")
}

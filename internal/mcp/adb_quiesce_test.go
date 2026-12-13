// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/reservations"
)

func quiesceHandler(t *testing.T, busy func(context.Context) string) *Handler {
	t.Helper()
	store, err := reservations.New("")
	if err != nil {
		t.Fatal(err)
	}
	old := hostBusy
	hostBusy = busy
	t.Cleanup(func() { hostBusy = old })
	return &Handler{reservations: store}
}

// restoreReverses holds reverseMu across Mutate. Force QuiesceADB to
// start while that is so: with one lock order both finish; with the
// gate taken before reverseMu they deadlock.
func TestQuiesceADBLockOrder(t *testing.T) {
	h := quiesceHandler(t, func(context.Context) string { return "" })
	holding := make(chan struct{})
	proceed := make(chan struct{})
	restored := make(chan error, 1)
	go func() {
		h.reverseMu.Lock()
		close(holding)
		<-proceed
		restored <- device.Mutate(device.WithUnattended(context.Background()), "S", "launch",
			func(context.Context) error { return nil },
			func(context.Context) (device.Staged, error) { return device.Staged{}, nil })
		h.reverseMu.Unlock()
	}()
	<-holding
	quiesced := make(chan func(), 1)
	go func() {
		release, busy := h.QuiesceADB()
		if release == nil {
			t.Errorf("busy: %s", busy)
			quiesced <- func() {}
			return
		}
		quiesced <- release
	}()
	time.Sleep(50 * time.Millisecond) // let QuiesceADB reach its first contended lock
	close(proceed)
	select {
	case err := <-restored:
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock: the restore's Mutate never ran")
	}
	select {
	case release := <-quiesced:
		release()
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock: QuiesceADB never returned")
	}
}

// A panic part-way through QuiesceADB gives back everything it took.
func TestQuiesceADBPanicGivesBack(t *testing.T) {
	h := quiesceHandler(t, func(context.Context) string { panic("probe exploded") })
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("no panic")
			}
		}()
		h.QuiesceADB()
	}()
	if !h.reverseMu.TryLock() {
		t.Fatal("reverseMu still held after the panic")
	}
	h.reverseMu.Unlock()
	release, ok := device.Quiesce()
	if !ok {
		t.Fatal("device gate still held after the panic")
	}
	release()
	r, err := h.reservations.HoldHost("again", time.Minute)
	if err != nil {
		t.Fatalf("host hold still taken after the panic: %v", err)
	}
	r()
}

// Anything busy, or no store to hold, refuses and gives back.
func TestQuiesceADBRefusals(t *testing.T) {
	h := quiesceHandler(t, func(context.Context) string { return "adb clients unknown (ps: exit status 1)" })
	if release, busy := h.QuiesceADB(); release != nil || !strings.Contains(busy, "unknown") {
		t.Fatalf("unknown probe authorised the restart: %v %q", release != nil, busy)
	}
	if !h.reverseMu.TryLock() {
		t.Fatal("reverseMu kept after a refusal")
	}
	h.reverseMu.Unlock()
	h.noteReverse("S", 5555, true)
	hostBusy = func(context.Context) string { return "" }
	if release, busy := h.QuiesceADB(); release != nil || !strings.Contains(busy, "reverse") {
		t.Fatalf("a live reverse mapping did not count as busy: %q", busy)
	}
	if release, busy := (&Handler{}).QuiesceADB(); release != nil || busy == "" {
		t.Fatal("no reservation store authorised the restart")
	}
	release, busy := quiesceHandler(t, func(context.Context) string { return "" }).QuiesceADB()
	if release == nil {
		t.Fatalf("idle host refused: %q", busy)
	}
	release()
	release()
}

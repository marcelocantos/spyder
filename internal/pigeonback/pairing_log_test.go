// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a log sink the pairing goroutine writes while the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// 🎯T290: the 6-digit confirmation code of a manual pairing is the
// operator's proof that they hold the player, so it is never written to the
// daemon's log (spyder.log is readable by anything running as the user).
// 🎯T286 removed it; this keeps it removed.
func TestManualPairingCodeIsNotLogged(t *testing.T) {
	var logs syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newHarness(t)
	_, _, code := h.startToCode(t)

	// The line is written by the pairing goroutine just after it publishes
	// the state; wait for it so an absent code is not just an absent line.
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "pairing code ready") {
		if time.Now().After(deadline) {
			t.Fatalf("no \"pairing code ready\" line was logged:\n%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("the confirmation code %s was written to the log:\n%s", code, logs.String())
	}
}

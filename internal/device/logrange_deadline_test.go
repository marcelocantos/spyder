// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A logcat dump that hangs is ended with its caller's deadline, the
// logcat process is killed, and the error says the read timed out.
// LogRange used to run under context.Background() with no bound at all.
func TestAndroidLogRangeEndsWithCallersDeadline(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	bin := filepath.Join(dir, "adb")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho $$ > '"+pidFile+"'\nexec sleep 60\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	lines, err := (&AndroidAdapter{logcatBin: bin}).LogRange(ctx, "SERIAL", LogFilter{}, time.Time{}, time.Time{})
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("LogRange outlived its caller's deadline: %v", took)
	}
	if err == nil || len(lines) != 0 {
		t.Fatalf("a killed dump reported success: %v lines=%d", err, len(lines))
	}
	if !strings.Contains(err.Error(), "timed out") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the error does not say the read timed out: %v", err)
	}
	raw, rerr := os.ReadFile(pidFile)
	if rerr != nil {
		t.Fatalf("the stand-in adb never ran: %v", rerr)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if kerr := syscall.Kill(pid, 0); !errors.Is(kerr, syscall.ESRCH) {
		t.Fatalf("logcat pid %d is still running: %v", pid, kerr)
	}
}

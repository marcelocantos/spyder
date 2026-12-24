// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package boundedexec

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

// Neither a hung helper nor one that exits leaving a child may outlast its
// bound, or leave that child running.
func TestOutputLeavesNothingBehind(t *testing.T) {
	for _, c := range []struct {
		name, tail string
		timeout    time.Duration
		timedOut   bool
	}{
		{"hung", "wait", time.Second, true},
		{"exited, child holds the output", "echo done", 20 * time.Second, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			start := time.Now()
			out, err := Output(t.Context(), c.timeout, "/bin/sh", "-c", `sleep 30 & echo $! > "$0"; `+c.tail, pidFile)
			if took := time.Since(start); took > 10*time.Second {
				t.Fatalf("took %s", took)
			}
			if got := errors.Is(err, context.DeadlineExceeded); got != c.timedOut || (!c.timedOut && (err != nil || string(out) != "done\n")) {
				t.Fatalf("out %q, err %v", out, err)
			}
			raw, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || pid <= 1 {
				t.Fatalf("child pid %q: %v", raw, err)
			}
			// Killed; launchd reaps it in a moment.
			for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("child %d is still running", pid)
				}
			}
		})
	}
}

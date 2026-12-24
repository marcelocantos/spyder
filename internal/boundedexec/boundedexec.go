// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package boundedexec runs a short host helper that must end on time.
//
// lsof forks a child of its own that survives a kill of its parent and
// holds the output open. exec.CommandContext alone then waits for that
// child (72 s on 2026-12-25, with wireless discovery stopped meanwhile),
// and bounding only the wait leaves it running.
package boundedexec

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

// pipeGrace is how long the output may stay open after the helper exits.
const pipeGrace = 100 * time.Millisecond

// Output is exec's Output for name, bounded by timeout and ctx. The helper
// runs in its own process group, which is killed with everything it forked
// when the time is up or a child holds the output open. A timeout is an
// error that wraps context.DeadlineExceeded.
func Output(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	killGroup := func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Cancel = killGroup
	cmd.WaitDelay = pipeGrace
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The helper itself succeeded; only what it left behind lingers.
		_ = killGroup()
		err = nil
	}
	if ctx.Err() != nil {
		return out, fmt.Errorf("%s: %w", name, errors.Join(ctx.Err(), err))
	}
	return out, err
}

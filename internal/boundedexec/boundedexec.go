// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package boundedexec runs short host helpers with a time limit. On
// macOS lsof forks a child that can hold its output open after lsof
// exits, stalling the caller even when exec.CommandContext kills lsof.
package boundedexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// pipeGrace is how long the output may stay open after the helper exits.
const pipeGrace = 100 * time.Millisecond

// Output runs the helper in a new process group and captures its stdout
// and stderr like exec.Cmd.Output. It kills the group on cancellation or
// when inherited output pipes outlast pipeGrace. A child that changes
// process groups is outside its reach. Pipe expiry wraps exec.ErrWaitDelay,
// alongside any exit error. A context timeout wraps context.DeadlineExceeded.
func Output(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	killGroup := func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.Cancel = killGroup
	cmd.WaitDelay = pipeGrace

	// Own the pipes to detect expiry even when Wait returns an ExitError.
	// os/exec otherwise reports ErrWaitDelay only after a successful exit.
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	defer stdoutWriter.Close()
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stderr.Close()
	defer stderrWriter.Close()
	cmd.Stdout, cmd.Stderr = stdoutWriter, stderrWriter
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()

	type readResult struct {
		data []byte
		err  error
	}
	read := func(pipe *os.File) <-chan readResult {
		done := make(chan readResult, 1)
		go func() {
			data, err := io.ReadAll(pipe)
			done <- readResult{data, err}
		}()
		return done
	}
	outDone, errDone := read(stdout), read(stderr)
	err = cmd.Wait()

	timer := time.NewTimer(pipeGrace)
	defer timer.Stop()
	var out, diagnostic readResult
	var pipeExpired bool
	for outDone != nil || errDone != nil {
		select {
		case out = <-outDone:
			outDone = nil
		case diagnostic = <-errDone:
			errDone = nil
		case <-timer.C:
			pipeExpired = true
		case <-ctx.Done():
		}
		if pipeExpired || ctx.Err() != nil {
			// Closing our pipe ends also releases readers held by children
			// that left the group. Collect any output they already wrote.
			_ = stdout.Close()
			_ = stderr.Close()
			if outDone != nil {
				out = <-outDone
			}
			if errDone != nil {
				diagnostic = <-errDone
			}
			break
		}
	}

	if exitErr, ok := err.(*exec.ExitError); ok {
		exitErr.Stderr = diagnostic.data
	}
	if pipeExpired || ctx.Err() != nil {
		groupErr := killGroup()
		if errors.Is(groupErr, os.ErrProcessDone) {
			groupErr = nil
		}
		if pipeExpired {
			err = errors.Join(err, exec.ErrWaitDelay)
		}
		return out.data, fmt.Errorf("%s: %w", name, errors.Join(err, ctx.Err(), groupErr))
	}
	if err != nil {
		return out.data, err
	}
	return out.data, errors.Join(out.err, diagnostic.err)
}

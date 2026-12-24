// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package boundedexec

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOutputKillsSameGroupChildren(t *testing.T) {
	for _, c := range []struct {
		name, tail string
		timeout    time.Duration
		want       error
		exitCode   int
	}{
		{"hung", "wait", time.Second, context.DeadlineExceeded, -1},
		{"success with open pipes", "exit 0", 10 * time.Second, exec.ErrWaitDelay, 0},
		{"failure with open pipes", "exit 1", 10 * time.Second, exec.ErrWaitDelay, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "pid")
			out, err := Output(t.Context(), c.timeout, "/bin/sh", "-c", `sleep 30 & echo $! > "$0"; echo done; echo diagnostic >&2; `+c.tail, pidFile)
			if !errors.Is(err, c.want) || string(out) != "done\n" {
				t.Fatalf("out %q, err %v, want output and %v", out, err, c.want)
			}
			var exitErr *exec.ExitError
			if c.exitCode == 0 {
				if errors.As(err, &exitErr) {
					t.Fatalf("successful helper has an exit error: %v", err)
				}
			} else if !errors.As(err, &exitErr) || exitErr.ExitCode() != c.exitCode || string(exitErr.Stderr) != "diagnostic\n" {
				t.Fatalf("want exit status %d and captured stderr, got %v", c.exitCode, err)
			}
			raw, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || pid <= 1 {
				t.Fatalf("child pid %q: %v", raw, err)
			}
			// An orphan may be a zombie until launchd reaps it.
			for deadline := time.Now().Add(3 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("child %d is still present", pid)
				}
			}
		})
	}
}

func TestOutputReturnsWhileDetachedChildHoldsPipe(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOUNDEDEXEC_CHILD_ADDR", listener.Addr().String())
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := Output(t.Context(), 5*time.Second, self, "-test.run=^TestDetachedChildHelper$")
	if !errors.Is(err, exec.ErrWaitDelay) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("out %q, err %v, want pipe expiry", out, err)
	}
	conn, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() // releases the detached child
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// The child can still answer after Output has returned.
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	var reply [1]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil || reply[0] != 'x' {
		t.Fatalf("detached child reply %q: %v", reply, err)
	}
}

func TestDetachedChildHelper(t *testing.T) {
	addr := os.Getenv("BOUNDEDEXEC_CHILD_ADDR")
	if addr == "" {
		return
	}
	if os.Getenv("BOUNDEDEXEC_DETACHED") == "1" {
		conn, err := net.DialTimeout("tcp4", addr, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(conn, conn)
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(self, "-test.run=^TestDetachedChildHelper$")
	child.Env = append(os.Environ(), "BOUNDEDEXEC_DETACHED=1")
	child.Stdout = os.Stdout
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if err := child.Process.Release(); err != nil {
		t.Fatal(err)
	}
}

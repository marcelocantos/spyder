// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A conductor, or a pass, that is killed outright lets go of nothing itself:
// its locks must be free all the same.
func TestAKilledProcessLeavesItsLocksFree(t *testing.T) {
	const env = "SPYDER_TEST_HOLD_REVIEW_LOCKS"
	if path := os.Getenv(env); path != "" {
		// The child: take both locks and wait to be killed. Its input ends if
		// the parent goes first, so it never outlives the test.
		s := &Store{path: path}
		if _, err := s.lockRun(1, "com.example.game"); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.lockSound(ownPhone); err != nil || !ok {
			t.Fatal("no sound", err)
		}
		fmt.Println("held")
		io.Copy(io.Discard, os.Stdin)
		return
	}
	s := &Store{path: filepath.Join(t.TempDir(), "review.db")}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAKilledProcessLeavesItsLocksFree$")
	child.Env = append(os.Environ(), env+"="+s.path)
	if _, err := child.StdinPipe(); err != nil { // held open while the parent lives
		t.Fatal(err)
	}
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); child.Wait() }()
	lines := bufio.NewScanner(out)
	for lines.Scan() && lines.Text() != "held" {
	}
	if lines.Text() != "held" {
		t.Fatal("the child never took the locks")
	}

	if _, err := s.lockRun(1, "com.example.game"); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("pid %d", child.Process.Pid)) {
		t.Fatalf("a second conductor while the first lives: %v", err)
	}
	if _, ok, err := s.lockSound(ownPhone); ok || err != nil {
		t.Fatalf("the sound while its holder lives: %v %v", ok, err)
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	child.Wait() // the kill is its error
	if s.conducted(1) {
		t.Error("a killed conductor still conducts its run")
	}
	release, err := s.lockRun(1, "com.example.game")
	if err != nil {
		t.Fatalf("the run after its conductor was killed: %v", err)
	}
	release()
	free, ok, err := s.lockSound(ownPhone)
	if err != nil || !ok {
		t.Fatalf("the sound after its holder was killed: %v %v", ok, err)
	}
	free()
}

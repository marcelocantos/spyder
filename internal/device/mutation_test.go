// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Unattended work reaching a device change outside Mutate is refused at
// run time, before anything is sent; inside Mutate it goes through; and
// an interactive context is not affected.
func TestUnattendedChangesOnlyInsideMutate(t *testing.T) {
	var sent []string
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		sent = append(sent, strings.Join(args, " "))
		return []byte("Success\n"), nil, nil
	})
	defer restore()
	a := NewAndroidAdapter()
	unattended := WithUnattended(context.Background())

	if _, _, err := mutatingAdb(unattended, "install", "-s", "S", "install", "-r", "/x.apk"); !errors.Is(err, ErrOutsideStage) {
		t.Fatalf("a mutating adb command outside Mutate: %v", err)
	}
	if _, err := a.StageLaunch(unattended, "S", "com.example.app", nil); !errors.Is(err, ErrOutsideStage) {
		t.Fatalf("a launch preparation outside Mutate: %v", err)
	}
	if err := a.TerminateAppContext(unattended, "S", "com.example.app"); !errors.Is(err, ErrOutsideStage) {
		t.Fatalf("a force-stop outside Mutate: %v", err)
	}
	if len(sent) != 0 {
		t.Fatalf("commands reached the device: %v", sent)
	}
	// Through Mutate, the same work goes through.
	if err := a.LaunchAppContext(unattended, "S", "com.example.app", nil); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], "monkey -p com.example.app") {
		t.Fatalf("sent = %v", sent)
	}
	// An interactive context is not restricted.
	if err := a.TerminateAppContext(context.Background(), "S", "com.example.app"); err != nil {
		t.Fatal(err)
	}
	// A read built at run time cannot carry a write.
	if _, _, err := readAdb(context.Background(), "-s", "S", "shell", "settings put global x 1"); err == nil {
		t.Fatal("readAdb ran a write")
	}
}

// Mutate's order: preparation, guard, commit, cleanup on every path; a
// guard that says no means the commit is never issued, and the cleanup
// still runs.
func TestMutateOrderAndCleanup(t *testing.T) {
	var order []string
	stage := func(context.Context) (Staged, error) {
		order = append(order, "prepare")
		return Staged{
			Commit:  func(ctx context.Context) error { order = append(order, "commit"); return CheckStage(ctx, "x") },
			Cleanup: func() { order = append(order, "cleanup") },
		}, nil
	}
	ctx := WithUnattended(context.Background())
	if err := Mutate(ctx, "x", func(context.Context) error { order = append(order, "guard"); return nil }, stage); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(order, ","); got != "prepare,guard,commit,cleanup" {
		t.Fatalf("order = %s", got)
	}
	order = nil
	no := errors.New("the owner is back")
	if err := Mutate(ctx, "x", func(context.Context) error { order = append(order, "guard"); return no }, stage); !errors.Is(err, no) {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(order, ","); got != "prepare,guard,cleanup" {
		t.Fatalf("a refused change: order = %s", got)
	}
}

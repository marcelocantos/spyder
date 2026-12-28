// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/androidobb"
	"github.com/marcelocantos/spyder/internal/goios"
)

// Unattended work reaching a device change outside Mutate is refused at
// run time, before anything is sent; inside Mutate it goes through; and
// an interactive context is not affected.
func TestUnattendedChangesOnlyInsideMutate(t *testing.T) {
	var sent []string
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		if isExitProbe(args) {
			return []byte("NOT_RUNNING\n"), nil, nil
		}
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
	// An unattended adapter cannot make its own interactive policy.
	if err := a.LaunchAppContext(unattended, "S", "com.example.app", nil); !errors.Is(err, ErrOutsideStage) {
		t.Fatal(err)
	}
	if err := Mutate(unattended, "S", "launch", func(context.Context) error { return nil }, func(ctx context.Context) (Staged, error) { return a.StageLaunch(ctx, "S", "com.example.app", nil) }); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], "monkey -p com.example.app") {
		t.Fatalf("sent = %v", sent)
	}
	// An interactive context is not restricted.
	if err := a.TerminateAppContext(manualRequest(), "S", "com.example.app"); err != nil {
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
			commit: func(ctx context.Context) error {
				if err := checkAdapterCommand(ctx, "S", "x"); err != nil {
					return err
				}
				order = append(order, "commit")
				return nil
			},
			cleanup: func() { order = append(order, "cleanup") },
		}, nil
	}
	ctx := WithUnattended(context.Background())
	if err := Mutate(ctx, "S", "x", func(context.Context) error { order = append(order, "guard"); return nil }, stage); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(order, ","); got != "prepare,guard,commit,cleanup" {
		t.Fatalf("order = %s", got)
	}
	order = nil
	no := errors.New("the owner is back")
	if err := Mutate(ctx, "S", "x", func(context.Context) error { order = append(order, "guard"); return no }, stage); !errors.Is(err, no) {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(order, ","); got != "prepare,guard,cleanup" {
		t.Fatalf("a refused change: order = %s", got)
	}
}

func TestPermitBindsOneCommandAndCannotEscape(t *testing.T) {
	ctx := WithUnattended(t.Context())
	var escaped context.Context
	count := 0
	err := Mutate(ctx, "S", "launch", func(context.Context) error { count++; return nil }, func(ctx context.Context) (Staged, error) {
		escaped = ctx
		for _, wrong := range []command{{ctx, "T", "launch", "launch"}, {ctx, "S", "terminate", "force-stop"}} {
			if _, err := wrong.authorize(); !errors.Is(err, ErrOutsideStage) {
				t.Fatalf("wrong command: %v", err)
			}
		}
		c := command{ctx, "S", "launch", "launch"}
		p, err := c.authorize()
		if err != nil {
			t.Fatal(err)
		}
		copyOfPermit := *p
		other := c
		if other.consume(p) == nil || c.consume(p) != nil || c.consume(&copyOfPermit) == nil || c.consume(p) == nil {
			t.Fatal("permit not bound to one submission")
		}
		return Staged{}, nil
	})
	if err != nil || count != 1 {
		t.Fatalf("guard count %d: %v", count, err)
	}
	if err := checkAdapterCommand(context.WithoutCancel(escaped), "S", "launch"); !errors.Is(err, ErrOutsideStage) {
		t.Fatalf("escaped: %v", err)
	}
}

func TestEveryLaunchAttemptRechecks(t *testing.T) {
	for _, cancelDuringWait := range []bool{true, false} {
		ctx, cancel := context.WithCancel(WithUnattended(t.Context()))
		conn := &scriptedAppserviceLaunch{errs: []error{coreDevice10004()}}
		attempts := 0
		refused := errors.New("owner returned")
		delay := time.Duration(0)
		if cancelDuringWait {
			delay = time.Second
		}
		err := Mutate(ctx, "S", "launch", func(context.Context) error {
			attempts++
			if attempts == 2 {
				return refused
			}
			return nil
		}, func(context.Context) (Staged, error) {
			return Staged{commit: func(ctx context.Context) error {
				if cancelDuringWait {
					time.AfterFunc(20*time.Millisecond, cancel)
				}
				_, err := launchAppserviceContext(ctx, "S", conn, "demo", nil, nil, []time.Duration{delay})
				return err
			}}, nil
		})
		cancel()
		if conn.calls != 1 || (cancelDuringWait && !errors.Is(err, context.Canceled)) || (!cancelDuringWait && !errors.Is(err, refused)) {
			t.Fatalf("cancel=%v sends=%d attempts=%d err=%v", cancelDuringWait, conn.calls, attempts, err)
		}
	}
}

func TestHungAcquisitionCannotWriteAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(WithUnattended(t.Context()))
	opened, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	writes := make(chan bool, 1)
	go func() {
		finished <- Mutate(ctx, "S", "launch", func(context.Context) error { return nil }, func(ctx context.Context) (Staged, error) {
			_, err := goios.OpenProvider(ctx, nil, "S", func() (int, error) { close(opened); <-release; return 1, nil }, func(int) { close(closed) })
			if err != nil {
				return Staged{}, err
			}
			return Staged{commit: func(context.Context) error { writes <- true; return nil }}, nil
		})
	}()
	<-opened
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller stuck")
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("late acquisition leaked")
	}
	if len(writes) != 0 {
		t.Fatal("a cancelled preparation submitted a write")
	}
}

func TestExpansionRechecksEachWrite(t *testing.T) {
	old := readAPKIdentity
	readAPKIdentity = func(string) (APKIdentity, error) { return APKIdentity{Package: "com.ex.game", VersionCode: "2"}, nil }
	defer func() { readAPKIdentity = old }()
	for refuse := 1; refuse <= 5; refuse++ {
		var commands []string
		restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
			if args[2] == "shell" && args[3] == "ls" {
				return []byte("main.1.com.ex.game.obb patch.1.com.ex.game.obb"), nil, nil
			}
			commands = append(commands, strings.Join(args, " "))
			return nil, nil, nil
		})
		count := 0
		no := errors.New("deferred")
		err := Mutate(WithUnattended(t.Context()), "S", "install", func(ctx context.Context) error {
			count++
			if count == refuse {
				return no
			}
			return nil
		}, func(ctx context.Context) (Staged, error) {
			return Staged{commit: func(ctx context.Context) error {
				_, err := NewAndroidAdapter().InstallExpansion(ctx, "S", "demo.apk", []androidobb.File{{Kind: androidobb.Main, Local: "a"}, {Kind: androidobb.Patch, Local: "b"}})
				return err
			}}, nil
		})
		restore()
		if !errors.Is(err, no) || count != refuse || len(commands) != refuse-1 {
			t.Fatalf("refused #%d, guards=%d, writes=%v err=%v", refuse, count, commands, err)
		}
	}
}

func TestSubmissionBoundaries(t *testing.T) {
	const id = "emulator-6458"
	refusal := errors.New("owner is back")
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		if len(args) == 7 && strings.Join(args[2:6], " ") == "shell settings get global" {
			for _, kv := range installSettings {
				if args[6] == kv[0] {
					return []byte(kv[1]), nil, nil
				}
			}
		}
		if strings.Join(args[2:], " ") == "shell dumpsys user" {
			return []byte("    Effective restrictions:\n      none\n"), nil, nil
		}
		t.Fatal("refused command reached adb")
		return nil, nil, nil
	})
	defer restore()
	for _, tc := range []struct {
		action, op string
		run        func(context.Context) error
	}{
		// The build's transfer is the install's first change: refused
		// there, nothing reaches the device, not even a cleanup.
		{"install", "APK staging", func(ctx context.Context) error {
			s, err := NewAndroidAdapter().StageInstall(ctx, id, "demo.apk")
			if err != nil {
				return err
			}
			return s.commit(ctx)
		}},
		{"launch", "permission grant", func(ctx context.Context) error {
			return GrantAndroidPermission(ctx, id, "org.example.demo", AndroidLocalNetworkPermission)
		}},
		{"launch", "open Documents/spyder_env", func(ctx context.Context) error { return writeConfigFile(ctx, id, nil, "Documents/spyder_env", nil) }},
		{"shutdown", "shutdown", func(ctx context.Context) error { return ShutdownSimulator(ctx, id) }},
		{"shutdown", "emulator shutdown", func(ctx context.Context) error { return ShutdownEmulator(ctx, id) }},
		{"shutdown", "emulator SIGTERM", func(ctx context.Context) error { return StopEmulatorProcess(ctx, id, 2147483647) }},
	} {
		t.Run(tc.op, func(t *testing.T) {
			var seen []string
			err := Mutate(WithUnattended(t.Context()), id, tc.action, func(ctx context.Context) error {
				seen = append(seen, Operation(ctx))
				return refusal
			}, func(ctx context.Context) (Staged, error) { _ = tc.run(ctx); return Staged{}, nil })
			if !errors.Is(err, refusal) || len(seen) != 1 || seen[0] != tc.op {
				t.Fatalf("guarded %v: %v", seen, err)
			}
		})
	}
	ctx := WithUnattended(t.Context())
	if err := Mutate(ctx, id, "launch", nil, func(context.Context) (Staged, error) { t.Fatal("nil guard ran preparation"); return Staged{}, nil }); !errors.Is(err, ErrOutsideStage) {
		t.Fatal(err)
	}
	err := Mutate(ctx, id, "launch", func(context.Context) error { t.Fatal("invalid operation reached guard"); return nil }, func(ctx context.Context) (Staged, error) {
		args := []string{"-s", id, "shell", "am", "force-stop", "org.example.demo"}
		if _, _, err := mutatingAdb(ctx, "launch", args...); !errors.Is(err, ErrOutsideStage) {
			t.Fatal(err)
		}
		if _, _, err := adbProbe(ctx, args...); !errors.Is(err, ErrOutsideStage) {
			t.Fatal(err)
		}
		if _, err := runSimctl(ctx, "launch", id, "demo"); !errors.Is(err, ErrOutsideStage) {
			t.Fatal(err)
		}
		return Staged{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Quiesce excludes every device change: it fails while one runs, and a
// change started under it waits for release.
func TestQuiesceExcludesMutations(t *testing.T) {
	ctx := WithUnattended(context.Background())
	inside := make(chan struct{})
	leave := make(chan struct{})
	go func() {
		_ = Mutate(ctx, "S", "x", func(context.Context) error { return nil }, func(context.Context) (Staged, error) {
			close(inside)
			<-leave
			return Staged{}, nil
		})
	}()
	<-inside
	if _, ok := Quiesce(); ok {
		t.Fatal("quiesced while a change was under way")
	}
	close(leave)
	var release func()
	for deadline := time.Now().Add(5 * time.Second); release == nil; {
		if time.Now().After(deadline) {
			t.Fatal("never quiesced after the change ended")
		}
		release, _ = Quiesce()
	}
	started := make(chan struct{})
	go func() {
		_ = Mutate(ctx, "S", "x", func(context.Context) error { return nil }, func(context.Context) (Staged, error) {
			close(started)
			return Staged{}, nil
		})
	}()
	select {
	case <-started:
		t.Fatal("a change started under Quiesce")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting change never ran after release")
	}
}

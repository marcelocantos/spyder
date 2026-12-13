// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Every change spyder makes to a device on its own (an install, a
// launch, the warning before an install, and everything they do to the
// device beforehand: settings writes, port reversals, permission grants,
// opening a service) goes through Mutate (🎯T315). It is the one shape
// of a device change:
//
//	prepare  every device operation the change needs first, under ctx,
//	         returning the change itself as one commit and a cleanup;
//	guard    the caller's final policy (whose device it is, whether its
//	         owner is there, whether the work was cancelled or expired),
//	         asked after the preparation;
//	commit   the single irreversible command, and nothing else;
//	cleanup  always, whatever happened.
//
// Nothing that changes the device may run between the guard and the
// commit, or outside a stage at all. A context marked Unattended (a
// pending action or standing order) carries that rule into the adapters:
// a mutating device command reached with it outside a stage of Mutate is
// refused (CheckStage), and source lints keep every mutating command
// behind that check.

type stageKey struct{}
type unattendedKey struct{}

type stage int

const (
	stageNone stage = iota
	stagePrepare
	stageCommit
)

// WithUnattended marks ctx as unattended work: device mutations reached
// with it must be inside a stage of Mutate.
func WithUnattended(ctx context.Context) context.Context {
	return context.WithValue(ctx, unattendedKey{}, true)
}

// Unattended reports whether ctx is marked as unattended work.
func Unattended(ctx context.Context) bool {
	v, _ := ctx.Value(unattendedKey{}).(bool)
	return v
}

// InStage reports whether ctx is inside a stage of Mutate (its
// preparation or its commit).
func InStage(ctx context.Context) bool { return stageOf(ctx) != stageNone }

func stageOf(ctx context.Context) stage {
	s, _ := ctx.Value(stageKey{}).(stage)
	return s
}

// ErrOutsideStage is the refusal of a device mutation that unattended
// work reached outside Mutate.
var ErrOutsideStage = errors.New("device change refused: unattended work changes a device only inside device.Mutate, with its final check immediately before the change")

// CheckStage is called by every device mutation before it touches the
// device. It refuses one that unattended work reached outside a stage of
// Mutate, and one whose context has ended.
func CheckStage(ctx context.Context, what string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s not sent: %w", what, err)
	}
	if Unattended(ctx) && stageOf(ctx) == stageNone {
		return fmt.Errorf("%s: %w", what, ErrOutsideStage)
	}
	return nil
}

// Staged is a prepared change: Commit is the single irreversible command,
// Cleanup undoes or releases what the preparation opened. Either may be
// nil.
type Staged struct {
	Commit  func(ctx context.Context) error
	Cleanup func()
}

// Mutate runs one device change: prepare under ctx, then guard, then the
// commit, then the cleanup, which runs on every path. An error from
// prepare or guard means the commit was never issued.
func Mutate(ctx context.Context, what string, guard func(context.Context) error, prepare func(context.Context) (Staged, error)) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s not sent: %w", what, err)
	}
	s, err := prepare(context.WithValue(ctx, stageKey{}, stagePrepare))
	if s.Cleanup != nil {
		defer s.Cleanup()
	}
	if err != nil {
		return err
	}
	if guard != nil {
		if err := guard(ctx); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s not sent: %w", what, err)
	}
	if s.Commit == nil {
		return nil
	}
	return s.Commit(context.WithValue(ctx, stageKey{}, stageCommit))
}

// bounded runs a library call that takes no context and may block (a
// service handshake over a wedged connection) so that the caller returns
// when ctx ends. A result that arrives after that is handed to late,
// which closes what it opened.
func bounded[T any](ctx context.Context, call func() (T, error), late func(T)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := call()
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.err == nil && late != nil {
				late(r.v)
			}
		}()
		var zero T
		return zero, ctx.Err()
	}
}

// readAdb runs an adb command built at run time that only reads. It
// refuses one whose arguments would change the device, so a read path
// cannot become a write without going through mutatingAdb.
func readAdb(ctx context.Context, args ...string) (stdout, stderr []byte, err error) {
	for _, a := range args {
		if isMutatingAdbArg(a) {
			return nil, nil, fmt.Errorf("adb %q changes the device; it must go through mutatingAdb", strings.Join(args, " "))
		}
	}
	return androidAdb(ctx, args...)
}

// isMutatingAdbArg reports an adb argument (or shell command string)
// that changes the device. The source lint uses the same list.
func isMutatingAdbArg(s string) bool {
	switch s {
	case "install", "install-multiple", "uninstall", "push", "reverse", "monkey", "force-stop", "grant", "revoke",
		"tap", "swipe", "keyevent", "text", "statusbar", "rm", "mkdir", "reboot", "broadcast", "start", "clear", "emu":
		return true
	}
	for _, p := range []string{"am start", "am broadcast", "am force-stop", "settings put", "settings delete", "pm grant", "pm revoke", "pm clear", "input tap", "input swipe", "input keyevent", "input text", "rm -f", "monkey "} {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// mutatingAdb runs an adb command that changes the device. Every such
// command in this package goes through it (a source lint enforces that),
// so every one is checked against the stage rule.
func mutatingAdb(ctx context.Context, what string, args ...string) (stdout, stderr []byte, err error) {
	if err := CheckStage(ctx, what); err != nil {
		return nil, nil, err
	}
	return androidAdb(ctx, args...)
}

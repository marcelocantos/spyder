// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/marcelocantos/spyder/internal/goios"
)

// ContextProcessAdapter is an optional capability for providers whose process
// service reads own a cancellable connection. Opaque connection setup can still
// block; callers retain their existing timeout/watchdog fallback for that case.
type ContextProcessAdapter interface {
	AppPIDContext(context.Context, string, string) (int, error)
	TerminateAppContext(context.Context, string, string) error
	ListAppsContext(context.Context, string) ([]AppInfo, error)
}

// These optional capabilities retain Adapter compatibility while allowing
// providers with owned service connections to interrupt established I/O.
func AppPIDContext(ctx context.Context, adapter Adapter, id, bundleID string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if a, ok := adapter.(interface {
		AppPIDContext(context.Context, string, string) (int, error)
	}); ok {
		return a.AppPIDContext(ctx, id, bundleID)
	}
	pid, err := adapter.AppPID(id, bundleID)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	return pid, err
}

// ResolveExecutableContext and CrashesContext keep pending checks on the
// same scoped transport as the launch. Legacy providers have no cancellable
// API, so discard a late answer if the request ended during the call.
func ResolveExecutableContext(ctx context.Context, adapter Adapter, id, bundle string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if _, ok := adapter.(*AndroidAdapter); ok && Unattended(ctx) {
		st, err := AndroidPackageState(ctx, id, bundle)
		if err != nil || !st.Present {
			return "", false, err
		}
		return bundle, true, nil
	}
	exe, installed, err := adapter.ResolveExecutable(id, bundle)
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	return exe, installed, err
}

func CrashesContext(ctx context.Context, adapter Adapter, id string, since time.Time, process string) ([]CrashReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, ok := adapter.(*AndroidAdapter); ok && Unattended(ctx) {
		// Never pull all tombstones or read the system-wide crash buffer.
		uid, err := androidAppUID(ctx, id, process)
		if err != nil {
			return nil, err
		}
		start := fmt.Sprintf("%d.%03d", since.Unix(), since.Nanosecond()/int(time.Millisecond))
		raw, stderr, err := adbProbe(ctx, "-s", id, "logcat", "-b", "crash", "-d", "-v", "threadtime", "-T", start, "--uid="+uid)
		if err != nil {
			return nil, fmt.Errorf("adb crash log: %w: %s", err, truncate(string(stderr), 160))
		}
		// AndroidRuntime is a log tag, not a process name. logcat already
		// restricted this result to the app's uid and start time.
		reports := parseLogcatCrashBuffer(string(raw), time.Time{}, "")
		for i := range reports {
			reports[i].Process = process
		}
		return reports, ctx.Err()
	}
	reports, err := adapter.Crashes(id, since, process)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return reports, err
}

func TerminateAppContext(ctx context.Context, adapter Adapter, id, bundleID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a, ok := adapter.(interface {
		TerminateAppContext(context.Context, string, string) error
	}); ok {
		switch adapter.(type) {
		case *AndroidAdapter, *IOSAdapter, *SimulatorAdapter:
		default:
			if err := checkAdapterCommand(ctx, id, "terminate"); err != nil {
				return err
			}
		}
		return a.TerminateAppContext(ctx, id, bundleID)
	}
	if err := checkAdapterCommand(ctx, id, "terminate"); err != nil {
		return err
	}
	err := adapter.TerminateApp(id, bundleID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func ScreenshotContext(ctx context.Context, adapter Adapter, id string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a, ok := adapter.(interface {
		ScreenshotContext(context.Context, string) ([]byte, error)
	}); ok {
		return a.ScreenshotContext(ctx, id)
	}
	png, err := adapter.Screenshot(id)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return png, err
}

func ListAppsContext(ctx context.Context, adapter Adapter, id string) ([]AppInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a, ok := adapter.(interface {
		ListAppsContext(context.Context, string) ([]AppInfo, error)
	}); ok {
		return a.ListAppsContext(ctx, id)
	}
	apps, err := adapter.ListApps(id)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return apps, err
}

// LaunchAppContext keeps interactive authority and cancellation on
// composite requests such as deploy_app and ensure_session.
func LaunchAppContext(ctx context.Context, adapter Adapter, id, bundle string, env map[string]string) error {
	return Mutate(ctx, id, "launch", nil, func(ctx context.Context) (Staged, error) { return StageLaunch(ctx, adapter, id, bundle, env) })
}

// InstallAppContext installs path on id through Mutate, with no guard.
func InstallAppContext(ctx context.Context, adapter Adapter, id, path string) error {
	return Mutate(ctx, id, "install", nil, func(ctx context.Context) (Staged, error) { return StageInstall(ctx, adapter, id, path) })
}

// InstallStager is implemented by adapters that stage an install.
type InstallStager interface {
	StageInstall(ctx context.Context, id, path string) (Staged, error)
}

// LaunchStager is implemented by adapters that stage a launch.
type LaunchStager interface {
	StageLaunch(ctx context.Context, id, bundleID string, env map[string]string) (Staged, error)
}

// InstallGuarded keeps the transfer and its original policy private.
// The trace context can outlive the request which initiated an install.
func InstallGuarded(ctx, trace context.Context, adapter Adapter, id, path string, guard func(context.Context) error) error {
	return Mutate(ctx, id, "install", guard, func(ctx context.Context) (Staged, error) {
		end := goios.LifecyclePhase(trace, "install.prepare")
		s, err := StageInstall(ctx, adapter, id, path)
		end(err)
		if transfer := s.commit; err == nil && transfer != nil {
			s.commit = func(ctx context.Context) error {
				end := goios.LifecyclePhase(trace, "install.transfer")
				err := transfer(ctx)
				end(err)
				return err
			}
		}
		return s, err
	})
}

// Only device can construct a nonempty stage. An adapter with no
// preparation has a single submission at its legacy API boundary.
func StageInstall(ctx context.Context, adapter Adapter, id, path string) (Staged, error) {
	if a, ok := adapter.(InstallStager); ok {
		return a.StageInstall(ctx, id, path)
	}
	return Staged{commit: func(ctx context.Context) error {
		if err := checkAdapterCommand(ctx, id, "install"); err != nil {
			return err
		}
		return adapter.InstallApp(id, path)
	}}, nil
}

// StageLaunch is the preparation of a launch of bundleID on id, for
// Mutate; as StageInstall for an adapter that cannot stage.
func StageLaunch(ctx context.Context, adapter Adapter, id, bundleID string, env map[string]string) (Staged, error) {
	if a, ok := adapter.(LaunchStager); ok {
		return a.StageLaunch(ctx, id, bundleID, env)
	}
	return Staged{commit: func(ctx context.Context) error {
		if err := checkAdapterCommand(ctx, id, "launch"); err != nil {
			return err
		}
		return adapter.LaunchApp(id, bundleID, env)
	}}, nil
}

func checkAdapterCommand(ctx context.Context, id, op string) error {
	c := command{ctx, id, op, op}
	p, err := c.authorize()
	if err != nil {
		return err
	}
	return c.consume(p)
}

// ErrStillRunning says a terminate was sent and the process did not
// exit, or its exit could not be confirmed.
var ErrStillRunning = errors.New("app is still running")

// How long a signalled app has to exit, and how often it is asked.
const (
	iosExitWait       = 5 * time.Second
	iosForcedExitWait = 3 * time.Second
	// unattendedKillWait bounds the queue for the connection between an
	// unattended stop's last check and its signal.
	unattendedKillWait = 2 * time.Second
	androidExitWait    = 3 * time.Second
	simExitWait        = 3 * time.Second
	exitPoll           = 250 * time.Millisecond
)

// awaitExit asks gone until it says yes or wait has passed. An error
// from gone ends the wait: nothing is known about the process.
func awaitExit(ctx context.Context, wait time.Duration, gone func() (bool, error)) (bool, error) {
	deadline := time.Now().Add(wait)
	for {
		done, err := gone()
		if err != nil || done {
			return done, err
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(exitPoll):
		}
	}
}

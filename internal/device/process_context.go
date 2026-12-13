// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import "context"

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

func TerminateAppContext(ctx context.Context, adapter Adapter, id, bundleID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a, ok := adapter.(interface {
		TerminateAppContext(context.Context, string, string) error
	}); ok {
		return a.TerminateAppContext(ctx, id, bundleID)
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

// InstallAppContext installs path on id through Mutate, with no guard.
func InstallAppContext(ctx context.Context, adapter Adapter, id, path string) error {
	return Mutate(ctx, "install", nil, func(ctx context.Context) (Staged, error) { return StageInstall(ctx, adapter, id, path) })
}

// InstallStager is implemented by adapters that stage an install.
type InstallStager interface {
	StageInstall(ctx context.Context, id, path string) (Staged, error)
}

// LaunchStager is implemented by adapters that stage a launch.
type LaunchStager interface {
	StageLaunch(ctx context.Context, id, bundleID string, env map[string]string) (Staged, error)
}

// StageInstall is the preparation of an install of path on id, for
// Mutate. An adapter that cannot stage (the desktop and simulator
// adapters, test stubs) has no preparation: its whole install is the
// commit, refused like any other outside a stage.
func StageInstall(ctx context.Context, adapter Adapter, id, path string) (Staged, error) {
	if a, ok := adapter.(InstallStager); ok {
		return a.StageInstall(ctx, id, path)
	}
	return Staged{Commit: func(ctx context.Context) error {
		if err := CheckStage(ctx, "install"); err != nil {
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
	return Staged{Commit: func(ctx context.Context) error {
		if err := CheckStage(ctx, "launch"); err != nil {
			return err
		}
		return adapter.LaunchApp(id, bundleID, env)
	}}, nil
}

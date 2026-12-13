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

// InstallAppContext installs path on id and ends with ctx where the
// adapter can abandon an install under way (Android and iOS can). For an
// adapter that cannot, ctx is checked before the install starts.
func InstallAppContext(ctx context.Context, adapter Adapter, id, path string) error {
	submit, err := StageInstall(ctx, adapter, id, path)
	if err != nil {
		return err
	}
	return submit(ctx)
}

// InstallStager is implemented by adapters that can do an install's
// device preparation apart from the install itself.
type InstallStager interface {
	StageInstall(ctx context.Context, id, path string) (submit func(context.Context) error, err error)
}

// StageInstall prepares the device for an install of path, under ctx,
// and returns the install as a single submission. Every device operation
// an install needs before the transfer happens here, so that a caller
// can make its last check and have the submission be the very next
// thing the device is asked. An adapter without a separate preparation
// has none: its submit is its whole install.
func StageInstall(ctx context.Context, adapter Adapter, id, path string) (submit func(context.Context) error, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a, ok := adapter.(InstallStager); ok {
		return a.StageInstall(ctx, id, path)
	}
	return func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a, ok := adapter.(interface {
			InstallAppContext(context.Context, string, string) error
		}); ok {
			return a.InstallAppContext(ctx, id, path)
		}
		return adapter.InstallApp(id, path)
	}, nil
}

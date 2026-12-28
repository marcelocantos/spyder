// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"
)

type launchedPIDKey struct{}

// WithLaunchedPID has a launch made under the returned context record
// the process id it started, where the platform says (iOS and
// simulators); elsewhere it stays 0. A process seen after a launch is not
// necessarily the one the launch started.
func WithLaunchedPID(ctx context.Context) (context.Context, *atomic.Int64) {
	pid := new(atomic.Int64)
	return context.WithValue(ctx, launchedPIDKey{}, pid), pid
}

// ReportLaunchedPID records the process id a launch started.
func ReportLaunchedPID(ctx context.Context, pid int) {
	if into, ok := ctx.Value(launchedPIDKey{}).(*atomic.Int64); ok && pid > 0 {
		into.Store(int64(pid))
	}
}

// parseSimLaunchPID reads `simctl launch`'s "<bundle-id>: <pid>".
func parseSimLaunchPID(out string) int {
	_, after, ok := strings.Cut(strings.TrimSpace(out), ": ")
	if !ok {
		return 0
	}
	pid, err := strconv.Atoi(after)
	if err != nil {
		return 0
	}
	return pid
}

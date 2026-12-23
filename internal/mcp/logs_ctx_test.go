// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/streamrelay"
)

type ctxKey struct{}

// The log reads run under their caller's context, so a dispatch deadline
// or an app_exec script's cancellation ends the read; before 🎯T348 they
// ran under context.Background() and nothing could.
func TestLogsReadRunsUnderCallersContext(t *testing.T) {
	ios := &stubAdapter{}
	h := newHandlerWithStubs(t, ios, nil)
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), ctxKey{}, "caller"), time.Minute)
	defer cancel()
	res, err := h.Dispatch(ctx, "logs", map[string]any{"device": "iPad"})
	if err != nil || res.IsError {
		t.Fatalf("logs: %v %+v", err, res)
	}
	if ios.logRangeCtx == nil || ios.logRangeCtx.Value(ctxKey{}) != "caller" {
		t.Fatal("LogRange did not run under the caller's context")
	}
	if _, ok := ios.logRangeCtx.Deadline(); !ok {
		t.Fatal("the caller's deadline did not reach LogRange")
	}
}

func TestStreamStatsLogReadRunsUnderCallersContext(t *testing.T) {
	h := newTestHandler(t)
	start := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	h.streamRelay = &fakeStatsRelay{sessions: []streamrelay.SessionStats{{StartedAt: start}}}
	ad := &playerLogAdapter{}
	h.android = ad
	ctx := context.WithValue(context.Background(), ctxKey{}, "caller")
	if _, err := h.handleStreamStatsContext(ctx, map[string]any{"device": "Raspberry"}); err != nil {
		t.Fatal(err)
	}
	if ad.ctx == nil || ad.ctx.Value(ctxKey{}) != "caller" {
		t.Fatal("LogRange did not run under the caller's context")
	}
}

var _ device.Adapter = (*playerLogAdapter)(nil)

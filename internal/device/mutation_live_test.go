// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/labtest"
)

// Launch the fixture for real, then inject a deterministic transient
// response at the RPC boundary. Cancellation is scheduled only after
// the phone has acknowledged the first launch.
type retryFixture struct {
	appserviceLaunchConn
	cancel     context.CancelFunc
	sends, pid int
}

func (f *retryFixture) LaunchApp(bundle string, args []any, env, options map[string]any, terminate bool) (int, error) {
	f.sends++
	if f.sends != 1 || bundle != TestBouncingBallBundleID || terminate {
		return 0, errors.New("unexpected launch")
	}
	pid, err := f.appserviceLaunchConn.LaunchApp(bundle, args, env, options, terminate)
	if err != nil {
		return 0, err
	}
	f.pid = pid
	time.AfterFunc(appserviceLaunchRetryDelays[0]/4, f.cancel)
	return 0, coreDevice10004()
}

func TestCancelDuringAppserviceBackoff_Live(t *testing.T) {
	id := labtest.Reserve(t, "ios")
	a := NewIOSAdapter()
	defer a.asPool.Close()
	ctx, cancel := context.WithTimeout(WithUnattended(t.Context()), time.Minute)
	defer cancel()
	f := &retryFixture{cancel: cancel}
	guards := 0
	err := Mutate(ctx, id, "launch", func(ctx context.Context) error { guards++; return ctx.Err() }, func(ctx context.Context) (Staged, error) {
		l, err := a.appserviceLease(ctx, ctx, id)
		if err != nil {
			return Staged{}, err
		}
		f.appserviceLaunchConn = l.Conn
		return Staged{cleanup: l.Release, commit: func(ctx context.Context) error {
			_, err := launchAppserviceContext(ctx, id, f, TestBouncingBallBundleID, nil, nil, appserviceLaunchRetryDelays)
			return err
		}}, nil
	})
	t.Logf("BouncingBall pid=%d, injected 10004, guards=%d calls=%d result=%v", f.pid, guards, f.sends, err)
	if f.pid <= 0 || !errors.Is(err, context.Canceled) || f.sends != 1 || guards != 1 {
		t.Fatal("unexpected retry or missing first launch")
	}
}

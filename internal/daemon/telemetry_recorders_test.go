// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRecorder struct{ sampler, links atomic.Int32 }

func (f *fakeRecorder) StartBatterySampler(context.Context) { f.sampler.Add(1) }
func (f *fakeRecorder) StartLinkHistory(context.Context)    { f.links.Add(1) }

func TestTelemetryRecordersSkipAGuest(t *testing.T) {
	for _, tc := range []struct {
		guest bool
		want  int32
	}{{true, 0}, {false, 1}} {
		f := &fakeRecorder{}
		startTelemetryRecorders(context.Background(), f, tc.guest)
		deadline := time.Now().Add(2 * time.Second)
		for tc.want > 0 && (f.sampler.Load() < tc.want || f.links.Load() < tc.want) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if tc.guest {
			time.Sleep(50 * time.Millisecond) // give a wrongly started goroutine time to show itself
		}
		if f.sampler.Load() != tc.want || f.links.Load() != tc.want {
			t.Errorf("guest=%v: sampler=%d links=%d, want %d each", tc.guest, f.sampler.Load(), f.links.Load(), tc.want)
		}
	}
}

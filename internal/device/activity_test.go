// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"testing"
	"time"
)

func TestParseAndroidActivity(t *testing.T) {
	for _, c := range []struct {
		name, out string
		inUse     bool
		idle      time.Duration
	}{
		{"awake and unlocked", "  mWakefulness=Awake\n  lastUserActivityTime=1 (90000 ms ago)\n    isKeyguardShowing=false\n", true, 90 * time.Second},
		{"screen off", "  mWakefulness=Asleep\n    isKeyguardShowing=true\n", false, 0},
		{"awake behind the lock screen", "  mWakefulness=Awake\n    isKeyguardShowing=true\n", false, 0},
		{"dozing", "  mWakefulness=Dozing\n    isKeyguardShowing=false\n", false, 0},
		{"nothing readable counts as in use", "", true, 0},
	} {
		got := parseAndroidActivity(c.out)
		if got.InUse() != c.inUse || got.InputIdle != c.idle || got.InputIdleKnown != (c.idle > 0) {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
}

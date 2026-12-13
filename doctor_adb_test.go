// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
)

// A current adb Local Network fault fails doctor even when --fix cured an
// iOS wedge; a suspected or stale one does not.
func TestDoctorAdbFaultIsUnfixed(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		state   string
		checked time.Time
		want    bool
	}{
		{adbserver.LocalNetServerDenied, now, true},
		{adbserver.LocalNetHostDenied, now, true},
		{adbserver.LocalNetSuspected, now, false},
		{adbserver.LocalNetOK, now, false},
		{adbserver.LocalNetServerDenied, now.Add(-2 * adbLocalNetStale), false},
	} {
		r := doctorReport{ADBLocalNetwork: &adbserver.LocalNetwork{State: tc.state, Checked: tc.checked}}
		if got := r.unfixed(); got != tc.want {
			t.Errorf("%s checked %s ago: unfixed = %v, want %v", tc.state, time.Since(tc.checked).Round(time.Minute), got, tc.want)
		}
	}
	if (doctorReport{}).unfixed() {
		t.Error("an empty report fails")
	}
}

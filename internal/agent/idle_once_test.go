// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package agent

import "testing"

// agent_idle asks once. An app that survives the stop is not signalled
// again by every later tick (the 30 s SIGTERM loop).
func TestSupervisor_IdleStopsTheAppOnce(t *testing.T) {
	obs := healthyObs()
	obs.AUTRunning = true
	h := &harness{obs: obs, holder: "alice", held: true}
	s := h.supervisor()
	if _, err := s.Ensure("phone", "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Idle("phone", "alice"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.obs.AUTRunning = true // the app ignored the stop
		if _, err := s.Tick("phone"); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.stops) != 1 {
		t.Fatalf("stops = %v, want one", h.stops)
	}
}

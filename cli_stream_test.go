// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/streamstats"
)

func TestRenderStreamStats(t *testing.T) {
	start := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	end := start.Add(43 * time.Second)
	srv := streamstats.Dist{P50: 100}
	t50, t90 := streamstats.Dist{P50: 7.7}, streamstats.Dist{P50: 11}
	var buf bytes.Buffer
	renderStreamStats(&buf, []streamStatsView{{
		SessionID: "s7", Server: "yourworld", PlayerPathClass: "lan", StartedAt: start, EndedAt: &end,
		Relay: streamstats.RelaySummary{BytesS2P: 129_000_000, MaxFrameBytes: 61000,
			MbpsS2P: streamstats.Dist{P10: 20, P50: 24, P90: 27, Max: 35}, BytesPerFrame: streamstats.Dist{P50: 30000}},
		PlayerDevice: "Fold",
		Player: &streamstats.PlayerSummary{Seconds: 43, Presented: streamstats.Dist{P50: 74}, Shed: streamstats.Dist{P50: 27},
			ServerFPS: &srv, ServerGapMaxMs: 35, TransitP50Ms: &t50, TransitP90Ms: &t90,
			Perf: map[string]int{"player-render-bound": 40, "healthy": 3}, HitchSeconds: 26, StallSeconds: 18},
	}}, end)
	out := buf.String()
	for _, want := range []string{
		"s7  yourworld", "43s, lan path", "p50 24 (p10 20, p90 27, max 35) Mbit/s", "129.0 MB",
		"peak 61000 B", "player (Fold, 43 s)", "shed p50 27", "median 7.7 ms, p90 11.0 ms",
		"player-render-bound 40 s, healthy 3 s", "26 s with a present gap ≥ 50 ms, 18 of them server stalls",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	buf.Reset()
	renderStreamStats(&buf, nil, end)
	if !strings.Contains(buf.String(), "No stream sessions") {
		t.Fatal(buf.String())
	}
}

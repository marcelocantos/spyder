// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package streamstats

import (
	"testing"
	"time"
)

func TestDistributionNearestRank(t *testing.T) {
	// 1..10: p10 is the 1st value, p50 the 5th, p90 the 9th.
	d := Distribution([]float64{10, 9, 8, 7, 6, 5, 4, 3, 2, 1})
	want := Dist{P10: 1, P50: 5, P90: 9, Max: 10, Avg: 5.5}
	if d != want {
		t.Fatalf("got %+v, want %+v", d, want)
	}
	if (Distribution(nil) != Dist{}) {
		t.Fatal("empty input must give zeros")
	}
}

func TestSummarizeRelay(t *testing.T) {
	// Ten one-second samples: 3 MB/s (24 Mbit/s) at 100 frames, except one
	// stalled second with nothing, which must count as 0 Mbit/s.
	var samples []Sample
	for i := range 10 {
		s := Sample{Interval: time.Second, BytesS2P: 3_000_000, FramesS2P: 100, BytesP2S: 1250, FramesP2S: 10}
		if i == 4 {
			s = Sample{Interval: time.Second}
		}
		samples = append(samples, s)
	}
	got := SummarizeRelay(samples, 61_000)
	if got.Seconds != 10 || got.BytesS2P != 27_000_000 || got.FramesS2P != 900 {
		t.Fatalf("totals: %+v", got)
	}
	if got.MbpsS2P.P10 != 0 || got.MbpsS2P.P50 != 24 || got.MbpsS2P.Max != 24 || got.MbpsS2P.Avg != 21.6 {
		t.Errorf("mbps: %+v", got.MbpsS2P)
	}
	if got.FPSSent.P50 != 100 {
		t.Errorf("fps sent: %+v", got.FPSSent)
	}
	// The stalled second carried no frames, so it has no frame size.
	if got.BytesPerFrame.P50 != 30_000 || got.BytesPerFrame.P10 != 30_000 {
		t.Errorf("bytes per frame: %+v", got.BytesPerFrame)
	}
	if got.MbpsP2S.P50 != 0.01 || got.MaxFrameBytes != 61_000 {
		t.Errorf("upstream / max frame: %+v %d", got.MbpsP2S, got.MaxFrameBytes)
	}
}

// A real PlayerFPS line (docs/stream-observability.md), on one line.
const fpsLine = `PlayerFPS: 74.2 fps over 1.01s (75 frames) cmdstream=1 last_wire=30111B last_seq=581 perf=player-render-bound arr=99.8 mbps=24.10 srv=100.1 srv_prod=2.1ms srv_send=0.4ms srv_gap_max=35ms srv_bytes=30180 transit_p50=7.7ms transit_p90=11.2ms clk_err=1.1ms transit_excess=0.8ms qwait=3.1/9.0ms replay=4.0/9.1ms acquire=0.1ms present=0.2ms gpu=9.8/14.0ms(vk-timestamp) pint=13.5/20.1ms busy=85% shed=27 why="glass busy 85%"`

func TestParsePlayerFPS(t *testing.T) {
	p, ok := ParsePlayerFPS(fpsLine)
	if !ok {
		t.Fatal("not parsed")
	}
	want := PlayerSecond{Presented: 74.2, Arrived: 99.8, Mbps: 24.1, Server: 100.1, HaveServer: true,
		ServerGapMaxMs: 35, ServerBytes: 30180, TransitP50Ms: 7.7, TransitP90Ms: 11.2, HaveTransit: true,
		Shed: 27, Perf: "player-render-bound"}
	if p != want {
		t.Fatalf("got %+v\nwant %+v", p, want)
	}

	// No server report and no clock.
	p, ok = ParsePlayerFPS(`PlayerFPS: 30.0 fps over 1.00s (30 frames) cmdstream=1 last_wire=1B last_seq=1 perf=unknown arr=30.0 mbps=1.00 srv=n/a qwait=0.0/0.0ms shed=0 why=""`)
	if !ok || p.HaveServer || p.HaveTransit || p.Arrived != 30 {
		t.Fatalf("got %+v ok=%v", p, ok)
	}

	// An old player logs the frame rate only.
	if _, ok := ParsePlayerFPS(`PlayerFPS: 60.0 fps over 1.00s (60 frames) cmdstream=1 last_wire=1B last_seq=1`); ok {
		t.Fatal("a line without the perf suffix must not count")
	}
	if _, ok := ParsePlayerFPS("pigeon: session up"); ok {
		t.Fatal("not a PlayerFPS line")
	}
}

func TestSummarizePlayer(t *testing.T) {
	a, _ := ParsePlayerFPS(fpsLine)
	b := a
	b.Presented, b.Shed, b.ServerGapMaxMs, b.Perf = 60, 40, 80, "network-bound"
	s := SummarizePlayer([]PlayerSecond{a, a, b})
	if s.Seconds != 3 || s.Presented.P50 != 74.2 || s.Presented.P10 != 60 || s.Shed.Max != 40 {
		t.Fatalf("got %+v", s)
	}
	if s.ServerGapMaxMs != 80 || s.ServerFPS == nil || s.ServerFPS.P50 != 100.1 || s.TransitP50Ms == nil || s.TransitP50Ms.P50 != 7.7 {
		t.Fatalf("server/transit: %+v", s)
	}
	if s.Perf["player-render-bound"] != 2 || s.Perf["network-bound"] != 1 {
		t.Fatalf("perf: %v", s.Perf)
	}
}

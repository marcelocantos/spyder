// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package streamstats

import (
	"compress/gzip"
	"io"
	"os"
	"strings"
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
		Shed: 27, Perf: "player-render-bound", PresentGapMaxMs: 20.1}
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

// TestStall (🎯T285): a healthy second with a 125 ms hole that a 120 ms
// server gap explains is a stall, whether the player logged stall= or an
// older player's line is judged by the same rule; a hole the server gap does
// not explain is a hitch only.
func TestStall(t *testing.T) {
	line := func(pint, gap, extra string) string {
		return `PlayerFPS: 74.0 fps over 1.00s (74 frames) cmdstream=1 last_wire=1B last_seq=1 perf=healthy arr=99.0 mbps=24.00 srv=100.0 srv_prod=2.0ms srv_send=0.4ms srv_gap_max=` +
			gap + `ms srv_bytes=30000 pint=13.5/` + pint + `ms busy=40% shed=25` + extra + ` why="presented 74 of 60 fps"`
	}
	logged, _ := ParsePlayerFPS(line("125.0", "120", " stall=120ms"))
	if !logged.Stall || !logged.StallLogged || logged.StallMs != 120 || !logged.Hitch {
		t.Fatalf("logged: %+v", logged)
	}
	old, _ := ParsePlayerFPS(line("125.0", "120", ""))
	if !old.Stall || old.StallLogged || old.StallMs != 120 {
		t.Fatalf("judged: %+v", old)
	}
	unexplained, _ := ParsePlayerFPS(line("125.0", "12", ""))
	if unexplained.Stall || !unexplained.Hitch {
		t.Fatalf("unexplained hitch: %+v", unexplained)
	}
	short, _ := ParsePlayerFPS(line("40.0", "45", ""))
	if short.Stall || short.Hitch {
		t.Fatalf("no visible hitch: %+v", short)
	}
	s := SummarizePlayer([]PlayerSecond{logged, old, unexplained, short})
	if s.HitchSeconds != 3 || s.StallSeconds != 2 || s.StallMs == nil || s.StallMs.Max != 120 || s.Perf["healthy"] != 4 {
		t.Fatalf("summary: %+v", s)
	}
}

// TestStall_FoldCapture is a ratchet on real data (🎯T285): every
// PlayerFPS line the Pixel 11 Pro Fold's logcat held of YourWorld over
// pigeon on 2026-12-07 (21:20:58–21:38:54), from a player that predates
// stall=. Across it, most seconds labelled healthy that hitched are
// explained by server stalls; the rest had glass gaps far longer than the
// server's, with transit jitter, and are not blamed on the server. The
// counts are exact so a change to the rule shows here.
// Baseline counts for the Fold capture.
const (
	wantFoldSeconds        = 1065
	wantFoldHitches        = 1023
	wantFoldStalls         = 557
	wantFoldHealthyHitches = 448
	wantFoldHealthyStalls  = 294
)

func TestStall_FoldCapture(t *testing.T) {
	f, err := os.Open("testdata/fold-yourworld-2026-12-07.log.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	var secs []PlayerSecond
	healthyHitch, healthyStall := 0, 0
	for line := range strings.SplitSeq(string(b), "\n") {
		p, ok := ParsePlayerFPS(line)
		if !ok {
			continue
		}
		secs = append(secs, p)
		if p.Perf == "healthy" && p.Hitch {
			healthyHitch++
			if p.Stall {
				healthyStall++
			}
		}
	}
	s := SummarizePlayer(secs)
	t.Logf("%d seconds, perf %v, hitches %d, stalls %d; healthy hitches %d, of which stalls %d",
		s.Seconds, s.Perf, s.HitchSeconds, s.StallSeconds, healthyHitch, healthyStall)
	if s.Seconds != wantFoldSeconds || s.HitchSeconds != wantFoldHitches || s.StallSeconds != wantFoldStalls ||
		healthyHitch != wantFoldHealthyHitches || healthyStall != wantFoldHealthyStalls {
		t.Fatalf("counts moved: seconds %d hitches %d stalls %d healthy hitches %d healthy stalls %d",
			s.Seconds, s.HitchSeconds, s.StallSeconds, healthyHitch, healthyStall)
	}
	if 2*healthyStall <= healthyHitch {
		t.Fatalf("server stalls should explain most hitched healthy seconds: %d of %d", healthyStall, healthyHitch)
	}
}

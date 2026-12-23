// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package streamstats_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/streamstats"
)

// TestPlayerLogReadBack_Live writes PlayerFPS lines under the player's
// logcat tag on a real Android device and reads them back the way
// stream_stats does (the adapter's LogRange with the player's tag and
// line filter, over a time window), then summarises them. It checks the
// read and the parse on real hardware, not a real stream session.
// liveReadSlack widens the read window both ways for device clock skew.
const liveReadSlack = time.Minute

// livePollFor and livePollEvery bound the wait for the last line to be
// readable.
const (
	livePollFor   = 5 * time.Second
	livePollEvery = 250 * time.Millisecond
)

func TestPlayerLogReadBack_Live(t *testing.T) {
	serial := os.Getenv("SPYDER_LIVE_ANDROID_SERIAL")
	if serial == "" {
		t.Skip("set SPYDER_LIVE_ANDROID_SERIAL=<serial> of a USB-attached Android device")
	}
	// Read a wide window and pick this run's lines by a marker, so neither
	// clock skew nor older lines matter. logd can take a moment to make the
	// last line readable on a slow device, so poll briefly.
	start := time.Now().Add(-liveReadSlack)
	marker := fmt.Sprintf("last_seq=%d", time.Now().UnixNano()%1_000_000_000)
	for i := range 3 {
		msg := fmt.Sprintf(`[spyder] [info] PlayerFPS: %d.0 fps over 1.00s (74 frames) cmdstream=1 last_wire=30000B %s perf=player-render-bound arr=100.0 mbps=24.00 srv=100.0 srv_prod=2.0ms srv_send=0.4ms srv_gap_max=35ms srv_bytes=30000 transit_p50=7.7ms transit_p90=11.0ms clk_err=1.0ms transit_excess=0.5ms shed=27 why="live test"`,
			70+i, marker)
		if out, err := exec.Command("adb", "-s", serial, "shell", "log -t SpyderPlayer -p i '"+msg+"'").CombinedOutput(); err != nil {
			t.Fatalf("writing a player line: %v %s", err, out)
		}
	}
	var secs []streamstats.PlayerSecond
	var lines []device.LogLine
	for deadline := time.Now().Add(livePollFor); ; time.Sleep(livePollEvery) {
		var err error
		lines, err = device.NewAndroidAdapter().LogRange(context.Background(), serial,
			device.LogFilter{Tag: "SpyderPlayer", Regex: "PlayerFPS: "}, start, time.Now().Add(liveReadSlack))
		if err != nil {
			t.Fatal(err)
		}
		secs = secs[:0]
		for _, l := range lines {
			if p, ok := streamstats.ParsePlayerFPS(l.Message); ok && strings.Contains(l.Message, marker+" ") {
				secs = append(secs, p)
			}
		}
		if len(secs) >= 3 || time.Now().After(deadline) {
			break
		}
	}
	s := streamstats.SummarizePlayer(secs)
	t.Logf("read back %d of %d lines: presented %+v shed %+v transit %+v", len(secs), len(lines), s.Presented, s.Shed, s.TransitP50Ms)
	if s.Seconds != 3 || s.Presented.P50 != 71 || s.TransitP50Ms == nil || s.TransitP50Ms.P50 != 7.7 {
		t.Fatalf("summary of the lines written: %+v", s)
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/streamrelay"
	"github.com/marcelocantos/spyder/internal/streamstats"
)

type fakeStatsRelay struct {
	fakeStreamRelay
	sessions []streamrelay.SessionStats
	server   string
}

func (f *fakeStatsRelay) Stats(server string, _ bool) []streamrelay.SessionStats {
	f.server = server
	return f.sessions
}

// playerLogAdapter returns fixed log lines and records the query.
type playerLogAdapter struct {
	device.Adapter
	ctx          context.Context
	lines        []device.LogLine
	filter       device.LogFilter
	since, until time.Time
	id           string
}

func (a *playerLogAdapter) LogRange(ctx context.Context, id string, f device.LogFilter, since, until time.Time) ([]device.LogLine, error) {
	a.ctx = ctx
	a.id, a.filter, a.since, a.until = id, f, since, until
	return a.lines, nil
}

// TestStreamStats_AddsPlayerView: stream_stats passes the server filter
// through, and with device reads that device's PlayerFPS lines over the
// newest session's span and summarises them next to the relay's figures.
func TestStreamStats_AddsPlayerView(t *testing.T) {
	h := newTestHandler(t)
	start := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	end := start.Add(43 * time.Second)
	relay := &fakeStatsRelay{sessions: []streamrelay.SessionStats{{
		SessionID: "s7", Server: "yourworld", StartedAt: start, EndedAt: &end,
		Relay: streamstats.RelaySummary{Seconds: 43, MbpsS2P: streamstats.Dist{P50: 24}},
	}}}
	h.streamRelay = relay
	line := `PlayerFPS: 74.0 fps over 1.00s (74 frames) cmdstream=1 last_wire=30000B last_seq=1 perf=player-render-bound arr=100.0 mbps=24.00 srv=100.0 srv_prod=2.0ms srv_send=0.4ms srv_gap_max=35ms srv_bytes=30000 transit_p50=7.7ms transit_p90=11.0ms clk_err=1.0ms transit_excess=0.5ms shed=27 why="x"`
	ad := &playerLogAdapter{lines: []device.LogLine{
		{Message: line}, {Message: line},
		{Message: "PlayerFPS: 60.0 fps over 1.00s (60 frames) cmdstream=1 last_wire=1B last_seq=1"}, // no perf fields
	}}
	h.android = ad

	res, err := h.handleStreamStats(map[string]any{"server": "yourworld", "device": "Raspberry"})
	if err != nil || res.IsError {
		t.Fatalf("stream_stats: %v %s", err, statsText(res))
	}
	if relay.server != "yourworld" {
		t.Errorf("server filter not passed: %q", relay.server)
	}
	if ad.id != "R5CR112X76K" || ad.filter.Tag != playerLogTag || !strings.Contains(ad.filter.Regex, "PlayerFPS") ||
		!ad.since.Equal(start) || !ad.until.Equal(end) {
		t.Errorf("log query: id=%s filter=%+v %s..%s", ad.id, ad.filter, ad.since, ad.until)
	}
	var out struct {
		Sessions []struct {
			SessionID string `json:"session_id"`
			Relay     struct {
				MbpsS2P struct{ P50 float64 } `json:"mbps_s2p"`
			} `json:"relay"`
			Player *struct {
				Seconds   int                    `json:"seconds"`
				Presented struct{ P50 float64 }  `json:"presented_fps"`
				Shed      struct{ P50 float64 }  `json:"shed_per_s"`
				Transit   *struct{ P50 float64 } `json:"transit_p50_ms"`
			} `json:"player"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(statsText(res)), &out); err != nil {
		t.Fatal(err)
	}
	s := out.Sessions[0]
	if s.SessionID != "s7" || s.Relay.MbpsS2P.P50 != 24 || s.Player == nil || s.Player.Seconds != 2 ||
		s.Player.Presented.P50 != 74 || s.Player.Shed.P50 != 27 || s.Player.Transit == nil || s.Player.Transit.P50 != 7.7 {
		t.Fatalf("result: %s", statsText(res))
	}

	// No usable lines: the session still comes back, with a note.
	ad.lines = nil
	res, _ = h.handleStreamStats(map[string]any{"device": "Raspberry"})
	if res.IsError || !strings.Contains(statsText(res), "player_note") || strings.Contains(statsText(res), `"player":`) {
		t.Fatalf("no lines: %s", statsText(res))
	}
}

func TestStreamStats_NoRelay(t *testing.T) {
	h := newTestHandler(t)
	res, _ := h.handleStreamStats(map[string]any{})
	if !res.IsError {
		t.Fatal("want an error without a relay")
	}
}

func statsText(res *mcpgo.CallToolResult) string {
	if res == nil {
		return ""
	}
	for _, c := range res.Content {
		if tc, ok := c.(mcpgo.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

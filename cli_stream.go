// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/marcelocantos/spyder/internal/cliexit"
	"github.com/marcelocantos/spyder/internal/streamstats"
)

// streamStatsView mirrors one stream_stats row (🎯T283).
type streamStatsView struct {
	SessionID       string                     `json:"session_id"`
	Server          string                     `json:"server"`
	PlayerPathClass string                     `json:"player_path_class"`
	Live            bool                       `json:"live"`
	StartedAt       time.Time                  `json:"started_at"`
	EndedAt         *time.Time                 `json:"ended_at"`
	Relay           streamstats.RelaySummary   `json:"relay"`
	PlayerDevice    string                     `json:"player_device"`
	Player          *streamstats.PlayerSummary `json:"player"`
	PlayerNote      string                     `json:"player_note"`
}

// runStream is `spyder stream stats [SERVER] [--device D] [--samples] [--json]`.
func runStream(args []string) {
	if len(args) == 0 || args[0] != "stats" {
		fatalUsage("stream", fmt.Errorf("want `spyder stream stats [SERVER] [--device D] [--json]`"))
	}
	pf, ctx, cancel := setupCommand("stream", args[1:], []string{"--device"}, []string{"--json", "--samples"}, time.Minute)
	defer cancel()
	call := map[string]any{"samples": pf.bools["--samples"]}
	if len(pf.positional) > 1 {
		fatalUsage("stream", fmt.Errorf("at most one server name"))
	}
	if len(pf.positional) == 1 {
		call["server"] = pf.positional[0]
	}
	if d := pf.flags["--device"]; d != "" {
		call["device"] = d
	}
	if pf.bools["--json"] || pf.bools["--samples"] {
		dispatchAndExit(ctx, "stream_stats", call, true, false)
		return
	}
	res, err := postTool(ctx, "stream_stats", call)
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder stream stats: %v", err)
	}
	if res.IsError {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder stream stats: %s", res.allText())
	}
	var out struct {
		Sessions []streamStatsView `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(res.firstText()), &out); err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder stream stats: parse: %v", err)
	}
	renderStreamStats(os.Stdout, out.Sessions, time.Now())
}

// renderStreamStats prints one block per session, newest first.
func renderStreamStats(w io.Writer, sessions []streamStatsView, now time.Time) {
	if len(sessions) == 0 {
		fmt.Fprintln(w, "No stream sessions yet (live or in the last 64 that ended).")
		return
	}
	for i, s := range sessions {
		if i > 0 {
			fmt.Fprintln(w)
		}
		end := now
		state := "live"
		if s.EndedAt != nil {
			end = *s.EndedAt
			state = "ended " + s.EndedAt.Local().Format("15:04:05")
		}
		r := s.Relay
		fmt.Fprintf(w, "%s  %s  %s, %s, %s path\n", s.SessionID, s.Server, state,
			end.Sub(s.StartedAt).Round(time.Second), s.PlayerPathClass)
		fmt.Fprintf(w, "  server→player  %s Mbit/s  (%s)\n", dist(r.MbpsS2P), mb(r.BytesS2P))
		fmt.Fprintf(w, "  frames sent    %s fps;  %s B/frame, peak %s B\n", dist(r.FPSSent), dist(r.BytesPerFrame), fmt.Sprint(r.MaxFrameBytes))
		fmt.Fprintf(w, "  player→server  %.3f Mbit/s avg\n", r.MbpsP2S.Avg)
		if s.Player != nil {
			p := s.Player
			fmt.Fprintf(w, "  player (%s, %d s)\n", s.PlayerDevice, p.Seconds)
			fmt.Fprintf(w, "    presented %s fps, arrived %s fps, shed %s /s\n", dist(p.Presented), dist(p.Arrived), dist(p.Shed))
			if p.ServerFPS != nil {
				fmt.Fprintf(w, "    server    %s fps, longest frame gap %.0f ms\n", dist(*p.ServerFPS), p.ServerGapMaxMs)
			}
			if p.TransitP50Ms != nil {
				fmt.Fprintf(w, "    transit   median %.1f ms, p90 %.1f ms (medians over seconds)\n", p.TransitP50Ms.P50, p.TransitP90Ms.P50)
			}
			if p.HitchSeconds > 0 {
				fmt.Fprintf(w, "    hitches   %d s with a present gap ≥ 50 ms, %d of them server stalls", p.HitchSeconds, p.StallSeconds)
				if p.StallMs != nil {
					fmt.Fprintf(w, " (%s ms)", dist(*p.StallMs))
				}
				fmt.Fprintln(w)
			}
			fmt.Fprintf(w, "    limited by %s\n", perfCounts(p.Perf))
		} else if s.PlayerNote != "" {
			fmt.Fprintf(w, "  player: %s\n", s.PlayerNote)
		}
	}
}

func dist(d streamstats.Dist) string {
	return fmt.Sprintf("p50 %s (p10 %s, p90 %s, max %s)", g(d.P50), g(d.P10), g(d.P90), g(d.Max))
}

func g(v float64) string { return fmt.Sprintf("%.4g", v) }

func mb(b uint64) string { return fmt.Sprintf("%.1f MB", float64(b)/1e6) }

func perfCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return m[keys[i]] > m[keys[j]] || m[keys[i]] == m[keys[j]] && keys[i] < keys[j] })
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s %d s", k, m[k])
	}
	return strings.Join(parts, ", ")
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/streamrelay"
	"github.com/marcelocantos/spyder/internal/streamstats"
)

// StreamStatsSource is the part of *streamrelay.Relay stream_stats reads
// (🎯T283).
type StreamStatsSource interface {
	Stats(server string, withSamples bool) []streamrelay.SessionStats
}

// playerLogTag is the Android logcat tag the spyder player logs under.
const playerLogTag = "SpyderPlayer"

// playerFPSRegex selects the player's per-second line.
const playerFPSRegex = `PlayerFPS: `

// streamStatsRow is one session, with the player's own view when a device
// was named.
type streamStatsRow struct {
	streamrelay.SessionStats
	PlayerDevice string                     `json:"player_device,omitempty"`
	Player       *streamstats.PlayerSummary `json:"player,omitempty"`
	PlayerNote   string                     `json:"player_note,omitempty"`
}

// handleStreamStats reports the bandwidth of live and recently ended stream
// sessions. With device, the newest session also gets the player's own
// per-second view, read from that device's log for the session's span.
func (h *Handler) handleStreamStats(args map[string]any) (*mcpgo.CallToolResult, error) {
	return h.handleStreamStatsContext(device.WithInteractive(context.Background()), args)
}

func (h *Handler) handleStreamStatsContext(ctx context.Context, args map[string]any) (*mcpgo.CallToolResult, error) {
	src, ok := h.streamRelay.(StreamStatsSource)
	if !ok || src == nil {
		return toolErr("stream_stats: the stream relay is not running in this daemon")
	}
	server := optString(args, "server")
	withSamples, _ := args["samples"].(bool)
	sessions := src.Stats(server, withSamples)
	rows := make([]streamStatsRow, len(sessions))
	for i, s := range sessions {
		rows[i] = streamStatsRow{SessionStats: s}
	}

	if dev := optString(args, "device"); dev != "" {
		if len(rows) == 0 {
			return toolErr("stream_stats: no stream sessions%s to match the player's log against", forServer(server))
		}
		h.mu.Lock()
		adapter, platform, id, err := h.resolveAdapter(dev)
		h.mu.Unlock()
		if err != nil {
			return toolErr("stream_stats: %v", err)
		}
		r := &rows[0]
		r.PlayerDevice = dev
		until := time.Now()
		if r.EndedAt != nil {
			until = *r.EndedAt
		}
		filter := device.LogFilter{Regex: playerFPSRegex}
		if platform == "android" {
			filter.Tag = playerLogTag
		}
		lines, err := adapter.LogRange(ctx, id, filter, r.StartedAt, until)
		var secs []streamstats.PlayerSecond
		for _, l := range lines {
			if p, ok := streamstats.ParsePlayerFPS(l.Message); ok {
				secs = append(secs, p)
			}
		}
		switch {
		case err != nil:
			r.PlayerNote = "reading the player's log: " + err.Error()
		case len(secs) == 0:
			r.PlayerNote = fmt.Sprintf("no PlayerFPS lines with perf fields on %s between %s and %s: another device ran the player, its log rolled over, or the player predates them",
				dev, r.StartedAt.Format(time.TimeOnly), until.Format(time.TimeOnly))
		default:
			sum := streamstats.SummarizePlayer(secs)
			r.Player = &sum
		}
	}
	return toolJSON(map[string]any{"sessions": rows})
}

func forServer(server string) string {
	if server == "" {
		return ""
	}
	return " for " + server
}

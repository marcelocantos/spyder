// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package streamrelay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestRelay_StatsLiveAndAfterEnd is the 🎯T283 relay oracle: a known
// sequence of frames piped through a real session shows up as per-interval
// samples while it runs, and its summary (totals, frame size, peak frame)
// stays available after the player leaves.
func TestRelay_StatsLiveAndAfterEnd(t *testing.T) {
	relay := New()
	relay.sampleInterval = 50 * time.Millisecond
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/server", relay.HandleServerSideband)
	mux.HandleFunc("/ws/server/wire/", relay.HandleServerWire)
	mux.HandleFunc("/stream/player/", relay.HandlePlayerConnect)
	mux.HandleFunc("/stream/stats", relay.HandleStats)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sideband, _, err := websocket.Dial(ctx, base+"/ws/server?name=bw", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sideband.Close(websocket.StatusNormalClosure, "") })
	if !waitFor(2*time.Second, func() bool { return len(relay.Servers()) == 1 }) {
		t.Fatal("server not registered")
	}
	player, _, err := websocket.Dial(ctx, base+"/stream/player/bw", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, msg, err := sideband.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var attach struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(msg, &attach)
	wire, _, err := websocket.Dial(ctx, base+"/ws/server/wire/"+attach.SessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wire.Close(websocket.StatusNormalClosure, "") })

	// 20 frames of 1000 bytes and one of 5000, spread over ~6 intervals.
	const frames, frameSize, bigFrame = 20, 1000, 5000
	for i := range frames + 1 {
		size := frameSize
		if i == frames {
			size = bigFrame
		}
		if err := wire.Write(ctx, websocket.MessageBinary, make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := player.Read(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := player.Write(ctx, websocket.MessageBinary, make([]byte, 40)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := wire.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if !waitFor(2*time.Second, func() bool {
		st := relay.Stats("bw", false)
		return len(st) == 1 && st[0].Relay.Seconds >= 3
	}) {
		t.Fatalf("live stats never gathered samples: %+v", relay.Stats("bw", false))
	}
	live := relay.Stats("bw", true)[0]
	if !live.Live || live.EndedAt != nil || len(live.Samples) != live.Relay.Seconds {
		t.Fatalf("live session: %+v", live)
	}
	if other := relay.Stats("nope", false); len(other) != 0 {
		t.Fatalf("server filter: %+v", other)
	}

	_ = player.Close(websocket.StatusNormalClosure, "")
	if !waitFor(2*time.Second, func() bool {
		st := relay.Stats("bw", false)
		return len(st) == 1 && !st[0].Live
	}) {
		t.Fatalf("ended session not retained: %+v", relay.Stats("bw", false))
	}

	// The summary survives through the HTTP endpoint too.
	resp, err := http.Get(srv.URL + "/stream/stats?server=bw")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Sessions []SessionStats `json:"sessions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || len(body.Sessions) != 1 {
		t.Fatalf("GET /stream/stats: %+v %v", body, err)
	}
	got := body.Sessions[0]
	want := uint64(frames*frameSize + bigFrame)
	if got.EndedAt == nil || got.Relay.BytesS2P != want || got.Relay.FramesS2P != frames+1 {
		t.Fatalf("ended totals: bytes %d frames %d, want %d / %d (%+v)",
			got.Relay.BytesS2P, got.Relay.FramesS2P, want, frames+1, got)
	}
	if got.Relay.BytesP2S != 40 || got.Relay.FramesP2S != 1 || got.Relay.MaxFrameBytes != bigFrame {
		t.Fatalf("upstream / peak frame: %+v", got.Relay)
	}
	if got.Relay.BytesPerFrame.P10 < frameSize || got.Relay.BytesPerFrame.Max > bigFrame || got.Relay.MbpsS2P.Max <= 0 {
		t.Fatalf("distributions: %+v", got.Relay)
	}
	if got.Samples != nil {
		t.Fatal("samples must be omitted unless asked for")
	}
}

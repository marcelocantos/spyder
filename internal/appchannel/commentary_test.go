// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func waitCommentary(t *testing.T, c *CommentaryStream, after uint64, want int) []CommentaryEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var got []CommentaryEvent
	for len(got) < want {
		events, _, err := c.Wait(ctx, after)
		if err != nil {
			t.Fatalf("commentary: %d of %d events: %v", len(got), want, err)
		}
		got = append(got, events...)
		after = events[len(events)-1].N
	}
	return got
}

// A listen's pushes reach the stream in order, tagged with the session, and
// a session that drops mid-listen is closed for the reader.
func TestCommentaryPushesReachStream(t *testing.T) {
	m, l := startManagerAndListener(t)
	app := newFakeApp(t, fmt.Sprintf("127.0.0.1:%d", l.Port), []string{})
	s := waitForSession(t, l)

	pcm := make([]byte, 3200)
	pcm[0] = 7
	_ = app.push(PushMicState, map[string]any{"state": "listening", "source": "feed", "rate": 16000, "wall_ms": 5})
	_ = app.push(PushMic, map[string]any{"seq": 0, "t_ms": 0, "pcm": pcm})
	_ = app.push(PushMicContext, map[string]any{"t_ms": 0, "state": map[string]any{"biome": "dunes"}})
	_ = app.push(PushMic, map[string]any{"seq": 1, "t_ms": 100, "pcm": []byte{}}) // refused: empty
	_ = app.push(PushMicSpeech, map[string]any{"on": false, "t_ms": 800})

	got := waitCommentary(t, m.Commentary(), 0, 4)
	if got[0].Kind != CommentaryState || got[0].State != "listening" || got[0].Session != s.ID || got[0].Rate != 16000 {
		t.Errorf("state event = %+v", got[0])
	}
	if got[1].Kind != CommentaryAudio || len(got[1].PCM) != 3200 || got[1].PCM[0] != 7 {
		t.Errorf("audio event: kind %q, %d bytes", got[1].Kind, len(got[1].PCM))
	}
	if v, _ := got[2].Value.(map[string]any); got[2].Kind != CommentaryContext || v["biome"] != "dunes" {
		t.Errorf("context event = %+v", got[2])
	}

	if got[3].Kind != CommentarySpeech || got[3].On || got[3].TMS != 800 {
		t.Errorf("speech event = %+v", got[3])
	}

	app.close()
	end := waitCommentary(t, m.Commentary(), got[3].N, 1)
	if end[0].Kind != CommentaryState || end[0].State != "off" || end[0].Error == "" {
		t.Errorf("after the app dropped: %+v", end[0])
	}
}

// A LAN listener takes any caller that reaches its port, so its sessions'
// audio is not carried.
func TestCommentaryRefusedFromLANListener(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	l, err := m.GetOrCreateListenerAt(AppKey{DeviceID: "phone", BundleID: "com.example.game"}, true)
	if err != nil {
		t.Fatal(err)
	}
	app := newFakeApp(t, fmt.Sprintf("127.0.0.1:%d", l.Port), []string{})
	defer app.close()
	waitForSession(t, l)
	_ = app.push(PushMicState, map[string]any{"state": "listening"})
	_ = app.push(PushMic, map[string]any{"seq": 0, "pcm": make([]byte, 3200)})
	time.Sleep(200 * time.Millisecond)
	if events, _, _ := m.Commentary().After(0); len(events) != 0 {
		t.Fatalf("a LAN session's commentary was carried: %+v", events)
	}
}

// A reader that was away past the bound is told how much it missed.
func TestCommentaryStreamBounded(t *testing.T) {
	c := newCommentaryStream()
	frame := make([]byte, 3200)
	total := commentaryKeepBytes/len(frame) + 50
	for i := 0; i < total; i++ {
		c.add(CommentaryEvent{Kind: CommentaryAudio, PCM: frame})
	}
	events, lost, _ := c.After(0)
	if lost == 0 || int(lost)+len(events) != total {
		t.Fatalf("lost %d + kept %d, want %d in all", lost, len(events), total)
	}
	if events[0].N != lost+1 {
		t.Fatalf("first kept event is %d after %d lost", events[0].N, lost)
	}
}

// An app waiting for a listener (ready, its microphone still closed) that
// goes away is closed for the reader too, so the reader stops leasing it.
func TestCommentaryReadySessionClosedOnDrop(t *testing.T) {
	m, l := startManagerAndListener(t)
	app := newFakeApp(t, fmt.Sprintf("127.0.0.1:%d", l.Port), []string{})
	waitForSession(t, l)
	_ = app.push(PushMicState, map[string]any{"state": "ready"})
	got := waitCommentary(t, m.Commentary(), 0, 1)
	app.close()
	end := waitCommentary(t, m.Commentary(), got[0].N, 1)
	if end[0].State != "off" {
		t.Fatalf("after a ready app dropped: %+v", end[0])
	}
}

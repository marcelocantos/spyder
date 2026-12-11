// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/spyder/internal/device"
)

func TestPlayerLaunchEnv_Probes(t *testing.T) {
	plain := playerLaunchEnv("127.0.0.1:3030", "tiltbuggy", false, nil)
	for k := range plain {
		if strings.HasPrefix(k, "SPYDER_") {
			t.Fatalf("no probe asked, but env has %s", k)
		}
	}
	if plain["stream_addr"] != "127.0.0.1:3030" || plain["SERVER_NAME"] != "tiltbuggy" {
		t.Fatalf("stream inject keys: %v", plain)
	}
	seq := 120
	env := playerLaunchEnv("127.0.0.1:3030", "tiltbuggy", true, &seq)
	if env["SPYDER_TOUCH_PROBE"] != "1" || env["SPYDER_PARITY_SEQ"] != "120" {
		t.Fatalf("probe env: %v", env)
	}
}

func TestLaunchPlayer_RejectsNegativeParitySeq(t *testing.T) {
	h := newTestHandler(t)
	res, err := h.handleLaunchPlayer(map[string]any{"device": "Raspberry", "parity_seq": float64(-1)})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("parity_seq -1 accepted")
	}
}

func TestParityContainerPath_MatchesPlayer(t *testing.T) {
	// player/src/PlayerRender.cpp: Android files/parity, iOS Documents/parity.
	if got := parityContainerPath("android", 7); got != "files/parity/player_7.png" {
		t.Fatalf("android: %q", got)
	}
	if got := parityContainerPath("ios", 7); got != "Documents/parity/player_7.png" {
		t.Fatalf("ios: %q", got)
	}
}

// The Android pull reads the frame with run-as and writes it to the host.
func TestPullParityFrame_Android(t *testing.T) {
	h := newTestHandler(t)
	h.android = &device.AndroidAdapter{}
	png := []byte("\x89PNG\r\n\x1a\nfake")
	var got []string
	restore := device.SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		got = args
		return png, nil, nil
	})
	defer restore()

	res, err := h.handlePullParityFrame(map[string]any{"device": "Raspberry", "seq": float64(42)})
	if err != nil || res.IsError {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	want := "-s R5CR112X76K exec-out run-as com.spyder.player cat files/parity/player_42.png"
	if strings.Join(got, " ") != want {
		t.Fatalf("adb %q, want %q", strings.Join(got, " "), want)
	}
	var out pullParityFrameResult
	if err := json.Unmarshal([]byte(resultErrorText(t, res)), &out); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out.Path)
	if err != nil || string(data) != string(png) {
		t.Fatalf("host file %s: %q err=%v", out.Path, data, err)
	}
	if !strings.HasSuffix(out.Path, filepath.Join("parity", "R5CR112X76K", "player_42.png")) {
		t.Fatalf("default path %s", out.Path)
	}
}

// A frame the player has not written yet is an error naming the cause.
func TestPullParityFrame_AndroidMissing(t *testing.T) {
	h := newTestHandler(t)
	h.android = &device.AndroidAdapter{}
	restore := device.SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		return []byte("cat: files/parity/player_42.png: No such file or directory\n"), nil, nil
	})
	defer restore()
	res, err := h.handlePullParityFrame(map[string]any{"device": "Raspberry", "seq": float64(42)})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(resultErrorText(t, res), "No such file") {
		t.Fatalf("want missing-file error, got %+v", res)
	}
}

func TestLaunchPlayer_RejectsUnknownVariant(t *testing.T) {
	h := newTestHandler(t)
	res, err := h.handleLaunchPlayer(map[string]any{"device": "iPad", "variant": "sideways"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(resultErrorText(t, res), "want portrait, landscape or any") {
		t.Fatalf("got %+v", res)
	}
}

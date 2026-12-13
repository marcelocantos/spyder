// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

const packagesTail = "\n--- packages ---\npackage:com.canticode.orthograph uid:10398\npackage:com.canticode.jevons uid:10401\npackage:com.android.systemui uid:10061\n"

// A real S24 dump with nothing recording or playing: its log is full of
// Orthograph's dictations, each stopped.
func TestAndroidAudioIdleDeviceHasNoSession(t *testing.T) {
	raw, err := os.ReadFile("testdata/dumpsys-audio-s24-idle.txt")
	if err != nil {
		t.Fatal(err)
	}
	uses, err := parseAndroidAudio(string(raw) + packagesTail)
	if err != nil {
		t.Fatal(err)
	}
	if len(uses) != 0 {
		t.Fatalf("an idle device reports %v", uses)
	}
}

func TestAndroidAudioRecordingAndPlaying(t *testing.T) {
	raw, err := os.ReadFile("testdata/dumpsys-audio-s24-idle.txt")
	if err != nil {
		t.Fatal(err)
	}
	dump := string(raw)
	// A dictation starts in the Jevons app; a spoken reply plays in Orthograph's.
	dump = strings.Replace(dump, "### Recording Activity\n", "### Recording Activity\n"+
		"12-13 19:00:00:000 rec start riid:9001 uid:10401 session:4001 src:VOICE_RECOGNITION not silenced pack:com.canticode.jevons\n"+
		"12-13 19:00:01:000 rec update riid:9001 uid:10401 session:4001 src:VOICE_RECOGNITION not silenced pack:com.canticode.jevons\n", 1)
	dump = strings.Replace(dump, "  players:\n", "  players:\n"+
		"  AudioPlaybackConfiguration piid:7001 deviceIds:[] type:android.media.MediaPlayer u/pid:10398/555 state:started attr:AudioAttributes: usage=USAGE_ASSISTANT sessionId:1\n"+
		"  AudioPlaybackConfiguration piid:7002 deviceIds:[] type:android.media.SoundPool u/pid:10061/3089 state:idle attr:AudioAttributes: usage=USAGE_ASSISTANCE_SONIFICATION sessionId:0\n", 1)
	uses, err := parseAndroidAudio(dump + packagesTail)
	if err != nil {
		t.Fatal(err)
	}
	want := []AudioUse{{"com.canticode.jevons", AudioRecording}, {"com.canticode.orthograph", AudioPlaying}}
	if !reflect.DeepEqual(uses, want) {
		t.Fatalf("got %v, want %v", uses, want)
	}
	// The dictation stops: only the reply plays.
	stopped := strings.Replace(dump, "### Recording Activity\n", "### Recording Activity\n", 1) +
		"" // events are in order: append the stop after the start
	stopped = strings.Replace(stopped, "pack:com.canticode.jevons\n12-13 10:03", "pack:com.canticode.jevons\n12-13 19:00:02:000 rec stop riid:9001 uid:10401 session:4001 src:VOICE_RECOGNITION not silenced pack:com.canticode.jevons\n12-13 10:03", 1)
	uses, _ = parseAndroidAudio(stopped + packagesTail)
	if !reflect.DeepEqual(uses, []AudioUse{{"com.canticode.orthograph", AudioPlaying}}) {
		t.Fatalf("after the stop: %v", uses)
	}
}

func TestAndroidAudioNoAnswerIsAnError(t *testing.T) {
	if _, err := parseAndroidAudio("error: closed\n"); err == nil {
		t.Fatal("a device that did not answer reported no audio")
	}
}

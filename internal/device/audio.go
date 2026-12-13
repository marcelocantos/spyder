// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// An app holding an active audio session is in use whatever the screen
// says: the owner dictating with the screen off, or listening to a spoken
// reply in their pocket. Replacing that app ends what they are saying or
// hearing (an install killed a dictation on the owner's Fold, 2026-12-13).
// So "in use" covers the order's own app and any owner app that is
// recording or playing, and an install waits for it to stop.

// AudioUse is one app with an active audio session.
type AudioUse struct {
	Package string `json:"package"`
	// Kind is AudioRecording (the microphone) or AudioPlaying.
	Kind string `json:"kind"`
}

const (
	AudioRecording = "recording"
	AudioPlaying   = "playing"
)

// AudioProber is implemented by adapters that can say which apps hold an
// active audio session. iOS cannot, and says nothing.
type AudioProber interface {
	AudioInUse(ctx context.Context, id string) ([]AudioUse, error)
}

// androidAudioScript reads the audio service's playback and recording
// monitors, and the uid of every package (a player is listed by uid).
const androidAudioScript = `dumpsys audio; echo "--- packages ---"; cmd package list packages -U`

// AudioInUse lists the apps recording or playing on the device now.
func (a *AndroidAdapter) AudioInUse(ctx context.Context, id string) ([]AudioUse, error) {
	out, stderr, err := adbProbe(ctx, "-s", id, "shell", androidAudioScript)
	if err != nil {
		return nil, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	return parseAndroidAudio(string(out))
}

var (
	// "12-13 10:05:35:184 rec start riid:1903 uid:10398 session:2193 src:VOICE_RECOGNITION not silenced pack:com.canticode.orthograph"
	recEventRE = regexp.MustCompile(`\brec (start|update|stop|release|mute|unmute)\b.*\briid:(\d+)\b.*\bpack:([A-Za-z0-9._]+)`)
	// "  AudioPlaybackConfiguration piid:151 ... u/pid:1000/1718 state:started ..."
	playerRE = regexp.MustCompile(`AudioPlaybackConfiguration piid:(\d+)\b.*\bu/pid:(\d+)/\d+\b.*\bstate:(\w+)`)
	// "... new player piid:2703 uid/pid:10394/6788 package:com.minicades.stockcars ..."
	newPlayerRE = regexp.MustCompile(`new player piid:(\d+)\b.*\bpackage:([A-Za-z0-9._]+)`)
	// "package:com.android.contactspicker uid:10363"
	packageUIDRE = regexp.MustCompile(`^package:([A-Za-z0-9._]+) uid:(\d+)`)
)

// parseAndroidAudio reads androidAudioScript's output. Recording: the
// recording monitor's log, where a session (riid) whose latest event is a
// start or an update, not a stop or release, is recording now. Playing: a
// player the playback monitor lists as started, named by the log's "new
// player" line or else by its uid. It fails when the output has neither
// monitor: a device that did not answer is not a device with nothing on.
func parseAndroidAudio(out string) ([]AudioUse, error) {
	if !strings.Contains(out, "RecordActivityMonitor") || !strings.Contains(out, "PlaybackActivityMonitor") {
		return nil, fmt.Errorf("dumpsys audio did not report its playback and recording monitors")
	}
	dump, packages, _ := strings.Cut(out, "--- packages ---")
	byUID := map[string][]string{}
	for line := range strings.SplitSeq(packages, "\n") {
		if m := packageUIDRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			byUID[m[2]] = append(byUID[m[2]], m[1])
		}
	}
	latest := map[string]struct{ event, pkg string }{}
	piidPackage := map[string]string{}
	type player struct{ piid, uid string }
	var started []player
	for line := range strings.SplitSeq(dump, "\n") {
		if m := recEventRE.FindStringSubmatch(line); m != nil {
			latest[m[2]] = struct{ event, pkg string }{m[1], m[3]}
			continue
		}
		if m := newPlayerRE.FindStringSubmatch(line); m != nil {
			piidPackage[m[1]] = m[2]
			continue
		}
		if m := playerRE.FindStringSubmatch(line); m != nil && m[3] == "started" {
			started = append(started, player{m[1], m[2]})
		}
	}
	seen := map[AudioUse]bool{}
	var uses []AudioUse
	add := func(u AudioUse) {
		if u.Package != "" && !seen[u] {
			seen[u] = true
			uses = append(uses, u)
		}
	}
	for _, r := range latest {
		switch r.event {
		case "start", "update", "unmute", "mute":
			add(AudioUse{Package: r.pkg, Kind: AudioRecording})
		}
	}
	for _, p := range started {
		if pkg := piidPackage[p.piid]; pkg != "" {
			add(AudioUse{Package: pkg, Kind: AudioPlaying})
			continue
		}
		for _, pkg := range byUID[p.uid] {
			add(AudioUse{Package: pkg, Kind: AudioPlaying})
		}
	}
	sort.Slice(uses, func(i, j int) bool {
		if uses[i].Package != uses[j].Package {
			return uses[i].Package < uses[j].Package
		}
		return uses[i].Kind < uses[j].Kind
	})
	return uses, nil
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// An app holding an active audio session is in use whatever the screen
// says: the owner dictating with the screen off, or listening to a spoken
// reply in their pocket. Replacing that app ends what they are saying or
// hearing (an install killed a dictation on the owner's Fold, 2026-12-13).
//
// The reliable witness is the app itself. The owner's apps (Orthograph,
// Jevons) keep a small file, BusyFile, in their own storage that says
// whether they are recording or playing, which spyder reads without
// guessing. For an app that keeps no such file, Android's audio service
// is read as a second signal. Whatever cannot be told is AudioUnknown,
// never silence: an install waits on it.

// AudioUse is what spyder could tell about one app's audio.
type AudioUse struct {
	Package string `json:"package"`
	// Kind is AudioRecording, AudioPlaying, AudioUpdating, AudioSilent or
	// AudioUnknown.
	Kind string `json:"kind"`
	// Source is AudioFromApp (the app's own BusyFile) or AudioFromSystem
	// (the platform's audio service or process list).
	Source string `json:"source"`
	// Detail says what the kind rests on, or why it is unknown.
	Detail string `json:"detail,omitempty"`
}

const (
	AudioRecording = "recording"
	AudioPlaying   = "playing"
	// AudioUpdating is not audio: the app says its own updater has
	// committed a silent install, so Android is replacing it right now
	// (🎯T1541). It holds spyder's install of the same build back like a
	// recording does, and for the same reason: replacing the app a second
	// time kills it twice.
	AudioUpdating = "updating"
	AudioSilent   = "silent"
	AudioUnknown  = "unknown"

	AudioFromApp    = "app"
	AudioFromSystem = "system"
)

// Busy reports whether the app is recording or playing, or being replaced
// by its own updater.
func (u AudioUse) Busy() bool {
	return u.Kind == AudioRecording || u.Kind == AudioPlaying || u.Kind == AudioUpdating
}

// AudioProber is implemented by adapters that can say whether apps hold
// an active audio session. It answers for every package asked, one
// AudioUse each, in the order asked; an error means it could say nothing.
type AudioProber interface {
	AudioInUse(ctx context.Context, id string, packages []string) ([]AudioUse, error)
}

// BusyFile is the name of the file an owner app keeps in its own storage
// to say whether it is recording or playing: on Android in its
// app-specific external files directory (Context.getExternalFilesDir),
// on iOS in its Documents directory. It is key=value lines:
//
//	state=recording|playing|idle
//	pid=<the writing process>   (Android)
//	at=<unix milliseconds of the last write>
//	updating=<versionCode>      (Android only: the app's own updater has
//	                             committed a silent install of that version)
//
// While it is recording or playing the app rewrites it every
// BusyHeartbeat, so a file left behind by an app that died says so by
// its age (iOS) or its pid (Android).
const BusyFile = "spyder-busy"

const (
	// BusyHeartbeat is how often a busy app rewrites BusyFile.
	BusyHeartbeat = 10 * time.Second
	// After busyStale an iOS claim needs a fresh process check.
	busyStale = 6 * BusyHeartbeat
	// An updating claim is believed this long after it was written: a
	// silent install answers within moments and the app gives up on it
	// after two minutes, so a claim older than this is a stuck app, not an
	// install in flight.
	updatingFresh = 3 * time.Minute
	// busySkew is how far ahead of the host's clock a claim's time may be
	// and still count as written "now". The Android claim is stamped by
	// the phone and read against the host clock, so the two clocks may
	// disagree; anything later than this is not a clock difference, it is
	// a claim that would otherwise stay fresh for as long as its process
	// lives.
	busySkew = 30 * time.Second
)

// busyNow is the clock a claim's age is read against.
var busyNow = time.Now

// busyClaim is BusyFile as read.
type busyClaim struct {
	published bool
	state     string
	pid       int
	at        time.Time
	updating  string // the versionCode the app's updater is installing, or ""
	err       string // why a published file cannot be believed
}

// fresh says whether the claim was written recently enough to believe an
// install is still in flight. A claim with no time is not fresh, and
// neither is one dated beyond busySkew in the future. The age is read
// against the host clock: the Android probe returns no device time, so
// busySkew absorbs a difference between the two.
func (c busyClaim) fresh() bool {
	if c.at.IsZero() {
		return false
	}
	age := busyNow().Sub(c.at)
	return age >= -busySkew && age < updatingFresh
}

// parseBusyFile reads BusyFile's text. A file that is absent or empty is
// unpublished; one that is there but says nothing usable is an error.
func parseBusyFile(text string) busyClaim {
	var c busyClaim
	text = strings.TrimSpace(text)
	if text == "" {
		return c
	}
	c.published = true
	for line := range strings.SplitSeq(text, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "state":
			c.state = v
		case "pid":
			c.pid, _ = strconv.Atoi(v)
		case "at":
			if ms, err := strconv.ParseInt(v, 10, 64); err == nil && ms > 0 {
				c.at = time.UnixMilli(ms)
			}
		case "updating":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				c.updating = v
			}
		}
	}
	switch c.state {
	case AudioRecording, AudioPlaying, "idle":
	default:
		c.err = fmt.Sprintf("%s says state %q", BusyFile, c.state)
	}
	return c
}

// --- Android --------------------------------------------------------------

// androidBusyScript reads pkg's BusyFile and the pids of its process.
func androidBusyScript(pkg string) string {
	return `cat /sdcard/Android/data/` + pkg + `/files/` + BusyFile + ` 2>/dev/null; echo; echo "running=$(pidof ` + pkg + `)"`
}

// androidAudioScript reads the audio service's playback and recording
// monitors and the media sessions: the second signal, for apps that keep
// no BusyFile.
const androidAudioScript = `dumpsys audio; echo "--- media_session ---"; dumpsys media_session`

// androidAppAudioScript reads what is known of one app for the second
// signal: whether its microphone app-op is running, and its uid.
func androidAppAudioScript(pkg string) string {
	return `cmd appops get ` + pkg + ` RECORD_AUDIO; echo "--- uid ---"; cmd package list packages -U ` + pkg
}

// AudioInUse says, for each package, whether it is recording or playing.
func (a *AndroidAdapter) AudioInUse(ctx context.Context, id string, packages []string) ([]AudioUse, error) {
	uses := make([]AudioUse, len(packages))
	var fallback []int
	for i, pkg := range packages {
		if !validPackageName(pkg) {
			uses[i] = AudioUse{Package: pkg, Kind: AudioUnknown, Detail: "not a package name"}
			continue
		}
		out, stderr, err := adbProbe(ctx, "-s", id, "shell", androidBusyScript(pkg))
		if err != nil {
			return nil, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
		}
		u, published := androidBusyVerdict(pkg, string(out))
		uses[i] = u
		if !published {
			fallback = append(fallback, i)
		}
	}
	if len(fallback) == 0 {
		return uses, nil
	}
	dump, stderr, err := adbProbe(ctx, "-s", id, "shell", androidAudioScript)
	if err != nil {
		return nil, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	sys, err := parseAndroidAudio(string(dump))
	if err != nil {
		for _, i := range fallback {
			uses[i] = AudioUse{Package: packages[i], Kind: AudioUnknown, Source: AudioFromSystem, Detail: err.Error()}
		}
		return uses, nil
	}
	for _, i := range fallback {
		pkg := packages[i]
		out, stderr, err := adbProbe(ctx, "-s", id, "shell", androidAppAudioScript(pkg))
		if err != nil {
			return nil, fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
		}
		uses[i] = sys.verdict(pkg, string(out))
	}
	return uses, nil
}

// androidBusyVerdict reads androidBusyScript's output. published is false
// when the app keeps no BusyFile, and the second signal must answer.
func androidBusyVerdict(pkg, out string) (AudioUse, bool) {
	body, tail, found := strings.Cut(out, "running=")
	u := AudioUse{Package: pkg, Source: AudioFromApp}
	if !found {
		u.Kind, u.Detail = AudioUnknown, "the device did not answer the "+BusyFile+" read"
		return u, true
	}
	c := parseBusyFile(body)
	if !c.published {
		return AudioUse{Package: pkg}, false
	}
	running := strings.Fields(strings.TrimSpace(tail))
	switch {
	case c.err != "":
		u.Kind, u.Detail = AudioUnknown, c.err
	case c.state == "idle" && c.updating != "" && slices.Contains(running, strconv.Itoa(c.pid)) && c.fresh():
		u.Kind, u.Detail = AudioUpdating, fmt.Sprintf("%s says its updater is installing version %s", BusyFile, c.updating)
	case c.state == "idle":
		u.Kind, u.Detail = AudioSilent, BusyFile+" says idle"
	case c.pid <= 0:
		u.Kind, u.Detail = AudioUnknown, BusyFile+" says "+c.state+" but names no process"
	case !slices.Contains(running, strconv.Itoa(c.pid)):
		// The process that said so has ended: nothing of it is sounding.
		u.Kind, u.Detail = AudioSilent, fmt.Sprintf("%s says %s, but process %d has ended", BusyFile, c.state, c.pid)
	default:
		u.Kind, u.Detail = c.state, BusyFile+" says "+c.state
	}
	return u, true
}

var (
	// "12-13 10:05:35:184 rec start riid:1903 uid:10398 session:2193 src:VOICE_RECOGNITION not silenced pack:com.canticode.orthograph"
	recEventRE = regexp.MustCompile(`\brec (start|update|stop|release|mute|unmute)\b.*\briid:(\d+)\b.*\bpack:([A-Za-z0-9._]+)`)
	// "  AudioPlaybackConfiguration piid:151 ... u/pid:1000/1718 state:started ..."
	playerRE = regexp.MustCompile(`AudioPlaybackConfiguration piid:(\d+)\b.*\bu/pid:(\d+)/\d+\b.*\bstate:(\w+)`)
	// "package:com.android.contactspicker uid:10363"
	packageUIDRE = regexp.MustCompile(`^package:([A-Za-z0-9._]+) uid:(\d+)`)
	// media_session: "    package=com.example.app" then, within the
	// same record, "state=PlaybackState {state=PLAYING(3), ..." (older
	// releases print "state=3").
	sessionPackageRE = regexp.MustCompile(`^\s*package=([A-Za-z0-9._]+)\s*$`)
	sessionStateRE   = regexp.MustCompile(`state=PlaybackState \{state=(?:PLAYING\(3\)|3[,} ])`)
)

// androidAudio is the audio service as androidAudioScript read it.
type androidAudio struct {
	recording map[string]bool // packages whose latest recording event is a start
	recLogged map[string]bool // packages the recording log mentions at all
	started   map[string]bool // uids with a started player
	sessions  map[string]bool // packages with a media session that is playing
}

// parseAndroidAudio reads androidAudioScript's output. It fails when the
// output lacks either monitor: a device that did not answer is not a
// device with nothing on.
func parseAndroidAudio(out string) (*androidAudio, error) {
	if !strings.Contains(out, "RecordActivityMonitor") || !strings.Contains(out, "PlaybackActivityMonitor") {
		return nil, fmt.Errorf("dumpsys audio did not report its playback and recording monitors")
	}
	dump, media, _ := strings.Cut(out, "--- media_session ---")
	s := &androidAudio{recording: map[string]bool{}, recLogged: map[string]bool{}, started: map[string]bool{}, sessions: map[string]bool{}}
	latest := map[string]struct{ event, pkg string }{}
	for line := range strings.SplitSeq(dump, "\n") {
		if m := recEventRE.FindStringSubmatch(line); m != nil {
			latest[m[2]] = struct{ event, pkg string }{m[1], m[3]}
			s.recLogged[m[3]] = true
			continue
		}
		if m := playerRE.FindStringSubmatch(line); m != nil && m[3] == "started" {
			s.started[m[2]] = true
		}
	}
	for _, r := range latest {
		switch r.event {
		case "start", "update", "unmute", "mute":
			s.recording[r.pkg] = true
		}
	}
	pkg := ""
	for line := range strings.SplitSeq(media, "\n") {
		if m := sessionPackageRE.FindStringSubmatch(line); m != nil {
			pkg = m[1]
			continue
		}
		if pkg != "" && sessionStateRE.MatchString(line) {
			s.sessions[pkg] = true
		}
	}
	return s, nil
}

// verdict is the second signal's answer for pkg, given
// androidAppAudioScript's output for it. Recording: the microphone
// app-op is running, or the recording log's latest event for the app is
// a start. Playing: a started player under the app's uid, or a media
// session of the app that is playing. A player is matched by uid, so a
// player whose package cannot be named never hides the app's own.
func (s *androidAudio) verdict(pkg, out string) AudioUse {
	u := AudioUse{Package: pkg, Source: AudioFromSystem}
	ops, uids, found := strings.Cut(out, "--- uid ---")
	if !found {
		u.Kind, u.Detail = AudioUnknown, "the device did not answer the app's audio read"
		return u
	}
	uid := ""
	for line := range strings.SplitSeq(uids, "\n") {
		if m := packageUIDRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil && m[1] == pkg {
			uid = m[2]
		}
	}
	if uid == "" {
		// Not installed: nothing of it can be sounding.
		u.Kind, u.Detail = AudioSilent, pkg+" is not installed"
		return u
	}
	micRunning := false
	for line := range strings.SplitSeq(ops, "\n") {
		if strings.Contains(line, "RECORD_AUDIO:") && strings.Contains(strings.ToLower(line), "running") {
			micRunning = true
		}
	}
	switch {
	case micRunning:
		u.Kind, u.Detail = AudioRecording, "its microphone app-op is running"
	case s.recording[pkg]:
		u.Kind, u.Detail = AudioRecording, "the recording log's latest event for it is a start"
	case s.started[uid]:
		u.Kind, u.Detail = AudioPlaying, "a player under its uid "+uid+" is started"
	case s.sessions[pkg]:
		u.Kind, u.Detail = AudioPlaying, "its media session is playing"
	default:
		u.Kind, u.Detail = AudioSilent, "no recording, player or media session of it is active"
	}
	return u
}

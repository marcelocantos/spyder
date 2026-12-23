// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios/appservice"
)

const (
	orthograph = "com.canticode.orthograph"
	jevons     = "com.canticode.jevons"
)

func s24Dump(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/dumpsys-audio-s24-idle.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n--- media_session ---\n"
}

func appTail(pkg, uid, ops string) string {
	return ops + "\n--- uid ---\npackage:" + pkg + " uid:" + uid + "\npackage:" + pkg + ".helper uid:99999\n"
}

// A real S24 dump with nothing recording or playing: its log is full of
// Orthograph's dictations, each stopped.
func TestAndroidAudioIdleDeviceHasNoSession(t *testing.T) {
	s, err := parseAndroidAudio(s24Dump(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range []string{orthograph, jevons} {
		if u := s.verdict(pkg, appTail(pkg, "10398", "RECORD_AUDIO: allow; time=+5m ago; duration=+2s")); u.Kind != AudioSilent {
			t.Fatalf("%s on an idle device: %+v", pkg, u)
		}
	}
}

func TestAndroidAudioRecordingAndPlaying(t *testing.T) {
	dump := s24Dump(t)
	// A dictation starts in the Jevons app; a spoken reply plays in Orthograph's.
	dump = strings.Replace(dump, "### Recording Activity\n", "### Recording Activity\n"+
		"12-13 19:00:00:000 rec start riid:9001 uid:10401 session:4001 src:VOICE_RECOGNITION not silenced pack:com.canticode.jevons\n", 1)
	dump = strings.Replace(dump, "  players:\n", "  players:\n"+
		"  AudioPlaybackConfiguration piid:7001 deviceIds:[] type:android.media.MediaPlayer u/pid:10398/555 state:started attr:AudioAttributes: usage=USAGE_MEDIA sessionId:1\n", 1)
	s, err := parseAndroidAudio(dump)
	if err != nil {
		t.Fatal(err)
	}
	if u := s.verdict(jevons, appTail(jevons, "10401", "")); u.Kind != AudioRecording {
		t.Fatalf("jevons: %+v", u)
	}
	if u := s.verdict(orthograph, appTail(orthograph, "10398", "")); u.Kind != AudioPlaying {
		t.Fatalf("orthograph: %+v", u)
	}
	// A player is matched by its uid: another app's started player is
	// not the app's, whatever package it can or cannot be named by.
	if u := s.verdict("com.example.other", appTail("com.example.other", "10500", "")); u.Kind != AudioSilent {
		t.Fatalf("other: %+v", u)
	}
}

// The recording log rolls over; the microphone app-op says what is
// running now, so a dictation whose start has left the log still holds.
func TestAndroidAudioRunningMicrophoneOpIsRecording(t *testing.T) {
	s, err := parseAndroidAudio(s24Dump(t))
	if err != nil {
		t.Fatal(err)
	}
	u := s.verdict(jevons, appTail(jevons, "10401", "Uid mode: RECORD_AUDIO: foreground\nRECORD_AUDIO: allow; time=+3s ago; duration=+3s (running)"))
	if u.Kind != AudioRecording {
		t.Fatalf("got %+v", u)
	}
}

func TestAndroidAudioPlayingMediaSession(t *testing.T) {
	dump := s24Dump(t) + "  Sessions Stack - have 1 sessions:\n    Reply jevons/1 (userId=0)\n      ownerPid=555, ownerUid=10401, userId=0\n      package=com.canticode.jevons\n      active=true\n      state=PlaybackState {state=PLAYING(3), position=0, buffered position=0, speed=1.0}\n"
	s, err := parseAndroidAudio(dump)
	if err != nil {
		t.Fatal(err)
	}
	if u := s.verdict(jevons, appTail(jevons, "10401", "")); u.Kind != AudioPlaying {
		t.Fatalf("got %+v", u)
	}
	if u := s.verdict(orthograph, appTail(orthograph, "10398", "")); u.Kind != AudioSilent {
		t.Fatalf("another app's session counted: %+v", u)
	}
}

func TestAndroidAudioNoAnswerIsAnError(t *testing.T) {
	if _, err := parseAndroidAudio("error: closed\n"); err == nil {
		t.Fatal("a device that did not answer reported no audio")
	}
	s, _ := parseAndroidAudio(s24Dump(t))
	if u := s.verdict(jevons, "error: closed"); u.Kind != AudioUnknown {
		t.Fatalf("a truncated answer is not silence: %+v", u)
	}
}

func TestAndroidBusyFile(t *testing.T) {
	for _, c := range []struct {
		name, out string
		published bool
		kind      string
	}{
		{"no file", "\nrunning=4242\n", false, ""},
		{"idle", "state=idle\npid=4242\nat=1797151241000\nrunning=4242\n", true, AudioSilent},
		{"recording, writer alive", "state=recording\npid=4242\nat=1797151241000\nrunning=4242\n", true, AudioRecording},
		{"playing, writer alive among others", "state=playing\npid=4242\nat=1\nrunning=17 4242\n", true, AudioPlaying},
		{"recording, writer gone", "state=recording\npid=4242\nat=1\nrunning=\n", true, AudioSilent},
		{"recording, app restarted", "state=recording\npid=4242\nat=1\nrunning=5000\n", true, AudioSilent},
		{"recording, no pid", "state=recording\nat=1\nrunning=4242\n", true, AudioUnknown},
		{"garbled", "state=wat\npid=4242\nrunning=4242\n", true, AudioUnknown},
		{"no answer", "error: device offline", true, AudioUnknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			u, published := androidBusyVerdict(jevons, c.out)
			if published != c.published || (published && u.Kind != c.kind) {
				t.Fatalf("got %+v published=%v, want %s published=%v", u, published, c.kind, c.published)
			}
		})
	}
}

func TestAndroidBusyFileUpdating(t *testing.T) {
	wrote := time.UnixMilli(1797151241000)
	defer func(f func() time.Time) { busyNow = f }(busyNow)
	at := func(ago time.Duration) string { return "at=" + strconv.FormatInt(wrote.UnixMilli(), 10) + "\n" }
	for _, c := range []struct {
		name, out string
		age       time.Duration
		kind      string
	}{
		{"updater committed, writer alive", "state=idle\npid=4242\n" + at(0) + "updating=723\nrunning=4242\n", time.Second, AudioUpdating},
		{"install finished: the process is gone", "state=idle\npid=4242\n" + at(0) + "updating=723\nrunning=5000\n", time.Second, AudioSilent},
		{"claim left by a stuck app", "state=idle\npid=4242\n" + at(0) + "updating=723\nrunning=4242\n", 10 * time.Minute, AudioSilent},
		{"future claim, writer alive", "state=idle\npid=4242\n" + at(0) + "updating=723\nrunning=4242\n", -time.Hour, AudioSilent},
		{"claim a little ahead of the host clock", "state=idle\npid=4242\n" + at(0) + "updating=723\nrunning=4242\n", -10 * time.Second, AudioUpdating},
		{"no claim", "state=idle\npid=4242\n" + at(0) + "running=4242\n", time.Second, AudioSilent},
		{"a bad version is no claim", "state=idle\npid=4242\n" + at(0) + "updating=x\nrunning=4242\n", time.Second, AudioSilent},
		{"recording outranks the update", "state=recording\npid=4242\n" + at(0) + "updating=723\nrunning=4242\n", time.Second, AudioRecording},
	} {
		t.Run(c.name, func(t *testing.T) {
			busyNow = func() time.Time { return wrote.Add(c.age) }
			u, published := androidBusyVerdict(jevons, c.out)
			if !published || u.Kind != c.kind {
				t.Fatalf("got %+v published=%v, want %s", u, published, c.kind)
			}
			if c.kind == AudioUpdating && (!u.Busy() || !strings.Contains(u.Detail, "723")) {
				t.Fatalf("an update in flight must hold the install and name the version: %+v", u)
			}
		})
	}
}

func TestIOSAudioProcessEvidence(t *testing.T) {
	const exe = "/var/containers/Bundle/Application/EXPECTED/StockCars.app/StockCars"
	const pkg = "com.fixture.stockcars"
	now := time.Now()
	stale := "state=playing\nat=" + strconv.FormatInt(now.Add(-2*busyStale).UnixMilli(), 10)
	fresh := "state=recording\nat=" + strconv.FormatInt(now.UnixMilli(), 10)
	stopped := []appservice.Process{{Pid: 1, Path: "/sbin/launchd"}}
	running := []appservice.Process{{Pid: 42, Path: "file:///private" + exe}}
	for _, tc := range []struct {
		name, file string
		processes  []appservice.Process
		want       string
	}{
		{"never launched", "", stopped, AudioSilent},
		{"stopped with stale claim", stale, stopped, AudioSilent},
		{"background missing", "", running, AudioUnknown},
		{"background stale", stale, running, AudioUnknown},
		{"background recording", fresh, running, AudioRecording},
		{"positive claim wins", fresh, stopped, AudioRecording},
		{"published idle", "state=idle", running, AudioSilent},
		{"empty list", "", nil, AudioUnknown},
		{"unresolved path", "", []appservice.Process{{Pid: 4}}, AudioUnknown},
		{"ambiguous", "", []appservice.Process{{Pid: 4, Path: exe}, {Pid: 5, Path: exe}}, AudioUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := identityProbe(tc.processes).iosAudioUse(t.Context(), "dut", iosBusyVerdict(pkg, tc.file, nil, now))
			if got.Kind != tc.want || got.Package != pkg || got.Detail == "" {
				t.Fatalf("got %+v, want %s", got, tc.want)
			}
			// A running app that cannot vouch for itself holds the
			// install, and the hold names what ends it.
			if running := tc.name == "background missing" || tc.name == "background stale"; running != strings.Contains(got.Detail, "Owner action: close the app") {
				t.Fatalf("%s: detail %q", tc.name, got.Detail)
			}
		})
	}
	probe := identityProbe(stopped)
	probe.pidProbe.Acquire = func(string) (IOSProcessListConn, func(), error) {
		return nil, nil, errors.New("app not running: transport failure")
	}
	got := probe.iosAudioUse(t.Context(), "dut", iosBusyVerdict(pkg, "", nil, now))
	if got.Kind != AudioUnknown || !strings.Contains(got.Detail, "transport failure") {
		t.Fatalf("probe failure: %+v", got)
	}
}

func TestIOSBusyFile(t *testing.T) {
	now := time.UnixMilli(1797151241000)
	at := func(ago time.Duration) string { return "\nat=" + strconv.FormatInt(now.Add(-ago).UnixMilli(), 10) }
	for _, c := range []struct {
		name, text string
		err        error
		kind       string
	}{
		{"fresh recording", "state=recording" + at(3*time.Second), nil, AudioRecording},
		{"fresh playing", "state=playing" + at(20*time.Second), nil, AudioPlaying},
		{"stale claim needs a process check", "state=recording" + at(10*time.Minute), nil, AudioUnknown},
		{"idle", "state=idle" + at(time.Hour), nil, AudioSilent},
		{"no file needs a process check", "", nil, AudioUnknown},
		{"container unreadable", "", errors.New("InstallationLookupFailed"), AudioUnknown},
		{"not installed", "", errNotInstalled, AudioSilent},
		{"busy with no time", "state=recording", nil, AudioUnknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			if u := iosBusyVerdict(jevons, c.text, c.err, now); u.Kind != c.kind {
				t.Fatalf("got %+v, want %s", u, c.kind)
			}
		})
	}
}

// The class behind a missing allow-list entry: the real adapter, called
// unattended, so every probe it sends goes through the production
// authorisation path (adbProbe's allowedProbe) to a fake adb.
func TestAudioInUseRunsUnattendedThroughTheAllowList(t *testing.T) {
	const serial = "R58T61ER0ZB"
	var mu sync.Mutex
	var sent []string
	restore := SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		mu.Lock()
		sent = append(sent, strings.Join(args, " "))
		mu.Unlock()
		last := args[len(args)-1]
		switch {
		case strings.Contains(last, "/files/"+BusyFile) && strings.Contains(last, orthograph):
			return []byte("state=recording\npid=4242\nat=1\n\nrunning=4242\n"), nil, nil
		case strings.Contains(last, "/files/"+BusyFile):
			return []byte("\nrunning=\n"), nil, nil // Jevons keeps no BusyFile
		case last == androidAudioScript:
			raw, _ := os.ReadFile("testdata/dumpsys-audio-s24-idle.txt")
			return append(raw, "\n--- media_session ---\n"...), nil, nil
		case strings.HasPrefix(last, "cmd appops get "+jevons):
			return []byte(appTail(jevons, "10401", "RECORD_AUDIO: allow; time=+1m ago; duration=+2s")), nil, nil
		}
		return nil, []byte("unexpected"), errors.New("unexpected probe: " + last)
	})
	defer restore()
	ctx := WithUnattended(context.Background())
	uses, err := NewAndroidAdapter().AudioInUse(ctx, serial, []string{orthograph, jevons})
	if err != nil {
		t.Fatalf("the unattended probe was refused: %v (sent %v)", err, sent)
	}
	if len(uses) != 2 || uses[0].Kind != AudioRecording || uses[0].Source != AudioFromApp || uses[1].Kind != AudioSilent || uses[1].Source != AudioFromSystem {
		t.Fatalf("got %+v", uses)
	}
	if len(sent) != 4 {
		t.Fatalf("sent %v", sent)
	}
	// A package name that could carry shell is never sent.
	if _, err := NewAndroidAdapter().AudioInUse(ctx, serial, []string{"x;reboot"}); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 4 {
		t.Fatalf("a bad package name reached adb: %v", sent[4:])
	}
}

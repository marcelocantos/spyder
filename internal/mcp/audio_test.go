// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/standing"
)

// An owner app recording or playing holds an install, and so does
// anything spyder cannot tell: unknown means wait, never install
// (🎯T315). Even a locked iOS device can be playing audio.
func TestAudioBlockerUnknownMeansWait(t *testing.T) {
	lab := deviceTarget{Alias: "Lab", Platform: "android", ID: "LABSERIAL"}
	pad := deviceTarget{Alias: "Pad", Platform: "ios", ID: "00008103-001122334455667A"}
	for _, c := range []struct {
		name   string
		target deviceTarget
		kind   string
		err    error
		act    device.Activity
		wait   bool
	}{
		{"silent", lab, device.AudioSilent, nil, awake, false},
		{"recording", lab, device.AudioRecording, nil, asleep, true},
		{"playing", lab, device.AudioPlaying, nil, asleep, true},
		{"android cannot tell", lab, device.AudioUnknown, nil, asleep, true},
		{"the probe failed", lab, "", errors.New("adb: device offline"), asleep, true},
		{"ios cannot tell, locked", pad, device.AudioUnknown, nil, asleep, true},
		{"ios cannot tell, unlocked", pad, device.AudioUnknown, nil, awake, true},
		{"ios recording, locked", pad, device.AudioRecording, nil, asleep, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, ad := newInUseHandler(t)
			h.ios = ad
			ad.set(c.act, nil)
			ad.sound(appName, c.kind)
			ad.audioErr = c.err
			why := h.audioBlocker(context.Background(), c.target, []string{appName})
			if (why != "") != c.wait {
				t.Fatalf("blocker = %q, want wait=%v", why, c.wait)
			}
		})
	}
}

func TestIOSInstallOnlyChecksEveryOwnerApp(t *testing.T) {
	const other = "com.example.other"
	d := standing.DeviceRef{Alias: "Pad", Platform: "ios", ID: "00008103-001122334455667A"}
	h, ad := newInUseHandler(t)
	calls := &touched{}
	recordCalls(ad, calls)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	app := writeApp(t, t.TempDir(), "new", appName, time.Now().Add(-time.Hour))
	args := h.StandingArgs()
	args.Path = filepath.Join(t.TempDir(), "orders.json")
	m, err := standing.Open(&args)
	if err != nil {
		t.Fatal(err)
	}
	h.SetStanding(m)
	if _, err := m.Add(standing.Request{BundleID: other, Devices: []standing.DeviceRef{d}, When: standing.WhenUsable,
		Source: standing.Source{Glob: app}, T3Thread: "fixture"}); err != nil {
		t.Fatal(err)
	}
	a := pending.Action{ID: "pa-fixture", Device: d.Alias, Platform: d.Platform, DeviceID: d.ID,
		When: pending.WhenUsable, Script: pendingShorthand, Params: map[string]string{"install": app}}
	ad.set(awake, nil)
	for _, tc := range []struct{ target, sibling, reason string }{
		{device.AudioSilent, device.AudioRecording, other},
		{device.AudioSilent, device.AudioPlaying, other},
		{device.AudioSilent, device.AudioUnknown, other},
		{device.AudioUnknown, device.AudioSilent, appName},
		{device.AudioPlaying, device.AudioSilent, appName},
	} {
		ad.sound(appName, tc.target)
		ad.sound(other, tc.sibling)
		if why := args.Sounding(t.Context(), d, appName); !strings.Contains(why, tc.reason) {
			t.Fatalf("standing: %+v: %q", tc, why)
		}
		_, err := h.RunPendingAction(t.Context(), a)
		var wait *pending.NotYet
		if !errors.As(err, &wait) || !strings.Contains(wait.Reason, tc.reason) || installs(calls) != 0 {
			t.Fatalf("pending: %+v: %v %v", tc, err, calls.all())
		}
	}
	ad.sound(appName, device.AudioSilent)
	ad.set(asleep, nil)
	_, err = h.RunPendingAction(t.Context(), a)
	var wait *pending.NotYet
	if !errors.As(err, &wait) || !strings.Contains(wait.Reason, "locked") || installs(calls) != 0 {
		t.Fatalf("device locked during wait: %v %v", err, calls.all())
	}
	ad.set(awake, nil)
	if why := args.Sounding(t.Context(), d, appName); why != "" {
		t.Fatal(why)
	}
	if _, err := h.RunPendingAction(t.Context(), a); err != nil || installs(calls) != 1 || len(calls.all()) != 1 {
		t.Fatalf("install only: %v %v", err, calls.all())
	}
}

// An adapter that cannot say anything about audio holds the install:
// the class behind iOS installing blind.
func TestAnAdapterWithNoAudioSignalHoldsTheInstall(t *testing.T) {
	h, _ := newInUseHandler(t)
	h.android = &stubAdapter{}
	why := h.audioBlocker(context.Background(), deviceTarget{Alias: "Lab", Platform: "android", ID: "LABSERIAL"}, []string{appName})
	if !strings.Contains(why, "cannot tell") {
		t.Fatalf("blocker = %q", why)
	}
}

// The audio check comes after the screen check, and only when the screen
// says the install may go ahead: nothing slow between it and the change.
func TestInstallBlockerAsksAudioLast(t *testing.T) {
	h, ad := newInUseHandler(t)
	order := &touched{}
	probe := &orderedAdapter{activityAdapter: ad, order: order}
	h.android = probe
	ad.set(asleep, nil)
	if why, err := h.installBlocker(context.Background(), deviceTarget{Alias: "Lab", Platform: "android", ID: "LABSERIAL"}, []string{appName}); why != "" || err != nil {
		t.Fatal(why, err)
	}
	if got := order.all(); len(got) != 2 || got[0] != "activity" || got[1] != "audio" {
		t.Fatalf("asked %v", got)
	}
	order.calls = nil
	ad.set(withForeground(awake, appName), nil)
	if why, _ := h.installBlocker(context.Background(), deviceTarget{Alias: "Lab", Platform: "android", ID: "LABSERIAL"}, []string{appName}); why == "" {
		t.Fatal("installed over the app in front")
	}
	if got := order.all(); len(got) != 1 || got[0] != "activity" {
		t.Fatalf("asked %v", got)
	}
}

type orderedAdapter struct {
	*activityAdapter
	order *touched
}

func (a *orderedAdapter) Activity(ctx context.Context, id string) (device.Activity, error) {
	a.order.add("activity")
	return a.activityAdapter.Activity(ctx, id)
}

func (a *orderedAdapter) AudioInUse(ctx context.Context, id string, p []string) ([]device.AudioUse, error) {
	a.order.add("audio")
	return a.activityAdapter.AudioInUse(ctx, id, p)
}

// The real Android adapter, run unattended by a standing order against a
// scripted adb: every probe and every change goes through the production
// allow-lists (adbProbe, mutatingAdb), so a probe missing from them fails
// here, not on the owner's phone. While the app's BusyFile says it is
// recording, the order defers; once it says idle, the build is staged and
// installed.
func TestStandingOrderThroughTheRealAndroidAdapter(t *testing.T) {
	const serial = "R58T61ER0ZB"
	var mu sync.Mutex
	state := "recording"
	var sent []string
	restore := device.SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		mu.Lock()
		defer mu.Unlock()
		line := strings.Join(args, " ")
		sent = append(sent, line)
		last := args[len(args)-1]
		switch {
		case strings.Contains(last, "/files/"+device.BusyFile):
			return []byte("state=" + state + "\npid=4242\nat=1\n\nrunning=4242\n"), nil, nil
		case strings.Contains(line, "dumpsys package"):
			return []byte("tz=+0000\npm=ok\nprobe=done\n"), nil, nil // not installed
		case strings.Contains(line, "dumpsys user"):
			return []byte("Effective restrictions: none\n"), nil, nil
		case strings.Contains(line, "settings get global package_verifier_user_consent"):
			return []byte("-1\n"), nil, nil
		case strings.Contains(line, "settings get global"):
			return []byte("0\n"), nil, nil
		case len(args) > 2 && args[2] == "push":
			return []byte("1 file pushed\n"), nil, nil
		case strings.HasPrefix(last, "pm install -r /data/local/tmp/spyder-"):
			return []byte("Success\n"), nil, nil
		}
		return nil, []byte("unexpected"), errors.New("unexpected adb: " + line)
	})
	defer restore()

	h, _ := newInUseHandler(t)
	h.android = device.NewAndroidAdapter()
	writeInventory(t, `[{"alias": "Lab", "platform": "android", "android_serial": "`+serial+`"}]`)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	if err := h.SetBuildLedger(filepath.Join(t.TempDir(), "ledger.json")); err != nil {
		t.Fatal(err)
	}
	old := t3ThreadSend
	t3ThreadSend = func(string, string) error { return nil }
	defer func() { t3ThreadSend = old }()
	apk := writeAPKOf(t, t.TempDir(), "app-1.apk", appName, "7", time.Now().Add(-time.Hour))

	args := h.StandingArgs()
	args.Path = filepath.Join(t.TempDir(), "orders.json")
	args.Interval = 20 * time.Millisecond
	args.Wait = func(context.Context, string, string) error { return nil }
	args.Ready = func(context.Context, string, string) (bool, string, error) { return true, "", nil }
	m, err := standing.Open(&args)
	if err != nil {
		t.Fatal(err)
	}
	h.SetStanding(m)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	if _, err := m.Add(standing.Request{BundleID: appName, When: standing.WhenUsable, T3Thread: "thread-1",
		Devices: []standing.DeviceRef{{Alias: "Lab", Platform: "android", ID: serial}}, Source: standing.Source{Glob: apk}}); err != nil {
		t.Fatal(err)
	}
	status := func() standing.Status { return m.List()[0].Status["Lab"] }
	waitFor(t, "the deferral", func() bool { return status().State == standing.StateDeferred })
	if d := status().Detail; !strings.Contains(d, device.BusyFile+" says recording") {
		t.Fatalf("deferred for another reason: %s", d)
	}
	mu.Lock()
	for _, c := range sent {
		if strings.Contains(c, " push ") || strings.Contains(c, "pm install") {
			mu.Unlock()
			t.Fatalf("the build went to the device while the app was recording: %v", sent)
		}
	}
	state = "idle"
	mu.Unlock()
	waitFor(t, "the install", func() bool { return status().State == standing.StateInstalled })
	mu.Lock()
	defer mu.Unlock()
	// The last thing asked before the install is the app's BusyFile.
	var i int
	for i = len(sent) - 1; i >= 0 && !strings.Contains(sent[i], "pm install"); i-- {
	}
	if i < 1 || !strings.Contains(sent[i-1], device.BusyFile) {
		t.Fatalf("the install did not follow the audio check: %v", sent)
	}
}

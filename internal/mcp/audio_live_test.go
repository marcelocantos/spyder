// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/standing"
)

// A standing order on a real lab phone, through the real adapter and
// real adb: while the owner's app is recording, the install is deferred
// and says why; a deferral that goes on is reported (the stuck-session
// notification, with a short StarveAfter); once the recording ends, the
// build goes on. 🎯T315.
//
// The phone must hold the app already installed and recording, keeping
// BusyFile, for a bounded time (a lab bundle with host.record_audio and
// max_seconds), and be reserved on the production daemon by the owner
// named:
//
//	SPYDER_LIVE_T315_AUDIO_SERIAL   the phone's serial
//	SPYDER_LIVE_T315_AUDIO_OWNER    the reservation's owner on :3030
//	SPYDER_LIVE_T315_AUDIO_APK      the app's APK (installed again)
func TestNoInstallWhileTheAppIsRecording_Live(t *testing.T) {
	serial, owner, apk := os.Getenv("SPYDER_LIVE_T315_AUDIO_SERIAL"), os.Getenv("SPYDER_LIVE_T315_AUDIO_OWNER"), os.Getenv("SPYDER_LIVE_T315_AUDIO_APK")
	if serial == "" || owner == "" || apk == "" {
		t.Skip("set SPYDER_LIVE_T315_AUDIO_SERIAL, _OWNER and _APK")
	}
	// The phone is ours on the production daemon, and is a lab phone.
	out, err := exec.Command("spyder", "reservations", "--json").Output()
	if err != nil {
		t.Fatal(err)
	}
	var held []struct{ Device, Owner string }
	_ = json.Unmarshal(out, &held)
	alias := ""
	for _, r := range held {
		if r.Owner == owner {
			alias = r.Device
		}
	}
	res, err := exec.Command("spyder", "resolve", alias, "--json").Output()
	var phone inventory.Entry
	if alias == "" || err != nil || json.Unmarshal(res, &phone) != nil || phone.Alias != alias || phone.Platform != "android" || phone.AndroidSerial != serial || phone.Personal() {
		t.Fatalf("%s does not hold a lab phone with serial %s on :3030 (%s)", owner, serial, res)
	}

	prev := apkIdentity
	apkIdentity = device.ReadAPKIdentity // this package's other tests read stand-in APKs
	defer func() { apkIdentity = prev }()
	id, err := apkIdentity(apk)
	if err != nil {
		t.Fatal(err)
	}
	// The order's build: the same app, built after the phone installed it.
	build := filepath.Join(t.TempDir(), "app-live.apk")
	b, err := os.ReadFile(apk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(build, b, 0o644); err != nil {
		t.Fatal(err)
	}
	built := time.Now().Add(-time.Minute)
	_ = os.Chtimes(build, built, built)

	h, _ := newInUseHandler(t)
	h.android = device.NewAndroidAdapter()
	writeInventory(t, `[{"alias": "Lab", "platform": "android", "android_serial": "`+serial+`"}]`)
	h.SetSnapshotDir(filepath.Join(t.TempDir(), "snap"))
	if err := h.SetBuildLedger(filepath.Join(t.TempDir(), "ledger.json")); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var sent []string
	old := t3ThreadSend
	t3ThreadSend = func(_, msg string) error { mu.Lock(); sent = append(sent, msg); mu.Unlock(); return nil }
	defer func() { t3ThreadSend = old }()
	messages := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), sent...) }

	args := h.StandingArgs()
	args.Path = filepath.Join(t.TempDir(), "orders.json")
	args.Interval = 2 * time.Second
	args.StarveAfter = 15 * time.Second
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

	pid := func() string {
		out, _ := exec.Command("adb", "-s", serial, "shell", "pidof", id.Package).Output()
		return strings.TrimSpace(string(out))
	}
	before := pid()
	if _, err := m.Add(standing.Request{BundleID: id.Package, When: standing.WhenUsable, T3Thread: "lab-thread",
		Devices: []standing.DeviceRef{{Alias: "Lab", Platform: "android", ID: serial}}, Source: standing.Source{Glob: build}}); err != nil {
		t.Fatal(err)
	}
	status := func() standing.Status { return m.List()[0].Status["Lab"] }
	wait := func(what string, limit time.Duration, ok func(standing.Status) bool) standing.Status {
		t.Helper()
		end := time.Now().Add(limit)
		for {
			st := status()
			if ok(st) {
				return st
			}
			if time.Now().After(end) {
				t.Fatalf("timed out waiting for %s: %+v", what, st)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	st := wait("the deferral", time.Minute, func(st standing.Status) bool { return st.State == standing.StateDeferred })
	t.Logf("%s deferred: %s", time.Now().Format("15:04:05"), st.Detail)
	if !strings.Contains(st.Detail, device.BusyFile+" says recording") {
		t.Fatalf("deferred for another reason: %s", st.Detail)
	}
	if p := pid(); p == "" || p != before {
		t.Fatalf("the app was replaced while it was recording: pid %q, was %q", p, before)
	}
	// The deferral goes on past StarveAfter: it is reported once, and
	// nothing is installed.
	end := time.Now().Add(time.Minute)
	for !slicesContainsSub(messages(), "has held") {
		if time.Now().After(end) {
			t.Fatalf("no report of the long deferral: %v (status %+v)", messages(), status())
		}
		time.Sleep(time.Second)
	}
	t.Logf("%s reported: %s", time.Now().Format("15:04:05"), messages()[0])
	if status().State != standing.StateDeferred || pid() != before {
		t.Fatalf("the report changed what happens: %+v", status())
	}
	// The recording ends by itself (max_seconds); the build goes on.
	st = wait("the install", 3*time.Minute, func(st standing.Status) bool {
		return st.State == standing.StateInstalled || st.State == standing.StateFailed
	})
	t.Logf("%s %s: %s %s", time.Now().Format("15:04:05"), st.State, st.Detail, st.Error)
	if st.State != standing.StateInstalled {
		t.Fatalf("install failed: %+v", st)
	}
	if n := len(messages()); n != 2 || !strings.Contains(messages()[1], "updated") {
		t.Fatalf("messages: %v", messages())
	}
}

func slicesContainsSub(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

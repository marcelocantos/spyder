// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/pending"
	"github.com/marcelocantos/spyder/internal/standing"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

func writeApp(t *testing.T, dir, name, bundle string, built time.Time) string {
	t.Helper()
	app := filepath.Join(dir, name, "App.app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>` + bundle + `</string></dict></plist>`
	f := filepath.Join(app, "Info.plist")
	if err := os.WriteFile(f, []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{f, app} {
		if err := os.Chtimes(p, built, built); err != nil {
			t.Fatal(err)
		}
	}
	return app
}

func TestResolveStandingBuildPicksNewestOfTheAppOnThePlatform(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeApp(t, root, "old", "com.example.app", now.Add(-2*time.Hour))
	want := writeApp(t, root, "new", "com.example.app", now.Add(-time.Hour))
	writeApp(t, root, "other", "com.example.other", now) // newest, but another app
	o := standing.Order{
		BundleID: "com.example.app", Source: standing.Source{Glob: filepath.Join(root, "*", "App.app")},
		Devices: []standing.DeviceRef{{Alias: "Pippa", Platform: "ios", ID: "P"}},
	}
	b, err := (&Handler{}).resolveStandingBuild(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if b.Path != want || b.BundleID != "com.example.app" || b.Fingerprint == "" {
		t.Fatalf("build = %+v, want %s", b, want)
	}
	// An order for an Android device ignores .app bundles.
	o.Devices[0].Platform = "android"
	if _, err := (&Handler{}).resolveStandingBuild(context.Background(), o); err == nil {
		t.Fatal("an Android order resolved an iOS build")
	}
}

func TestBuildLedgerPersistsAndTellsBuildsApart(t *testing.T) {
	root := t.TempDir()
	app := writeApp(t, root, "a", "com.example.app", time.Now().Add(-time.Hour))
	path := filepath.Join(root, "ledger.json")
	l := openBuildLedger(path)
	l.note("DEV", "com.example.app", app)

	got, ok := openBuildLedger(path).last("DEV", "com.example.app")
	if !ok || got.Path != app || got.BuiltAt.IsZero() {
		t.Fatalf("reloaded ledger = %+v ok=%v", got, ok)
	}
	if _, ok := openBuildLedger(path).last("OTHER", "com.example.app"); ok {
		t.Fatal("ledger leaked across devices")
	}
	// A rebuild changes the fingerprint.
	now := time.Now()
	f := filepath.Join(app, "Info.plist")
	if err := os.Chtimes(f, now, now); err != nil {
		t.Fatal(err)
	}
	fp, _ := artifactFingerprint(app)
	if fp == got.Fingerprint {
		t.Fatal("a rebuilt app kept its fingerprint")
	}
	var nilLedger *buildLedger
	nilLedger.note("DEV", "x", app) // must not panic
}

func TestStandingDefersToAPendingInstall(t *testing.T) {
	root := t.TempDir()
	app := writeApp(t, root, "a", "com.example.app", time.Now())
	m, err := pending.Open(&pending.Args{Path: filepath.Join(root, "p.json")})
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{pending: m}
	act, err := m.Add(pending.Request{Device: "Pippa", DeviceID: "P", Platform: "ios", T3Thread: "t", Params: map[string]string{"install": app, "launch": "com.example.app"}})
	if err != nil {
		t.Fatal(err)
	}
	pippa := standing.DeviceRef{Alias: "Pippa", Platform: "ios", ID: "P"}
	if why := h.standingBusy(pippa, "com.example.app"); !strings.Contains(why, act.ID) {
		t.Fatalf("busy = %q", why)
	}
	if why := h.standingBusy(standing.DeviceRef{Alias: "Jevons", Platform: "ios", ID: "J"}, "com.example.app"); why != "" {
		t.Fatalf("another device is busy: %q", why)
	}
	if why := h.standingBusy(pippa, "com.example.unrelated"); why != "" {
		t.Fatalf("another app is busy: %q", why)
	}
	if _, err := m.Cancel(act.ID); err != nil {
		t.Fatal(err)
	}
	if why := h.standingBusy(pippa, "com.example.app"); why != "" {
		t.Fatalf("a cancelled action still holds the device: %q", why)
	}
}

func TestWarnAppBroadcastsThenWaits(t *testing.T) {
	var sentAt time.Time
	restore := device.SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		sentAt = time.Now()
		return []byte("Broadcast completed: result=0\n"), nil, nil
	})
	defer restore()
	a := pending.Action{
		ID: "order-so-x", Device: "Fold", DeviceID: "SERIAL", Platform: "android",
		Params: map[string]string{
			"launch": "com.example.app", "install": "/nonexistent.apk",
			warnActionParam: "com.example.app.ACTION_UPDATE_IMMINENT", warnSecondsParam: "0.2",
		},
	}
	start := time.Now()
	out := (&Handler{}).warnApp(context.Background(), a)
	if sentAt.IsZero() || sentAt.Sub(start) > 100*time.Millisecond {
		t.Fatalf("broadcast sent at +%v, want at once", sentAt.Sub(start))
	}
	if waited := time.Since(sentAt); waited < 200*time.Millisecond {
		t.Fatalf("returned %v after the broadcast, want the 0.2 s wait", waited)
	}
	if !strings.Contains(out, "warned com.example.app with com.example.app.ACTION_UPDATE_IMMINENT") {
		t.Fatalf("out = %q", out)
	}
}

func TestWarnAppSkipsWhatItCannotDo(t *testing.T) {
	h := &Handler{}
	params := map[string]string{"launch": "com.example.app", warnActionParam: "com.example.app.ACTION_UPDATE_IMMINENT"}
	if out := h.warnApp(context.Background(), pending.Action{Platform: "ios", Params: params}); !strings.Contains(out, "not sent") || !strings.Contains(out, "ios") {
		t.Fatalf("iOS out = %q", out)
	}
	if out := h.warnApp(context.Background(), pending.Action{Platform: "android", Params: map[string]string{"launch": "com.example.app"}}); out != "" {
		t.Fatalf("no warn configured, out = %q", out)
	}
	restore := device.SetAndroidAdbForTest(func(context.Context, ...string) ([]byte, []byte, error) { return []byte("NOT_RUNNING\n"), nil, nil })
	defer restore()
	start := time.Now()
	if out := h.warnApp(context.Background(), pending.Action{Platform: "android", DeviceID: "S", Params: params}); !strings.Contains(out, "not running") || time.Since(start) > time.Second {
		t.Fatalf("a stopped app: out = %q after %v", out, time.Since(start))
	}
}

// An alias that is edited to point at other hardware after an order was
// made must never send the order's install there.
func TestActionRefusesADeviceWhoseAliasNowMeansAnotherDevice(t *testing.T) {
	h, _ := newInUseHandler(t)
	called := 0
	verbs := map[string]toolFunc{"install_app": func(map[string]any) (*mcpgo.CallToolResult, error) { called++; return toolText("ok") }}
	run := func(deviceID string) *mcpgo.CallToolResult {
		a := pending.Action{ID: "order-so-x", Device: "Fold", DeviceID: deviceID, Platform: "android"}
		res, err := h.scopeVerbs(verbs, a, "pending:order-so-x")["install_app"](map[string]any{"path": "/x.apk"})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run("FOLDSERIAL"); res.IsError || called != 1 {
		t.Fatalf("the named hardware was refused: %+v called=%d", res, called)
	}
	// The ASUS's serial: the alias "Fold" has been re-pointed since the order was made.
	res := run("T1AIOC662722687")
	if !res.IsError || called != 1 || !strings.Contains(contentText(res.Content), "different device") {
		t.Fatalf("install went to the wrong device: %+v called=%d", res, called)
	}
}

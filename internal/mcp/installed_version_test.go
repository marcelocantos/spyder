// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/standing"
)

func TestInstalledVersionReadsTheDevice(t *testing.T) {
	h, _, _ := newHandlerWithRuns(t, &versionAdapter{}, nil)
	h.ledger = openBuildLedger("")
	if err := h.ledger.record("R5CR112X76K", "com.example.scr", installedBuild{Path: "stale.apk"}, false); err != nil {
		t.Fatal(err)
	}
	defer device.SetAndroidAdbForTest(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if !device.Unattended(ctx) || !device.WirelessAllowed(ctx) || args[1] != "R5CR112X76K" {
			t.Fatalf("wrong probe: %v", args)
		}
		if strings.Contains(args[3], "com.example.offline") {
			return nil, nil, errors.New("offline")
		}
		return []byte("pm=ok\nprobe=done\n"), nil, nil
	})()
	for _, tc := range []struct {
		dev, pkg, code string
		offline        bool
	}{
		{"iPad", "com.example.scr", "241", false}, {"iPad", "com.example.absent", "", false},
		{"Raspberry", "com.example.scr", "", false}, {"Raspberry", "com.example.offline", "", true},
	} {
		res := dispatchJSON(t, h, "installed_version", map[string]any{"device": tc.dev, "bundle_id": tc.pkg})
		raw := resultText(t, &res)
		if tc.offline {
			if !res.IsError || !strings.Contains(raw, "offline") {
				t.Fatalf("probe failure: %s", raw)
			}
			continue
		}
		var r struct {
			standing.Installed
			Recorded ledgerEntry
		}
		if res.IsError || json.Unmarshal([]byte(raw), &r) != nil || r.Present != (tc.code != "") || r.VersionCode != tc.code || (tc.dev == "Raspberry" && r.Recorded.Path != "stale.apk") {
			t.Fatal(raw)
		}
	}
}

func TestStandingVerifiesAPKBeforeRecording(t *testing.T) {
	h := newTestHandler(t)
	path := filepath.Join(t.TempDir(), "ledger.json")
	h.ledger = openBuildLedger(path)
	apk := writeAPK(t, t.TempDir(), "latest.apk", time.Now().Add(-time.Hour))
	src, err := identifyBuild(apk, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(apk)
	if err != nil {
		t.Fatal(err)
	}
	d := standing.DeviceRef{Platform: "android", ID: "R5CR112X76K"}
	b := standing.Build{Path: apk, BundleID: appName, Fingerprint: src.Fingerprint, BuiltAt: src.BuiltAt, VersionCode: "7"}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	answer := ""
	defer device.SetAndroidAdbForTest(func(_ context.Context, args ...string) ([]byte, []byte, error) {
		return []byte("pm=ok\npackage:" + appName + "\nPackage [" + appName + "]\nversionCode=7\nversionName=seven\nprobe=done\napk=" + answer + "  -\n"), nil, nil
	})()
	st := standing.Installed{Present: true, VersionCode: "7"}
	// Each reading is a fresh question: the memo answers a repeat.
	for _, answer = range []string{"", strings.Repeat("0", 64), "invalid"} {
		h.apkMemo = apkMemo{}
		commit, why, err := h.matchStanding(t.Context(), d, b, &st)
		if commit != nil || err != nil || why == "" {
			t.Fatalf("unexpected result for %q: %v %q", answer, err, why)
		}
	}
	answer = digest
	h.apkMemo = apkMemo{}
	obb := b
	obb.Fingerprint += obbMark + "main"
	if commit, why, err := h.matchStanding(t.Context(), d, obb, &st); err != nil || commit != nil || why == "" {
		t.Fatal("APK alone confirmed OBB")
	}
	commit, _, err := h.matchStanding(t.Context(), d, b, &st)
	if err != nil || commit == nil {
		t.Fatal("no proof", err)
	}
	if err := h.ledger.record(d.ID, appName, installedBuild{Path: "racing.apk"}, false); err != nil {
		t.Fatal(err)
	}
	if commit() == nil {
		t.Fatal("overwrote concurrent install")
	}
	commit, _, err = h.matchStanding(t.Context(), d, b, &st)
	if err != nil || commit == nil {
		t.Fatal("no new proof", err)
	}
	if err := commit(); err != nil {
		t.Fatal(err)
	}
	got, ok := openBuildLedger(path).last(d.ID, appName)
	if !ok || got.VerifiedSHA256 != digest || got.Fingerprint != src.Fingerprint || !got.InstalledAt.IsZero() {
		t.Fatalf("ledger: %+v", got)
	}
}

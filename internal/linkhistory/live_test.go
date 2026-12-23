// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package linkhistory

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/telemetry"
	"github.com/marcelocantos/spyder/internal/usbspeed"
)

// TestAndroidLinks_Live reads the real adb census and IOUSB snapshot and
// expects the named device to have a link. It needs a USB-attached
// Android device enrolled in the inventory.
func TestAndroidLinks_Live(t *testing.T) {
	serial := os.Getenv("SPYDER_LIVE_ANDROID_SERIAL")
	if serial == "" {
		t.Skip("SPYDER_LIVE_ANDROID_SERIAL not set")
	}
	ctx := context.Background()
	rows, err := adbserver.Census(ctx, "adb")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := usbspeed.ReadCensus()
	if err != nil {
		t.Fatal(err)
	}
	inv := inventory.New()
	links := AndroidLinks(rows, func(tr adbserver.Transport) string { return tr.Serial(ctx, inv) }, usbspeed.ParseCensusDetail(raw))
	l, ok := links[serial]
	if !ok {
		t.Fatalf("%s not in links: %+v", serial, links)
	}
	t.Logf("%s: %+v", serial, l)
	if l.Transport == "" || l.Auth == "" {
		t.Errorf("incomplete link %+v", l)
	}
}

// TestWatch_Live runs the real observers for a few seconds against the
// real adb server and usbmuxd, into a private database. Every attached
// device appears as a first-look "connected" event; the named Android
// device must be among them. It only listens: no device is touched.
func TestWatch_Live(t *testing.T) {
	serial := os.Getenv("SPYDER_LIVE_ANDROID_SERIAL")
	if serial == "" {
		t.Skip("SPYDER_LIVE_ANDROID_SERIAL not set")
	}
	db, err := telemetry.Open(filepath.Join(t.TempDir(), "telemetry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inv := inventory.New()
	rec, err := New(Args{DB: db, Names: inv.DisplayName})
	if err != nil {
		t.Fatal(err)
	}
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	adb, err := exec.LookPath("adb")
	if err != nil {
		t.Skip("adb not on PATH")
	}
	go adbserver.New(adbserver.Args{Adb: adb, OnFrame: func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}}).Run(ctx)
	go WatchIOS(ctx, IOSArgs{Recorder: rec})
	WatchAndroid(ctx, AndroidArgs{Recorder: rec, Inventory: inv, Trigger: wake})

	evs, err := db.Events(telemetry.EventQuery{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range evs {
		t.Logf("%s %-12s %-10s %s -> %s speed=%q port=%q source=%s", e.TS.Format("15:04:05"), e.Alias, e.Kind, e.Before.Transport, e.After.Transport, e.After.USBSpeed, e.After.USBPort, e.Source)
		if e.DeviceID == serial && e.Kind == telemetry.KindConnected {
			found = true
		}
	}
	if !found {
		t.Errorf("no connected event for %s among %d events", serial, len(evs))
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package linkhistory

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/telemetry"
	"github.com/marcelocantos/spyder/internal/usbspeed"
)

const s24 = "RFCX20VKMAR"

var base = time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)

func newRecorder(t *testing.T) (*Recorder, *telemetry.DB) {
	t.Helper()
	db, err := telemetry.Open(filepath.Join(t.TempDir(), "telemetry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rec, err := New(Args{DB: db, Names: func(id string) string {
		if id == s24 {
			return "S24"
		}
		return ""
	}})
	if err != nil {
		t.Fatal(err)
	}
	return rec, db
}

func usb(speed, port string) telemetry.Link {
	return telemetry.Link{Transport: telemetry.TransportUSB, Auth: "device", USBSpeed: speed, USBPort: port}
}

func kinds(t *testing.T, db *telemetry.DB) []string {
	t.Helper()
	evs, err := db.Events(telemetry.EventQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		out = append(out, e.Kind)
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRecorderRecordsTheS24Flap(t *testing.T) {
	rec, db := newRecorder(t)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
	wireless := telemetry.Link{Transport: telemetry.TransportWireless, Auth: "device"}
	both := usb("5 Gb/s", "14:2.1")
	both.Transport = telemetry.TransportBoth

	rec.Observe(SourceADB, "android", at(0), map[string]telemetry.Link{s24: usb("5 Gb/s", "14:2.1")})  // first look
	rec.Observe(SourceADB, "android", at(10), map[string]telemetry.Link{s24: wireless})                // cable dropped
	rec.Observe(SourceADB, "android", at(20), map[string]telemetry.Link{s24: both})                    // cable back, Wi-Fi still up
	rec.Observe(SourceADB, "android", at(21), map[string]telemetry.Link{s24: both})                    // same: nothing
	rec.Observe(SourceADB, "android", at(40), map[string]telemetry.Link{s24: wireless})                // dropped again
	rec.Observe(SourceADB, "android", at(50), map[string]telemetry.Link{s24: usb("5 Gb/s", "14:2.1")}) // wireless gone, cable back
	rec.Observe(SourceADB, "android", at(70), map[string]telemetry.Link{s24: wireless})                // dropped a third time
	rec.Observe(SourceADB, "android", at(90), map[string]telemetry.Link{})                             // all gone

	want := []string{"connected", "transport_changed", "transport_changed", "transport_changed", "transport_changed", "transport_changed", "disconnected"}
	if got := kinds(t, db); !equal(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	evs, _ := db.Events(telemetry.EventQuery{})
	if evs[0].Source != SourceStartup || evs[0].Alias != "S24" || evs[0].Detail == "" {
		t.Errorf("first look = %+v", evs[0])
	}
	if evs[1].Source != SourceADB || evs[1].Before.Transport != "usb" || evs[1].After.Transport != "wireless" || evs[1].Before.USBPort != "14:2.1" || evs[1].After.USBPort != "" {
		t.Errorf("drop = %+v", evs[1])
	}
	f := telemetry.Flaps(evs)[0]
	if f.USBDrops != 3 || !f.Flaky {
		t.Errorf("flaps = %+v", f)
	}
	if _, ok := rec.Link(s24); ok {
		t.Error("a vanished device still has a link")
	}
}

func TestRecorderSeesAuthPortAndSpeedChanges(t *testing.T) {
	rec, db := newRecorder(t)
	obs := func(s int, l telemetry.Link) {
		rec.Observe(SourceADB, "android", base.Add(time.Duration(s)*time.Second), map[string]telemetry.Link{s24: l})
	}
	obs(0, usb("5 Gb/s", "14:2.1"))
	unauth := usb("5 Gb/s", "14:2.1")
	unauth.Auth = "unauthorized"
	obs(1, unauth)                    // auth_changed
	obs(2, usb("5 Gb/s", "14:2.1"))   // auth_changed back
	obs(3, usb("480 Mb/s", "14:2.1")) // speed_changed
	obs(4, usb("480 Mb/s", "14:3"))   // port_changed (hub move)
	want := []string{"connected", "auth_changed", "auth_changed", "speed_changed", "port_changed"}
	if got := kinds(t, db); !equal(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
}

func TestRecorderTreatsAMissingReadingAsUnknownNotAChange(t *testing.T) {
	rec, db := newRecorder(t)
	obs := func(s int, l telemetry.Link) {
		rec.Observe(SourceADB, "android", base.Add(time.Duration(s)*time.Second), map[string]telemetry.Link{s24: l})
	}
	obs(0, usb("5 Gb/s", "14:2.1"))
	obs(1, usb("", "")) // ioreg failed this time
	if got := kinds(t, db); !equal(got, []string{"connected"}) {
		t.Fatalf("kinds = %v", got)
	}
	if l, _ := rec.Link(s24); l.USBSpeed != "5 Gb/s" || l.USBPort != "14:2.1" {
		t.Errorf("carried link = %+v", l)
	}
}

func TestRecorderSurvivesRestartWithoutInventingConnects(t *testing.T) {
	rec, db := newRecorder(t)
	rec.Observe(SourceADB, "android", base, map[string]telemetry.Link{s24: usb("5 Gb/s", "14:2.1")})

	again, err := New(Args{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	// Same state on the first look after a restart: no event.
	again.Observe(SourceADB, "android", base.Add(time.Hour), map[string]telemetry.Link{s24: usb("5 Gb/s", "14:2.1")})
	if got := kinds(t, db); !equal(got, []string{"connected"}) {
		t.Fatalf("restart invented events: %v", got)
	}
	// Unplugged while spyder was down: recorded as found at startup.
	third, _ := New(Args{DB: db})
	third.Observe(SourceADB, "android", base.Add(2*time.Hour), map[string]telemetry.Link{})
	evs, _ := db.Events(telemetry.EventQuery{})
	last := evs[len(evs)-1]
	if last.Kind != "disconnected" || last.Source != SourceStartup {
		t.Errorf("offline-while-down = %+v", last)
	}
}

func TestRecorderPlatformsAreIndependent(t *testing.T) {
	rec, db := newRecorder(t)
	rec.Observe(SourceADB, "android", base, map[string]telemetry.Link{s24: usb("5 Gb/s", "14:2.1")})
	rec.ObserveOne(SourceUSBMux, "ios", "00008103-001122334455667A", base, telemetry.Link{Transport: telemetry.TransportUSB})
	// An Android observation without the iPad must not disconnect it.
	rec.Observe(SourceADB, "android", base.Add(time.Minute), map[string]telemetry.Link{s24: usb("5 Gb/s", "14:2.1")})
	if got := kinds(t, db); !equal(got, []string{"connected", "connected"}) {
		t.Fatalf("kinds = %v", got)
	}
}

func TestRefineRecordsSpeedRenegotiation(t *testing.T) {
	rec, db := newRecorder(t)
	rec.Observe(SourceADB, "android", base, map[string]telemetry.Link{s24: usb("5 Gb/s", "14:2.1")})
	rec.Refine(s24, base.Add(time.Minute), "5 Gb/s", "14:2.1") // unchanged
	rec.Refine(s24, base.Add(2*time.Minute), "480 Mb/s", "14:2.1")
	rec.Refine("unknown-device", base, "5 Gb/s", "1:1") // never seen: ignored
	evs, _ := db.Events(telemetry.EventQuery{})
	if len(evs) != 2 || evs[1].Kind != telemetry.KindSpeedChanged || evs[1].Source != SourceSample ||
		evs[1].Before.USBSpeed != "5 Gb/s" || evs[1].After.USBSpeed != "480 Mb/s" {
		t.Fatalf("events = %+v", evs)
	}
}

func TestRefineIgnoresWirelessDevice(t *testing.T) {
	rec, db := newRecorder(t)
	rec.Observe(SourceADB, "android", base, map[string]telemetry.Link{s24: {Transport: telemetry.TransportWireless, Auth: "device"}})
	rec.Refine(s24, base.Add(time.Minute), "5 Gb/s", "14:2.1")
	if got := kinds(t, db); !equal(got, []string{"connected"}) {
		t.Fatalf("kinds = %v", got)
	}
}

func TestAndroidLinksFoldsTransports(t *testing.T) {
	rows := adbserver.ParseTransports(`List of devices attached
RFCX20VKMAR            device usb:336592896X product:e1s model:SM_S921B device:e1s transport_id:3
192.168.1.40:41234     device product:e1s model:SM_S921B device:e1s transport_id:5
R5CR112X76K            unauthorized usb:336855040X transport_id:7
emulator-5554          device product:sdk transport_id:9
`)
	serial := func(t adbserver.Transport) string {
		switch t.Name {
		case "192.168.1.40:41234":
			return "RFCX20VKMAR" // verified to be the S24
		case "emulator-5554":
			return "" // not a physical device
		}
		return t.Name
	}
	census := usbspeed.ParseCensusDetail([]byte(`+-o Root  <class IORegistryEntry, id 0x1>
  +-o S24@14200000  <class IOUSBHostDevice, id 0x2>
        {
          "USB Product Name" = "SAMSUNG_Android"
          "bDeviceClass" = 0
          "Device Speed" = 3
          "locationID" = 337707008
          "USB Serial Number" = "RFCX20VKMAR"
        }
`))
	links := AndroidLinks(rows, serial, census)
	if len(links) != 2 {
		t.Fatalf("links = %+v", links)
	}
	got := links[s24]
	if got.Transport != telemetry.TransportBoth || got.Auth != "device" || got.USBSpeed != "5 Gb/s" || got.USBPort != "14:2.1" {
		t.Errorf("S24 = %+v", got)
	}
	if l := links["R5CR112X76K"]; l.Transport != telemetry.TransportUSB || l.Auth != "unauthorized" || l.USBSpeed != "" {
		t.Errorf("unauthorized phone = %+v", l)
	}
}

func TestIOSLinks(t *testing.T) {
	udid := "00008103-001122334455667A"
	census := usbspeed.ParseCensusDetail([]byte(`+-o Root  <class IORegistryEntry, id 0x1>
  +-o iPad@14100000  <class IOUSBHostDevice, id 0x2>
        {
          "USB Product Name" = "iPad"
          "bDeviceClass" = 0
          "Device Speed" = 2
          "locationID" = 336592896
          "USB Serial Number" = "00008103001122334455667A"
        }
`))
	links := iosLinks(map[int]iosAttachment{
		1: {udid: udid, conn: "USB", location: 0x14210000},
		2: {udid: udid, conn: "Network"},
		3: {udid: "other-ipad", conn: "Network"},
	}, census)
	if l := links[udid]; l.Transport != telemetry.TransportBoth || l.USBPort != "14:2.1" || l.USBSpeed != "480 Mb/s" {
		t.Errorf("iPad = %+v", l)
	}
	if l := links["other-ipad"]; l.Transport != telemetry.TransportWireless || l.USBPort != "" {
		t.Errorf("wireless iPad = %+v", l)
	}
}

func TestClassifyPriority(t *testing.T) {
	a := usb("5 Gb/s", "14:2.1")
	cases := []struct {
		was, now telemetry.Link
		want     string
	}{
		{telemetry.Link{}, telemetry.Link{}, ""},
		{telemetry.Link{Transport: "none"}, a, "connected"},
		{a, telemetry.Link{Transport: "none"}, "disconnected"},
		{a, a, ""},
		// A replug on another port that also changes transport: transport leads.
		{a, telemetry.Link{Transport: "wireless", Auth: "device"}, "transport_changed"},
	}
	for _, c := range cases {
		if got := Classify(c.was, c.now); got != c.want {
			t.Errorf("Classify(%+v, %+v) = %q, want %q", c.was, c.now, got, c.want)
		}
	}
}

// A link whose event could not be stored is not remembered as seen: the
// next observation tries again instead of finding "no change".
func TestRecorderRetriesAnEventTheDatabaseRefused(t *testing.T) {
	rec, db := newRecorder(t)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
	if _, err := db.SQL().Exec(`ALTER TABLE link_events RENAME TO link_events_away`); err != nil {
		t.Fatal(err)
	}
	rec.Observe(SourceADB, "android", at(0), map[string]telemetry.Link{s24: usb("5 Gb/s", "14:2.1")})
	if _, ok := rec.Link(s24); ok {
		t.Error("a link whose insert failed was remembered as current")
	}
	if _, err := db.SQL().Exec(`ALTER TABLE link_events_away RENAME TO link_events`); err != nil {
		t.Fatal(err)
	}
	rec.Observe(SourceADB, "android", at(5), map[string]telemetry.Link{s24: usb("5 Gb/s", "14:2.1")})
	evs, err := db.Events(telemetry.EventQuery{})
	if err != nil || len(evs) != 1 || evs[0].Kind != telemetry.KindConnected {
		t.Fatalf("after retry: %+v, %v", evs, err)
	}
	// The failed first look is still a first look: its retry says so.
	if evs[0].Source != SourceStartup {
		t.Errorf("retried first look source = %q, want %q", evs[0].Source, SourceStartup)
	}
}

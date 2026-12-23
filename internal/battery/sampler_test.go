// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package battery

import (
	"context"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/telemetry"
)

func TestSampler_TickPersistsConnectedDevices(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 26, 8, 0, 0, 0, time.UTC)
	levelPad, levelPhone := 55, 12
	chg := true
	s := NewSampler(SamplerArgs{
		Store: st,
		Now:   func() time.Time { return now },
		List: func() ([]device.Info, error) {
			return []device.Info{
				{UUID: "pad", Platform: "ios", Alias: "iPad"},
				{UUID: "phone", Platform: "android", Alias: "S24"},
				{UUID: "mac", Platform: "desktop", Alias: "Mac"},
			}, nil
		},
		State: func(id string) (device.State, error) {
			switch id {
			case "pad":
				return device.State{BatteryLevel: &levelPad, Charging: &chg}, nil
			case "phone":
				return device.State{BatteryLevel: &levelPhone}, nil
			default:
				t.Fatalf("State(%q)", id)
				return device.State{}, nil
			}
		},
	})
	if err := s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := st.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("samples = %d, want 2 (desktop skipped)", len(got))
	}
}

func TestSampler_TickContinuesAfterOneFailure(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	level := 90
	s := NewSampler(SamplerArgs{
		Store: st,
		Now:   func() time.Time { return time.Date(2026, 9, 26, 8, 0, 0, 0, time.UTC) },
		List: func() ([]device.Info, error) {
			return []device.Info{
				{UUID: "bad", Platform: "ios"},
				{UUID: "good", Platform: "android", Alias: "ok"},
			}, nil
		},
		State: func(id string) (device.State, error) {
			if id == "bad" {
				return device.State{}, errBoom
			}
			return device.State{BatteryLevel: &level}, nil
		},
	})
	if err := s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := st.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].DeviceID != "good" {
		t.Fatalf("got %+v", got)
	}
}

func TestSampler_RunStopsOnCancel(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	level := 1
	s := NewSampler(SamplerArgs{
		Store:    st,
		Interval: time.Hour,
		List: func() ([]device.Info, error) {
			return []device.Info{{UUID: "a", Platform: "ios"}}, nil
		},
		State: func(string) (device.State, error) {
			return device.State{BatteryLevel: &level}, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// A tick whose device read is still blocked when ctx is cancelled must
// write nothing once the read returns (🎯T261): its owner's directory may
// be gone by then.
func TestSampler_TickWritesNothingAfterCancel(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	level := 50
	ctx, cancel := context.WithCancel(context.Background())
	inRead := make(chan struct{})
	release := make(chan struct{})
	var afterTicks int
	s := NewSampler(SamplerArgs{
		Store: st,
		List: func() ([]device.Info, error) {
			return []device.Info{{UUID: "a", Platform: "ios"}}, nil
		},
		State: func(string) (device.State, error) {
			close(inRead)
			<-release
			return device.State{BatteryLevel: &level}, nil
		},
		AfterTick: func(time.Time, []Sample) { afterTicks++ },
	})
	done := make(chan error, 1)
	go func() { done <- s.Tick(ctx) }()
	<-inRead
	cancel()
	close(release)
	if err := <-done; err == nil {
		t.Error("Tick returned nil after its context was cancelled mid-read")
	}
	got, err := st.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 || afterTicks != 0 {
		t.Fatalf("cancelled tick wrote %d samples and ran AfterTick %d times", len(got), afterTicks)
	}
}

func TestSampler_LinkHookFillsTransportAndKeepsMeasuredUSB(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lvl := 80
	infos := []device.Info{
		{UUID: "wired", Platform: "android", Alias: "S24", USBSpeed: "5 Gb/s", USBCeiling: "5 Gb/s", USBPort: "14:2.1"},
		{UUID: "other", Platform: "android", Alias: "B"},
	}
	s := NewSampler(SamplerArgs{
		Store: st,
		List:  func() ([]device.Info, error) { return infos, nil },
		State: func(string) (device.State, error) { return device.State{BatteryLevel: &lvl}, nil },
		Link: func(id string) (telemetry.Link, bool) {
			if id == "wired" {
				return telemetry.Link{Transport: telemetry.TransportBoth, USBSpeed: "480 Mb/s", USBPort: "9:9"}, true
			}
			return telemetry.Link{Transport: telemetry.TransportWireless}, true
		},
	})
	if err := s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := st.Query(Query{})
	if len(got) != 2 {
		t.Fatalf("samples = %+v", got)
	}
	by := map[string]Sample{}
	for _, g := range got {
		by[g.DeviceID] = g
	}
	// The sample's own ioreg reading wins over the recorder's older view.
	if w := by["wired"]; w.Transport != "both" || w.USBSpeed != "5 Gb/s" || w.USBPort != "14:2.1" || w.USBCeiling != "5 Gb/s" {
		t.Errorf("wired = %+v", w)
	}
	if o := by["other"]; o.Transport != "wireless" || o.USBSpeed != "" || o.USBPort != "" {
		t.Errorf("other = %+v", o)
	}
}

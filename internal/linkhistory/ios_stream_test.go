// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package linkhistory

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/goios"
	"github.com/marcelocantos/spyder/internal/telemetry"
)

type fakeSource struct {
	ch   chan goios.DeviceEvent
	read atomic.Int32
}

func (f *fakeSource) Next() (goios.DeviceEvent, error) {
	ev, ok := <-f.ch
	if !ok {
		return goios.DeviceEvent{}, errors.New("closed")
	}
	f.read.Add(1)
	return ev, nil
}

func (f *fakeSource) Close() error { return nil }

// The stream is read while ioreg is slow: a census that blocks does not
// stop usbmuxd's events from being consumed, and nothing is lost once
// it returns.
func TestWatchIOSKeepsDrainingWhileTheCensusBlocks(t *testing.T) {
	rec, db := newRecorder(t)
	src := &fakeSource{ch: make(chan goios.DeviceEvent)}
	release := make(chan struct{})
	entered := make(chan struct{}, 8)
	census := func() ([]byte, error) {
		entered <- struct{}{}
		<-release
		return nil, errors.New("no ioreg in the test")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		WatchIOS(ctx, IOSArgs{
			Recorder: rec, USBCensus: census, Replay: time.Millisecond,
			NewSource: func() (goios.EventSource, error) { return src, nil },
		})
	}()
	time.Sleep(50 * time.Millisecond) // past the replay window
	send := func(ev goios.DeviceEvent) {
		select {
		case src.ch <- ev:
		case <-time.After(3 * time.Second):
			t.Fatal("the stream stopped being read while the census blocked")
		}
	}
	send(goios.DeviceEvent{DeviceID: 1, UDID: "PHONE-A", Attached: true, ConnectionType: "USB", LocationID: 0x14200000})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("census never started")
	}
	// The census is now blocked. More events must still be read.
	send(goios.DeviceEvent{DeviceID: 2, UDID: "PHONE-B", Attached: true, ConnectionType: "USB", LocationID: 0x14100000})
	send(goios.DeviceEvent{DeviceID: 1, Attached: false})
	send(goios.DeviceEvent{DeviceID: 3, UDID: "PHONE-C", Attached: true, ConnectionType: "Network"})
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	var evs []telemetry.LinkEvent
	for time.Now().Before(deadline) {
		evs, _ = db.Events(telemetry.EventQuery{})
		if len(evs) >= 4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	got := map[string][]string{}
	for _, e := range evs {
		got[e.DeviceID] = append(got[e.DeviceID], e.Kind)
	}
	if !equal(got["PHONE-A"], []string{telemetry.KindConnected, telemetry.KindDisconnected}) ||
		!equal(got["PHONE-B"], []string{telemetry.KindConnected}) ||
		!equal(got["PHONE-C"], []string{telemetry.KindConnected}) {
		t.Errorf("recorded %+v", got)
	}
}

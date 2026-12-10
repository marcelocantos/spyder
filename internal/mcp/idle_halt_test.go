// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/streamrelay"
	"github.com/marcelocantos/spyder/internal/vdevidle"
)

// captureThreadSends replaces t3ThreadSend for one test.
func captureThreadSends(t *testing.T) <-chan [2]string {
	t.Helper()
	ch := make(chan [2]string, 4)
	old := t3ThreadSend
	t3ThreadSend = func(thread, msg string) error {
		ch <- [2]string{thread, msg}
		return nil
	}
	t.Cleanup(func() { t3ThreadSend = old })
	return ch
}

func wantThreadSend(t *testing.T, ch <-chan [2]string, thread string, parts ...string) {
	t.Helper()
	select {
	case got := <-ch:
		if got[0] != thread {
			t.Fatalf("notice went to %q, want %q", got[0], thread)
		}
		for _, p := range parts {
			if !strings.Contains(got[1], p) {
				t.Errorf("notice %q lacks %q", got[1], p)
			}
		}
		t.Logf("notice: %s", got[1])
	case <-time.After(2 * time.Second):
		t.Fatal("no notice sent to the thread")
	}
}

// The thread whose emu_boot started an emulator is told when it is
// halted.
func TestIdleHaltTellsTheEmulatorsThread(t *testing.T) {
	sends := captureThreadSends(t)
	h := leaseHandler(t, connHost{pids: []int{4242}, procs: map[int][2]string{4242: {"claude", "thread-emu"}}})
	h.emu = &emuFuncs{
		boot:     func(name string) (string, int, error) { return name + " started", 600, nil },
		avdName:  func(string) string { return "spyder_fold" },
		shutdown: func(string) error { return nil },
	}
	if res, err := h.Dispatch(requestContext(t, ""), "emu_boot", map[string]any{"name": "spyder_fold", "owner": "agent"}); err != nil || res.IsError {
		t.Fatalf("emu_boot: %v %s", err, leaseText(res))
	}
	d := vdevidle.Device{Kind: vdevidle.KindEmulator, ID: "emulator-5554", Name: "spyder_fold"}
	h.announceHalt(vdevidle.Halt{Device: d, Reason: "idle 20m0s (limit 20m0s) using 0.50 cores and 2400 MB",
		LastUseBy: "emu_boot by agent", StartedBy: h.vdevStartedBy(d)})
	wantThreadSend(t, sends, "thread-emu", "spyder_fold (emulator-5554)", "idle 20m0s", "idle-halt keep spyder_fold")

	// A failed halt is not announced to the thread.
	h.announceHalt(vdevidle.Halt{Device: d, Error: "adb gone"})
	select {
	case got := <-sends:
		t.Fatalf("failed halt sent %v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// The thread that last leased a simulator is told when it is halted
// after the lease ended.
func TestIdleHaltTellsTheSimulatorsThread(t *testing.T) {
	sends := captureThreadSends(t)
	h := leaseHandler(t, connHost{pids: []int{4242}, procs: map[int][2]string{4242: {"claude", "thread-sim"}}})
	acquired, _ := acquireAndList(t, h, requestContext(t, ""))
	var lease struct{ UDID string }
	if err := json.Unmarshal([]byte(acquired), &lease); err != nil || lease.UDID == "" {
		t.Fatalf("acquire: %s (%v)", acquired, err)
	}
	h.announceHalt(vdevidle.Halt{Device: vdevidle.Device{Kind: vdevidle.KindSimulator, ID: lease.UDID, Name: "iPhone 16"}, Reason: "idle"})
	wantThreadSend(t, sends, "thread-sim", "simulator iPhone 16 ("+lease.UDID+")")
}

// A call over an app's channel is use of the device the app runs on.
func TestAppChannelCallIsDeviceUse(t *testing.T) {
	h := startAppChannelHandler(t)
	_, port := openListener(t, h)
	client := dialSmoke(t, port, []string{appchannel.MethodPing})
	defer client.close()
	_ = waitForAppSession(t, h)
	d := vdevidle.Device{Kind: vdevidle.KindEmulator, ID: testAppKey().DeviceID, Name: "some_avd"}
	if at, _ := h.vdevLastUse(d); !at.IsZero() {
		t.Fatalf("use before any call: %v", at)
	}
	if r := dispatchJSON(t, h, "app_ping", nil); r.IsError {
		t.Fatalf("app_ping: %s", resultText(t, &r))
	}
	at, why := h.vdevLastUse(d)
	if time.Since(at) > time.Minute || why != "app channel call" {
		t.Fatalf("last use %v %q", at, why)
	}
}

type fakeStreams struct{ sessions []streamrelay.SessionInfo }

func (f fakeStreams) Servers() []streamrelay.ServerInfo   { return nil }
func (f fakeStreams) ServerOrientation(string) string     { return "" }
func (f fakeStreams) Sessions() []streamrelay.SessionInfo { return f.sessions }

// A player watching the stream of an app on the device is using the
// device; the stream's connections are offered to the watcher as peers.
func TestStreamSessionIsDeviceUse(t *testing.T) {
	h := startAppChannelHandler(t)
	_, port := openListener(t, h)
	client := dialSmoke(t, port, []string{appchannel.MethodPing})
	defer client.close()
	_ = waitForAppSession(t, h)
	d := vdevidle.Device{Kind: vdevidle.KindEmulator, ID: testAppKey().DeviceID, Name: "some_avd"}

	h.streamRelay = fakeStreams{sessions: []streamrelay.SessionInfo{{ID: "s9", ServerName: "other", ServerRemote: "127.0.0.1:5000"}}}
	if why := h.streamOnDevice(d); why != "" {
		t.Fatalf("a stream of another app counted: %q", why)
	}
	h.streamRelay = fakeStreams{sessions: []streamrelay.SessionInfo{{ID: "s1", ServerName: "Smoke", ServerRemote: "127.0.0.1:5000", PlayerRemote: "10.0.0.2:6000"}}}
	if _, why := h.vdevLastUse(d); !strings.Contains(why, "stream session s1") {
		t.Fatalf("last use %q", why)
	}
	peers := h.vdevPeers()
	if len(peers) != 2 || peers[0].Addr != "127.0.0.1:5000" || !strings.Contains(peers[1].Why, "s1") {
		t.Fatalf("peers %+v", peers)
	}
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lanprobe

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/sever"
)

// liveAdb runs the real adb.
func liveAdb(ctx context.Context, args ...string) ([]byte, error) {
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "adb", args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("%w: %s", err, errb.String())
	}
	return out.Bytes(), nil
}

// liveDevice returns the Android serial for live tests, or skips.
func liveDevice(t *testing.T) string {
	t.Helper()
	serial := os.Getenv("SPYDER_LIVE_ANDROID_SERIAL")
	if serial == "" {
		t.Skip("set SPYDER_LIVE_ANDROID_SERIAL=<serial> of a USB-attached Android device on the Mac's Wi-Fi")
	}
	return serial
}

// silentNeighbour finds an address on ip's /24 that does not answer the
// Mac's ping, to stand in for a device whose inbound frames are lost.
// A miss is a result. It does not skip the caller: the healthy probe
// and this search are different tests, and a skip would replace a
// finished healthy result.
func silentNeighbour(ip string, answers func(string) bool) (string, bool) {
	base := net.ParseIP(ip).To4()
	if base == nil || answers == nil {
		return "", false
	}
	for last := 254; last > 200; last-- {
		cand := net.IPv4(base[0], base[1], base[2], byte(last)).String()
		if cand == ip {
			continue
		}
		if !answers(cand) {
			return cand, true
		}
	}
	return "", false
}

// TestProbeAndroid_Live probes a real device over the real network: the
// Mac's ping, the device's UDP beacon to a real listener, and its Wi-Fi
// details, then reads a player log line back. The one-way simulation is
// TestProbeAndroidOneWay_Live, so a missing silent neighbour cannot
// replace this result with a skip.
func TestProbeAndroid_Live(t *testing.T) {
	serial := liveDevice(t)
	b, err := ListenBeacon()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	p := &Prober{Adb: liveAdb, Beacon: b}
	obs := p.ProbeAndroid(context.Background(), serial, PlayerCursor{})
	t.Logf("healthy probe: state=%s to=%s from=%s host=%s wifi=%+v detail=%q player=%d sessions",
		obs.State, obs.ToDevice, obs.FromDevice, obs.HostIP, obs.WiFi, obs.Detail, len(obs.PlayerSessions))
	if obs.State != StateOK || obs.ToDevice != DirOK || obs.FromDevice != DirOK {
		t.Fatalf("a healthy device probed %s (%s)", obs.State, obs.Detail)
	}
	if obs.Detail != "" {
		t.Errorf("the beacon did not arrive although the ping did: %s", obs.Detail)
	}
	// RSSI may be unknown (some drivers report INVALID_RSSI).
	if obs.WiFi == nil || obs.WiFi.BSSID == "" || obs.WiFi.Band == "" || obs.WiFi.IP == "" {
		t.Fatalf("Wi-Fi details incomplete: %+v", obs.WiFi)
	}

	// The player log read: write a line in the player's format under
	// its tag (PigeonLink.cpp logs it as SpyderPlayer) and read it back
	// through the device's logcat. This checks the read and the parse,
	// not a real player session.
	marker := fmt.Sprintf("192.168.1.217:%d", time.Now().UnixNano()%60000)
	if _, err := liveAdb(context.Background(), "-s", serial, "shell",
		"log -t SpyderPlayer -p i '[spyder] [info] [PigeonLink.cpp:520] pigeon: session up; catalog stream open; path relay: LAN dial "+marker+" failed: send failed'"); err != nil {
		t.Fatalf("writing a player log line: %v", err)
	}
	withPlayer := p.ProbeAndroid(context.Background(), serial, PlayerCursor{ReadFrom: time.Now().Add(-time.Minute)})
	var pp PlayerPaths
	pp.Add(withPlayer.PlayerSessions)
	t.Logf("player sessions read back: %+v", pp)
	if pp.LANDialFailed < 1 || !strings.Contains(pp.Last, marker) {
		t.Errorf("the player line written to logcat was not read back: %+v", pp)
	}
}

// TestProbeAndroidOneWay_Live simulates a one-way failure by pointing
// the Mac's ping at a silent address while the device's beacon still
// arrives. With no silent address this test skips itself. That does not
// skip TestProbeAndroid_Live.
func TestProbeAndroidOneWay_Live(t *testing.T) {
	serial := liveDevice(t)
	b, err := ListenBeacon()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	p := &Prober{Adb: liveAdb, Beacon: b}
	obs := p.ProbeAndroid(context.Background(), serial, PlayerCursor{})
	if obs.State != StateOK || obs.WiFi == nil || obs.WiFi.IP == "" {
		t.Fatalf("need a healthy probe before simulating one-way loss, got %s (%s) wifi=%+v", obs.State, obs.Detail, obs.WiFi)
	}
	dead, found := silentNeighbour(obs.WiFi.IP, func(ip string) bool {
		return HostPing(context.Background(), ip)
	})
	if !found {
		t.Skip("no silent address found on the device's network")
	}
	p.PingTarget = func(string) string { return dead }
	obs = p.ProbeAndroid(context.Background(), serial, PlayerCursor{})
	t.Logf("simulated one-way probe (ping to %s): state=%s to=%s from=%s detail=%q", dead, obs.State, obs.ToDevice, obs.FromDevice, obs.Detail)
	if obs.State != StateOneWay || obs.ToDevice != DirLost || obs.FromDevice != DirOK {
		t.Fatalf("simulated one-way failure probed %s (%s)", obs.State, obs.Detail)
	}
}

// TestReconnectAndroid_Live toggles a real device's Wi-Fi. It takes the
// device off Wi-Fi for a few seconds, so it needs its own opt-in.
func TestReconnectAndroid_Live(t *testing.T) {
	serial := liveDevice(t)
	if os.Getenv("SPYDER_LIVE_WIFI_RECONNECT") == "" {
		t.Skip("set SPYDER_LIVE_WIFI_RECONNECT=1 to toggle the device's Wi-Fi")
	}
	start := time.Now()
	link := Link{Read: liveAdb, Submit: func(ctx context.Context, serial, script string) ([]byte, bool, error) {
		out, err := liveAdb(ctx, "-s", serial, "shell", script)
		return out, false, err
	}}
	r := ReconnectAndroid(context.Background(), link, serial, 45*time.Second)
	t.Logf("%s in %s: %+v", r.Outcome, time.Since(start).Round(100*time.Millisecond), r)
	if r.Outcome != sever.Completed || r.Error != "" {
		t.Fatalf("the bounce did not complete: %+v", r)
	}

	b, err := ListenBeacon()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	// DHCP and the route settle a moment after the address appears.
	var obs Observation
	for range 5 {
		obs = (&Prober{Adb: liveAdb, Beacon: b}).ProbeAndroid(context.Background(), serial, PlayerCursor{})
		if obs.State == StateOK {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if obs.State != StateOK {
		t.Fatalf("after reconnect: %s (%s)", obs.State, obs.Detail)
	}
}

func TestSilentNeighbourMissIsAResult(t *testing.T) {
	if got, ok := silentNeighbour("10.9.8.7", func(string) bool { return true }); ok || got != "" {
		t.Fatalf("silentNeighbour() = %q, %v; a full subnet is a miss, not a skip", got, ok)
	}
	if got, ok := silentNeighbour("10.9.8.7", func(ip string) bool { return ip != "10.9.8.254" }); !ok || got != "10.9.8.254" {
		t.Fatalf("silentNeighbour() = %q, %v; want 10.9.8.254", got, ok)
	}
	if got, ok := silentNeighbour("10.9.8.254", func(ip string) bool { return ip != "10.9.8.253" }); !ok || got != "10.9.8.253" {
		t.Fatalf("silentNeighbour() = %q, %v; want the next address when the device holds .254", got, ok)
	}
	if _, ok := silentNeighbour("not-an-ip", func(string) bool { return false }); ok {
		t.Fatal("silentNeighbour accepted a non-IPv4 address")
	}
}

// TestHealthyLiveProbeDoesNotSkipForAMissingNeighbour reads the live
// tests back. A t.Skip in the neighbour search used to run after the
// healthy assertions, and Go then recorded the whole test as skipped.
func TestHealthyLiveProbeDoesNotSkipForAMissingNeighbour(t *testing.T) {
	src, err := os.ReadFile("live_test.go")
	if err != nil {
		t.Fatal(err)
	}
	body := functionBody(string(src), "TestProbeAndroid_Live")
	if body == "" {
		t.Fatal("TestProbeAndroid_Live not found")
	}
	if strings.Contains(body, "silentNeighbour") || strings.Contains(body, "deadNeighbour") || strings.Contains(body, "t.Skip(") {
		t.Fatal("TestProbeAndroid_Live runs the neighbour search or skips; a miss would replace the healthy result")
	}
	one := functionBody(string(src), "TestProbeAndroidOneWay_Live")
	if !strings.Contains(one, "silentNeighbour") || !strings.Contains(one, "t.Skip(") {
		t.Fatal("the one-way simulation is not a separate test that skips only itself")
	}
}

func functionBody(src, name string) string {
	const marker = "func "
	start := strings.Index(src, marker+name+"(t *testing.T)")
	if start < 0 {
		return ""
	}
	rest := src[start+len(marker):]
	next := strings.Index(rest, "\nfunc ")
	if next < 0 {
		return src[start:]
	}
	return src[start : start+len(marker)+next]
}

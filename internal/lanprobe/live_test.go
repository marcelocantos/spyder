// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lanprobe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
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
// found is false when every candidate answered; the caller keeps the
// healthy probe and does not skip.
func silentNeighbour(ip string) (addr string, found bool) {
	base := net.ParseIP(ip).To4()
	if base == nil {
		return "", false
	}
	for last := 254; last > 200; last-- {
		cand := net.IPv4(base[0], base[1], base[2], byte(last)).String()
		if cand == ip {
			continue
		}
		if !HostPing(context.Background(), cand) {
			return cand, true
		}
	}
	return "", false
}

// oneWayNeighbour keeps a finished healthy probe when the search finds
// no silent address. The caller records the error and continues; a skip
// would replace the healthy result, and a nil error would claim the
// one-way simulation finished.
func oneWayNeighbour(addr string, found bool) (string, error) {
	if !found {
		return "", errors.New("healthy probe stood; no silent neighbour, so the one-way simulation did not finish")
	}
	return addr, nil
}

// TestProbeAndroid_Live probes a real device over the real network: the
// Mac's ping, the device's UDP beacon to a real listener, and its Wi-Fi
// details, then reads a player log line back. The one-way simulation is
// TestProbeAndroidOneWay_Live so a missing silent neighbour cannot skip
// this result.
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

// TestProbeAndroidOneWay_Live simulates a one-way failure by pointing the
// Mac's ping at a silent address while the device's beacon still arrives.
// No silent address fails this test and leaves TestProbeAndroid_Live's
// healthy result in place.
func TestProbeAndroidOneWay_Live(t *testing.T) {
	serial := liveDevice(t)
	b, err := ListenBeacon()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	p := &Prober{Adb: liveAdb, Beacon: b}
	obs := p.ProbeAndroid(context.Background(), serial, PlayerCursor{})
	if obs.WiFi == nil || obs.WiFi.IP == "" {
		t.Fatalf("need the device Wi-Fi address before the one-way simulation: %+v", obs.WiFi)
	}
	addr, found := silentNeighbour(obs.WiFi.IP)
	dead, err := oneWayNeighbour(addr, found)
	if err != nil {
		t.Error(err)
		return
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
	w, err := ReconnectAndroid(context.Background(), liveAdb, serial, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("reconnected in %s: %+v", time.Since(start).Round(100*time.Millisecond), w)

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

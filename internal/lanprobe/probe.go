// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lanprobe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Adb runs `adb <args...>` and returns its stdout.
type Adb func(ctx context.Context, args ...string) ([]byte, error)

// Prober probes one Android device at a time. The zero value is not
// usable; set Adb and Beacon. The other hooks default to the real host.
type Prober struct {
	Adb    Adb
	Beacon *Beacon
	// Ping reports whether ip answers the Mac's ping. Defaults to
	// HostPing.
	Ping func(ctx context.Context, ip string) bool
	// HostIPFor returns the Mac's address on the network that contains
	// ip directly. Defaults to HostIPFor.
	HostIPFor func(ip net.IP) (net.IP, bool)
	// PingTarget, when set, replaces the address the Mac pings. A live
	// test uses it to simulate a one-way failure.
	PingTarget func(deviceIP string) string
}

// probeTimeout bounds one device's probe.
const probeTimeout = 15 * time.Second

// beaconGrace is how long to wait for a beacon after the device's send
// command returns.
const beaconGrace = 700 * time.Millisecond

// androidWiFiCmd prints the WifiInfo line, falling back to dumpsys on
// builds without `cmd wifi status`.
const androidWiFiCmd = `s=$(cmd wifi status 2>/dev/null | grep -m1 -E 'WifiInfo|Wifi is disabled'); if [ -n "$s" ]; then echo "$s"; else dumpsys wifi 2>/dev/null | grep -m1 mWifiInfo; fi`

// ProbeAndroid probes one Android device. cursor says which player log
// lines are new.
func (p *Prober) ProbeAndroid(ctx context.Context, serial string, cursor PlayerCursor) Observation {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	obs := Observation{State: StateUnknown, ToDevice: DirUnknown, FromDevice: DirUnknown}
	obs.PlayerSessions, obs.PlayerReadAt = p.playerSessions(ctx, serial, cursor)

	out, err := p.Adb(ctx, "-s", serial, "shell", androidWiFiCmd)
	if err != nil {
		obs.Detail = "reading Wi-Fi status: " + firstLine(err.Error())
		return obs
	}
	wifi, ok := ParseAndroidWiFi(string(out))
	if wifi != (WiFi{}) {
		obs.WiFi = &wifi
	}
	if !ok {
		obs.State = StateNoWiFi
		obs.Detail = "the device has no Wi-Fi connection with an address"
		return obs
	}
	devIP := net.ParseIP(wifi.IP).To4()
	if devIP == nil {
		obs.State = StateNoWiFi
		obs.Detail = fmt.Sprintf("the device reports Wi-Fi address %q, which is not IPv4", wifi.IP)
		return obs
	}
	hostIPFor := p.HostIPFor
	if hostIPFor == nil {
		hostIPFor = HostIPFor
	}
	hostIP, ok := hostIPFor(devIP)
	if !ok {
		obs.State = StateOffLAN
		obs.Detail = fmt.Sprintf("%s is not on any network the Mac is attached to", devIP)
		return obs
	}
	obs.HostIP = hostIP.String()

	ping := p.Ping
	if ping == nil {
		ping = HostPing
	}
	target := devIP.String()
	if p.PingTarget != nil {
		target = p.PingTarget(target)
	}

	token, arrived := p.Beacon.Expect()
	defer p.Beacon.Forget(token)

	var wg sync.WaitGroup
	var pingOK bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		pingOK = ping(ctx, target)
	}()
	// Three datagrams, 300 ms apart, so one lost frame does not count
	// as a failure. nc never exits on UDP by itself; timeout ends it.
	line := Payload(token)
	send := fmt.Sprintf("(echo %s; sleep 0.3; echo %s; sleep 0.3; echo %s) | timeout 1.5 nc -u %s %d >/dev/null 2>&1; true",
		line, line, line, hostIP, p.Beacon.Port())
	_, sendErr := p.Adb(ctx, "-s", serial, "shell", send)
	beaconOK := false
	select {
	case <-arrived:
		beaconOK = true
	case <-time.After(beaconGrace):
	case <-ctx.Done():
	}
	wg.Wait()
	if sendErr != nil && !beaconOK && !pingOK {
		obs.Detail = "sending the beacon: " + firstLine(sendErr.Error())
		return obs
	}
	obs.State, obs.ToDevice, obs.FromDevice, obs.Detail = Classify(pingOK, beaconOK)
	return obs
}

// playerLookback is how far back the first probe of a device reads the
// player log. logcat -d scans every line from -T onwards; a slow phone
// takes 15 s for six hours of log, so reads stay short.
const playerLookback = 10 * time.Minute

// playerReadOverlap re-reads a little before the cursor, for clock skew
// between the Mac and the device. Counted sessions are skipped by time.
const playerReadOverlap = 5 * time.Second

// playerReadTimeout bounds the log read so it cannot use up the probe.
const playerReadTimeout = 5 * time.Second

// playerSessions reads the player's session-up lines logged since the
// cursor. Errors yield none and a zero read time: telemetry must not
// fail the probe.
func (p *Prober) playerSessions(ctx context.Context, serial string, cursor PlayerCursor) ([]PlayerSession, time.Time) {
	readAt := time.Now()
	from := cursor.ReadFrom
	if from.IsZero() {
		from = readAt.Add(-playerLookback)
	}
	from = from.Add(-playerReadOverlap)
	ctx, cancel := context.WithTimeout(ctx, playerReadTimeout)
	defer cancel()
	out, err := p.Adb(ctx, "-s", serial, "logcat", "-d", "-b", "main", "-v", "epoch",
		"-T", strconv.FormatFloat(float64(from.UnixMilli())/1000, 'f', 3, 64), "-s", "SpyderPlayer:I")
	if err != nil {
		return nil, time.Time{}
	}
	return ParsePlayerSessions(string(out), cursor.LastSession), readAt
}

// ReconnectAndroid toggles the device's Wi-Fi off and on and waits up to
// wait for it to have an address again.
func ReconnectAndroid(ctx context.Context, adb Adb, serial string, wait time.Duration) (WiFi, error) {
	if _, err := adb(ctx, "-s", serial, "shell", "svc wifi disable"); err != nil {
		return WiFi{}, fmt.Errorf("svc wifi disable: %w", err)
	}
	// Give the driver a moment to tear the association down.
	select {
	case <-time.After(time.Second):
	case <-ctx.Done():
		return WiFi{}, ctx.Err()
	}
	if _, err := adb(ctx, "-s", serial, "shell", "svc wifi enable"); err != nil {
		return WiFi{}, fmt.Errorf("svc wifi enable: %w", err)
	}
	deadline := time.Now().Add(wait)
	var last WiFi
	for time.Now().Before(deadline) {
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return last, ctx.Err()
		}
		out, err := adb(ctx, "-s", serial, "shell", androidWiFiCmd)
		if err != nil {
			continue
		}
		w, ok := ParseAndroidWiFi(string(out))
		last = w
		if ok {
			return w, nil
		}
	}
	return last, errors.New("Wi-Fi did not reconnect within " + wait.String())
}

// HostPing pings ip three times, 200 ms apart, and reports whether any
// reply came back.
func HostPing(ctx context.Context, ip string) bool {
	cmd := exec.CommandContext(ctx, "/sbin/ping", "-c", "3", "-i", "0.2", "-t", "2", "-q", ip)
	return cmd.Run() == nil
}

// HostIPFor returns the Mac's IPv4 address on the interface whose
// network directly contains ip.
func HostIPFor(ip net.IP) (net.IP, bool) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, false
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil {
				continue
			}
			if n.Contains(ip) && !n.IP.Equal(ip) {
				return n.IP.To4(), true
			}
		}
	}
	return nil, false
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

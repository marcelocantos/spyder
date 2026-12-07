// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lanprobe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// s24WiFi is `cmd wifi status`'s WifiInfo line from the Galaxy S24
// (SM-S921B) on 2026-12-04.
const s24WiFi = `WifiInfo: SSID: "ORBI95", BSSID: 28:94:01:38:74:7e, MAC: 56:2d:ac:7f:20:3a, IP: /192.168.1.130, Security type: 4, Supplicant state: COMPLETED, Wi-Fi standard: 11ax, RSSI: -44, Link speed: 2161Mbps, Tx Link speed: 2161Mbps, Max Supported Tx Link speed: 2401Mbps, Calculated Tx : 1748Mbps, Rx Link speed: 1921Mbps, Max Supported Rx Link speed: 2401Mbps, Calculated Rx : 1635Mbps, Frequency: 5180MHz, Net ID: 0, Metered hint: false, score: 60`

func TestParseAndroidWiFi(t *testing.T) {
	w, ok := ParseAndroidWiFi(s24WiFi + "\n")
	if !ok {
		t.Fatalf("ok = false for a connected device: %+v", w)
	}
	want := WiFi{SSID: "ORBI95", BSSID: "28:94:01:38:74:7e", FrequencyMHz: 5180, Band: "5GHz", RSSI: -44, IP: "192.168.1.130"}
	if w != want {
		t.Errorf("got %+v\nwant %+v", w, want)
	}

	// dumpsys wifi's mWifiInfo line on older builds has the same pairs.
	dump := "  mWifiInfo SSID: \"lab\", BSSID: aa:bb:cc:dd:ee:ff, MAC: 02:00:00:00:00:00, Supplicant state: COMPLETED, RSSI: -61, Link speed: 866Mbps, Frequency: 6115MHz, Net ID: 3, IP: /10.0.0.7"
	w, ok = ParseAndroidWiFi(dump)
	if !ok || w.Band != "6GHz" || w.IP != "10.0.0.7" || w.SSID != "lab" || w.RSSI != -61 {
		t.Errorf("dumpsys form: ok=%v %+v", ok, w)
	}

	// Associated, but the driver has no signal reading.
	if w, ok := ParseAndroidWiFi(strings.Replace(s24WiFi, "RSSI: -44", "RSSI: -127", 1)); !ok || w.RSSI != 0 {
		t.Errorf("invalid RSSI: ok=%v rssi=%d, want ok with rssi 0 (unknown)", ok, w.RSSI)
	}

	for name, out := range map[string]string{
		"disabled":       "Wifi is disabled",
		"empty":          "",
		"disconnected":   `WifiInfo: SSID: <unknown ssid>, BSSID: <none>, MAC: 02:00:00:00:00:00, IP: null, Supplicant state: DISCONNECTED, RSSI: -127, Frequency: -1MHz`,
		"associating":    `WifiInfo: SSID: "ORBI95", BSSID: 28:94:01:38:74:7e, IP: /192.168.1.130, Supplicant state: ASSOCIATING, RSSI: -50, Frequency: 5180MHz`,
		"no address yet": `WifiInfo: SSID: "ORBI95", BSSID: 28:94:01:38:74:7e, IP: /0.0.0.0, Supplicant state: COMPLETED, RSSI: -50, Frequency: 5180MHz`,
	} {
		if w, ok := ParseAndroidWiFi(out); ok {
			t.Errorf("%s: ok = true, want false (%+v)", name, w)
		}
	}
}

func TestBand(t *testing.T) {
	for mhz, want := range map[int]string{2412: "2.4GHz", 5180: "5GHz", 5825: "5GHz", 5955: "6GHz", 6345: "6GHz", 0: "", -1: ""} {
		if got := Band(mhz); got != want {
			t.Errorf("Band(%d) = %q, want %q", mhz, got, want)
		}
	}
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		ping, beacon    bool
		state, to, from string
		detailMentions  string
	}{
		{true, true, StateOK, DirOK, DirOK, ""},
		{true, false, StateOK, DirOK, DirOK, "firewall"},
		{false, true, StateOneWay, DirLost, DirOK, "wifi_reconnect"},
		{false, false, StateDark, DirUnknown, DirLost, "neither"},
	} {
		state, to, from, detail := Classify(tc.ping, tc.beacon)
		if state != tc.state || to != tc.to || from != tc.from {
			t.Errorf("Classify(ping=%v, beacon=%v) = %s %s %s, want %s %s %s", tc.ping, tc.beacon, state, to, from, tc.state, tc.to, tc.from)
		}
		if !strings.Contains(detail, tc.detailMentions) {
			t.Errorf("Classify(ping=%v, beacon=%v) detail %q does not mention %q", tc.ping, tc.beacon, detail, tc.detailMentions)
		}
	}
}

// playerLog is `logcat -v epoch -s SpyderPlayer:I` output in the shape
// the player logs (PigeonLink.cpp), with a non-session line between.
const playerLog = `--------- beginning of main
  1796400000.100  13452 13503 I SpyderPlayer: [2026-12-04 23:45:07.777] [spyder] [info] [main.cpp:181] pigeon mode (token=no, auto_confirm=false, preselect='esfera2')
  1796400001.200  13452 13524 I SpyderPlayer: [2026-12-04 23:45:08.825] [spyder] [info] [PigeonLink.cpp:520] pigeon: session up; catalog stream open; path lan 192.168.1.217:56670
  1796400002.300  13452 13524 I SpyderPlayer: [2026-12-04 23:45:09.825] [spyder] [info] [PigeonLink.cpp:520] pigeon: session up; catalog stream open; path relay: LAN dial 192.168.1.217:61425 failed: send failed
  1796400003.400  13452 13524 I SpyderPlayer: [2026-12-04 23:45:10.825] [spyder] [info] [PigeonLink.cpp:520] pigeon: session up; catalog stream open; path relay: no LAN offer
`

func TestParsePlayerSessionsAndCount(t *testing.T) {
	all := ParsePlayerSessions(playerLog, time.Time{})
	if len(all) != 3 {
		t.Fatalf("got %d sessions, want 3: %+v", len(all), all)
	}
	if all[0].Path != "lan 192.168.1.217:56670" || all[1].Path != "relay: LAN dial 192.168.1.217:61425 failed: send failed" {
		t.Errorf("paths: %q, %q", all[0].Path, all[1].Path)
	}
	// A cursor at the first session keeps only the later two: logcat -T
	// repeats the line at the cursor.
	later := ParsePlayerSessions(playerLog, all[0].At)
	if len(later) != 2 {
		t.Fatalf("after cursor: got %d sessions, want 2", len(later))
	}

	var pp PlayerPaths
	pp.Add(all)
	if pp.LAN != 1 || pp.Relay != 2 || pp.LANDialFailed != 1 {
		t.Errorf("counts: %+v", pp)
	}
	if pp.Last != "relay: no LAN offer" || !pp.LastAt.Equal(all[2].At) {
		t.Errorf("last: %q at %v", pp.Last, pp.LastAt)
	}
}

func TestMonitorNeedsTwoAgreeingProbes(t *testing.T) {
	m := NewMonitor()
	t0 := time.Unix(1796400000, 0)
	ok := Observation{State: StateOK, ToDevice: DirOK, FromDevice: DirOK, WiFi: &WiFi{BSSID: "aa", Band: "5GHz"}}
	oneWay := Observation{State: StateOneWay, ToDevice: DirLost, FromDevice: DirOK, WiFi: &WiFi{BSSID: "bb", Band: "6GHz"}}

	ch, changed := m.Observe("dev", ok, t0)
	if !changed || ch.From.State != "" || ch.To.State != StateOK {
		t.Fatalf("first sighting: changed=%v %+v", changed, ch)
	}
	if _, changed := m.Observe("dev", oneWay, t0.Add(time.Minute)); changed {
		t.Fatal("one disagreeing probe changed the state")
	}
	st, _ := m.Get("dev", t0.Add(time.Minute), time.Hour)
	if st.State != StateOK || st.WiFi.BSSID != "aa" {
		t.Errorf("while pending: state %s bssid %s, want ok with the settled bssid aa", st.State, st.WiFi.BSSID)
	}
	// A recovery between two bad probes resets the count.
	m.Observe("dev", ok, t0.Add(2*time.Minute))
	if _, changed := m.Observe("dev", oneWay, t0.Add(3*time.Minute)); changed {
		t.Fatal("count was not reset by an agreeing probe")
	}
	ch, changed = m.Observe("dev", oneWay, t0.Add(4*time.Minute))
	if !changed {
		t.Fatal("two agreeing probes did not change the state")
	}
	if ch.From.State != StateOK || ch.To.State != StateOneWay || !ch.To.Since.Equal(t0.Add(4*time.Minute)) {
		t.Errorf("change: from %s to %s since %v", ch.From.State, ch.To.State, ch.To.Since)
	}
	// The change carries what the device had before, for the event.
	if ch.From.WiFi == nil || ch.From.WiFi.BSSID != "aa" {
		t.Errorf("from wifi: %+v", ch.From.WiFi)
	}

	// Freshness.
	if _, ok := m.Get("dev", t0.Add(4*time.Minute+10*time.Minute), 5*time.Minute); ok {
		t.Error("stale status was returned")
	}
}

func TestMonitorSetSkipsConfirmation(t *testing.T) {
	m := NewMonitor()
	t0 := time.Unix(1796400000, 0)
	m.Observe("dev", Observation{State: StateOneWay}, t0)
	ch, changed := m.Set("dev", Observation{State: StateOK}, t0.Add(time.Minute))
	if !changed || ch.From.State != StateOneWay || ch.To.State != StateOK {
		t.Fatalf("Set: changed=%v %+v", changed, ch)
	}
	if _, changed := m.Set("dev", Observation{State: StateOK}, t0.Add(2*time.Minute)); changed {
		t.Error("Set with the same state reported a change")
	}
	st, _ := m.Get("dev", t0.Add(2*time.Minute), time.Hour)
	if !st.Since.Equal(t0.Add(time.Minute)) {
		t.Errorf("since = %v, want the time it became ok", st.Since)
	}
}

func TestMonitorCountsPlayerSessionsAndAdvancesCursor(t *testing.T) {
	m := NewMonitor()
	t0 := time.Unix(1796400000, 0)
	sessions := ParsePlayerSessions(playerLog, time.Time{})
	m.Observe("dev", Observation{State: StateOK, PlayerSessions: sessions[:1]}, t0)
	m.Observe("dev", Observation{State: StateOK, PlayerSessions: sessions[1:]}, t0.Add(time.Minute))
	st, _ := m.Get("dev", t0.Add(time.Minute), time.Hour)
	if st.Player == nil || st.Player.LAN != 1 || st.Player.Relay != 2 || st.Player.LANDialFailed != 1 {
		t.Fatalf("player paths: %+v", st.Player)
	}
	if got := m.PlayerCursor("dev").LastSession; !got.Equal(sessions[2].At) {
		t.Errorf("cursor = %v, want %v", got, sessions[2].At)
	}
	readAt := t0.Add(2 * time.Minute)
	m.Observe("dev", Observation{State: StateOK, PlayerReadAt: readAt}, readAt)
	if got := m.PlayerCursor("dev"); !got.ReadFrom.Equal(readAt) || !got.LastSession.Equal(sessions[2].At) {
		t.Errorf("cursor after a read with no sessions: %+v", got)
	}
}

// fakeAndroid answers the adb commands ProbeAndroid issues. When
// deliver is set, the beacon command really sends the datagram to the
// listener, so the beacon path is exercised end to end on loopback.
type fakeAndroid struct {
	mu         sync.Mutex
	wifi       string
	deliver    bool
	beaconTo   string // host the beacon command named
	beaconPort int    // UDP port the beacon command named
	calls      []string
}

var beaconCmd = regexp.MustCompile(`echo (spyder-lan [0-9a-f]+);.*nc -u (\S+) (\d+)`)

func (f *fakeAndroid) adb(ctx context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, strings.Join(args, " "))
	f.mu.Unlock()
	cmd := args[len(args)-1]
	switch {
	case args[2] == "logcat":
		return []byte(playerLog), nil
	case cmd == androidWiFiCmd:
		return []byte(f.wifi), nil
	case strings.Contains(cmd, "nc -u"):
		m := beaconCmd.FindStringSubmatch(cmd)
		if m == nil {
			return nil, fmt.Errorf("unexpected beacon command %q", cmd)
		}
		port, err := strconv.Atoi(m[3])
		if err != nil {
			return nil, fmt.Errorf("beacon port %q: %w", m[3], err)
		}
		f.mu.Lock()
		f.beaconTo = m[2]
		f.beaconPort = port
		f.mu.Unlock()
		if f.deliver {
			// The datagram goes where the command names it. A port this
			// process is not listening on does not count as arrival.
			c, err := net.Dial("udp4", "127.0.0.1:"+m[3])
			if err != nil {
				return nil, err
			}
			defer c.Close()
			_, _ = c.Write([]byte(m[1] + "\n"))
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected adb %v", args)
}

func TestProbeAndroidClassifiesBothDirections(t *testing.T) {
	b, err := ListenBeacon()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	host := net.ParseIP("192.168.1.217").To4()

	for _, tc := range []struct {
		name          string
		ping, deliver bool
		want          string
	}{
		{"healthy", true, true, StateOK},
		{"one way: Mac's frames lost", false, true, StateOneWay},
		{"dark", false, false, StateDark},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeAndroid{wifi: s24WiFi, deliver: tc.deliver}
			var pinged string
			p := &Prober{
				Adb:       f.adb,
				Beacon:    b,
				Ping:      func(_ context.Context, ip string) bool { pinged = ip; return tc.ping },
				HostIPFor: func(net.IP) (net.IP, bool) { return host, true },
			}
			obs := p.ProbeAndroid(context.Background(), "RFCX20VKMAR", PlayerCursor{})
			if obs.State != tc.want {
				t.Fatalf("state %s, want %s (%s)", obs.State, tc.want, obs.Detail)
			}
			// StateOK is also what Classify returns when the ping was
			// answered and the beacon never arrived. Healthy means the
			// datagram reached this listener.
			if tc.want == StateOK && (obs.Detail != "" || obs.FromDevice != DirOK) {
				t.Fatalf("healthy probe did not see the beacon: %s (%s)", obs.State, obs.Detail)
			}
			if pinged != "192.168.1.130" {
				t.Errorf("pinged %q, want the device's Wi-Fi address", pinged)
			}
			if f.beaconTo != "192.168.1.217" {
				t.Errorf("beacon sent to %q, want the Mac's address on the device's network", f.beaconTo)
			}
			if obs.WiFi == nil || obs.WiFi.BSSID != "28:94:01:38:74:7e" || obs.HostIP != "192.168.1.217" {
				t.Errorf("wifi %+v host %s", obs.WiFi, obs.HostIP)
			}
			if len(obs.PlayerSessions) != 3 {
				t.Errorf("player sessions: %d, want 3", len(obs.PlayerSessions))
			}
			// An unbounded logcat -d takes 20 s on a Galaxy A23: the read
			// must always start from a recent time.
			for _, c := range f.calls {
				if strings.Contains(c, " logcat ") && (!strings.Contains(c, " -T ") || !strings.Contains(c, " -b main")) {
					t.Errorf("unbounded player log read: %s", c)
				}
			}
			if obs.PlayerReadAt.IsZero() {
				t.Error("PlayerReadAt not set after a successful read")
			}
		})
	}
}

// unboundUDPPort is a UDP port on loopback that nothing is listening on.
func unboundUDPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := ln.LocalAddr().(*net.UDPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func rewriteBeaconPort(t *testing.T, cmd string, port int) string {
	t.Helper()
	found := beaconCmd.FindStringSubmatchIndex(cmd)
	if found == nil {
		t.Fatalf("beacon command %q does not name a host and port", cmd)
	}
	// Group 3 is the port. FindStringSubmatchIndex stores it at 6,7.
	return cmd[:found[6]] + strconv.Itoa(port) + cmd[found[7]:]
}

// TestBeaconToUnboundPortIsNotHealthy is the case the healthy subtest
// used to miss: the command names the Mac's address on the device's
// network, but the port is one the beacon listener is not bound to.
func TestBeaconToUnboundPortIsNotHealthy(t *testing.T) {
	b, err := ListenBeacon()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	unbound := unboundUDPPort(t)
	if unbound == b.Port() {
		t.Fatal("unbound port collided with the listener")
	}
	f := &fakeAndroid{wifi: s24WiFi, deliver: true}
	host := net.ParseIP("192.168.1.217").To4()
	p := &Prober{
		Adb: func(ctx context.Context, args ...string) ([]byte, error) {
			if len(args) > 0 && strings.Contains(args[len(args)-1], "nc -u") {
				args[len(args)-1] = rewriteBeaconPort(t, args[len(args)-1], unbound)
			}
			return f.adb(ctx, args...)
		},
		Beacon:    b,
		Ping:      func(context.Context, string) bool { return true },
		HostIPFor: func(net.IP) (net.IP, bool) { return host, true },
	}
	obs := p.ProbeAndroid(context.Background(), "RFCX20VKMAR", PlayerCursor{})
	if f.beaconTo != host.String() || f.beaconPort != unbound {
		t.Fatalf("beacon command named %s:%d, want %s:%d (listener is %d)", f.beaconTo, f.beaconPort, host, unbound, b.Port())
	}
	if obs.State == StateOK && obs.Detail == "" && obs.FromDevice == DirOK {
		t.Fatal("a beacon command naming the right host and a port the listener is not bound to passed as healthy")
	}
}

func TestProbeAndroidShortCircuits(t *testing.T) {
	b, err := ListenBeacon()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	noPing := func(context.Context, string) bool { t.Error("pinged a device that should not be pinged"); return false }

	f := &fakeAndroid{wifi: "Wifi is disabled"}
	p := &Prober{Adb: f.adb, Beacon: b, Ping: noPing, HostIPFor: func(net.IP) (net.IP, bool) { return nil, true }}
	if obs := p.ProbeAndroid(context.Background(), "x", PlayerCursor{}); obs.State != StateNoWiFi {
		t.Errorf("Wi-Fi off: state %s", obs.State)
	}

	f = &fakeAndroid{wifi: s24WiFi}
	p = &Prober{Adb: f.adb, Beacon: b, Ping: noPing, HostIPFor: func(net.IP) (net.IP, bool) { return nil, false }}
	if obs := p.ProbeAndroid(context.Background(), "x", PlayerCursor{}); obs.State != StateOffLAN {
		t.Errorf("other network: state %s", obs.State)
	}

	p = &Prober{Adb: func(context.Context, ...string) ([]byte, error) { return nil, errors.New("device offline") }, Beacon: b, Ping: noPing}
	if obs := p.ProbeAndroid(context.Background(), "x", PlayerCursor{}); obs.State != StateUnknown || !strings.Contains(obs.Detail, "device offline") {
		t.Errorf("adb failure: state %s detail %q", obs.State, obs.Detail)
	}
}

func TestReconnectAndroidTogglesThenWaits(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	polls := 0
	adb := func(_ context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		cmd := args[len(args)-1]
		calls = append(calls, cmd)
		if cmd == androidWiFiCmd {
			polls++
			if polls < 2 {
				return []byte("Wifi is disabled"), nil
			}
			return []byte(s24WiFi), nil
		}
		return nil, nil
	}
	w, err := ReconnectAndroid(context.Background(), adb, "x", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if w.IP != "192.168.1.130" {
		t.Errorf("wifi after reconnect: %+v", w)
	}
	if len(calls) < 2 || calls[0] != "svc wifi disable" || calls[1] != "svc wifi enable" {
		t.Errorf("calls: %q", calls)
	}
}

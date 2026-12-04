// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package lanprobe checks whether the Mac and each USB-attached device
// can reach each other over Wi-Fi (🎯T260).
//
// A mesh node can keep stale per-client state and drop the Mac's unicast
// frames to a device while the device's own frames still reach the Mac.
// The device then looks fine from its side, ARP still resolves, and
// pigeon's LAN upgrade silently falls back to the relay. Toggling Wi-Fi
// on the device clears it.
//
// Each probe tests the two directions separately:
//
//   - Mac to device: the Mac pings the device's Wi-Fi address. This is a
//     round trip, so it also needs the device-to-Mac direction.
//   - Device to Mac: the device sends a UDP beacon to a listener here,
//     which counts its arrival and never replies.
//
// A device-side ping would not do for the second: during a one-way
// failure the Mac's echo reply is lost on the way back, so it fails
// whichever direction is broken. A beacon that arrives while the ping
// is lost is the one-way signature.
package lanprobe

import (
	"strconv"
	"strings"
	"time"
)

// States a device's LAN reachability can be in.
const (
	// StateOK: the Mac's ping is answered.
	StateOK = "ok"
	// StateOneWay: the device's beacon reaches the Mac but the Mac's
	// ping is lost. Frames from the Mac to the device are being dropped.
	StateOneWay = "one_way"
	// StateDark: neither the ping nor the beacon got through.
	StateDark = "dark"
	// StateNoWiFi: the device has no Wi-Fi connection with an address.
	StateNoWiFi = "no_wifi"
	// StateOffLAN: the device's address is not on any of the Mac's
	// directly attached networks, so the Mac cannot judge the path.
	StateOffLAN = "off_lan"
	// StateUnknown: the probe itself failed (adb error, device busy).
	StateUnknown = "unknown"
)

// Direction results.
const (
	DirOK      = "ok"
	DirLost    = "lost"
	DirUnknown = "unknown"
)

// WiFi is the device's current Wi-Fi association.
type WiFi struct {
	SSID         string `json:"ssid,omitempty"`
	BSSID        string `json:"bssid,omitempty"`
	FrequencyMHz int    `json:"frequency_mhz,omitempty"`
	Band         string `json:"band,omitempty"` // "2.4GHz", "5GHz" or "6GHz"
	RSSI         int    `json:"rssi,omitempty"` // dBm
	IP           string `json:"ip,omitempty"`
}

// PlayerPaths counts the paths spyder player sessions on the device
// took, from the player's `pigeon: session up; … path …` log line.
type PlayerPaths struct {
	// LAN is sessions that moved onto pigeon's direct LAN path.
	LAN int `json:"lan"`
	// Relay is sessions that stayed on the relay, for any reason.
	Relay int `json:"relay"`
	// LANDialFailed is the subset of Relay where the LAN dial failed:
	// the symptom of a one-way failure.
	LANDialFailed int `json:"lan_dial_failed"`
	// Last is the most recent session's path, as the player logged it.
	Last   string    `json:"last,omitempty"`
	LastAt time.Time `json:"last_at,omitzero"`
}

// Observation is one probe's raw result.
type Observation struct {
	State      string
	ToDevice   string
	FromDevice string
	HostIP     string
	WiFi       *WiFi
	Detail     string
	// PlayerSessions are player session lines logged since the last
	// probe, oldest first.
	PlayerSessions []PlayerSession
	// PlayerReadAt is when this probe read the player log; the next
	// probe reads from there. Zero when the read failed.
	PlayerReadAt time.Time
}

// PlayerCursor says which player log lines a probe should read.
type PlayerCursor struct {
	// ReadFrom is when the previous probe read the log. Zero means
	// never: read the last playerLookback.
	ReadFrom time.Time
	// LastSession is the newest session already counted; lines at or
	// before it are not counted again.
	LastSession time.Time
}

// PlayerSession is one `pigeon: session up` line from the player.
type PlayerSession struct {
	At   time.Time
	Path string // what follows "path ": "lan <addr>" or "relay: …"
}

// Status is a device's settled LAN reachability, shown on device rows.
type Status struct {
	State      string       `json:"state"`
	ToDevice   string       `json:"to_device"`
	FromDevice string       `json:"from_device"`
	HostIP     string       `json:"host_ip,omitempty"`
	WiFi       *WiFi        `json:"wifi,omitempty"`
	Detail     string       `json:"detail,omitempty"`
	Since      time.Time    `json:"since"`
	CheckedAt  time.Time    `json:"checked_at"`
	Player     *PlayerPaths `json:"player_paths,omitempty"`
}

// Classify turns the two probe results into a state and direction pair.
// pingOK is whether the Mac's ping to the device was answered;
// beaconOK is whether the device's beacon arrived.
func Classify(pingOK, beaconOK bool) (state, toDevice, fromDevice, detail string) {
	switch {
	case pingOK && beaconOK:
		return StateOK, DirOK, DirOK, ""
	case pingOK:
		// The ping's reply came back, so device-to-Mac frames do flow;
		// only the beacon was refused.
		return StateOK, DirOK, DirOK, "the device's UDP beacon did not arrive although the Mac's ping was answered; the Mac's firewall may be blocking spyder's beacon port"
	case beaconOK:
		return StateOneWay, DirLost, DirOK, "the device reaches the Mac but the Mac's frames to the device are lost; toggle the device's Wi-Fi (wifi_reconnect) to clear stale state in the access point"
	default:
		return StateDark, DirUnknown, DirLost, "neither the Mac's ping nor the device's beacon got through"
	}
}

// Band names the Wi-Fi band of a channel frequency.
func Band(mhz int) string {
	switch {
	case mhz >= 2400 && mhz < 2500:
		return "2.4GHz"
	case mhz >= 5150 && mhz < 5925:
		return "5GHz"
	case mhz >= 5925 && mhz < 7125:
		return "6GHz"
	}
	return ""
}

// invalidRSSI is WifiInfo.INVALID_RSSI.
const invalidRSSI = -127

// ParseAndroidWiFi parses the WifiInfo line of `cmd wifi status` (or the
// mWifiInfo line of `dumpsys wifi`), a comma-separated list of
// "Key: value" pairs. It returns ok=false when the output shows no
// association with an address.
func ParseAndroidWiFi(out string) (WiFi, bool) {
	var line string
	for l := range strings.SplitSeq(out, "\n") {
		l = strings.TrimSpace(l)
		if i := strings.Index(l, "WifiInfo"); i >= 0 {
			line = l[i:]
			break
		}
	}
	if line == "" {
		return WiFi{}, false
	}
	// Drop the "WifiInfo:" / "mWifiInfo" prefix up to the first key.
	if i := strings.Index(line, "SSID:"); i >= 0 {
		line = line[i:]
	}
	fields := map[string]string{}
	for part := range strings.SplitSeq(line, ", ") {
		k, v, ok := strings.Cut(part, ": ")
		if !ok {
			continue
		}
		fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	w := WiFi{
		SSID:  strings.Trim(fields["SSID"], `"`),
		BSSID: fields["BSSID"],
		IP:    strings.TrimPrefix(fields["IP"], "/"),
	}
	if v, err := strconv.Atoi(strings.TrimSuffix(fields["Frequency"], "MHz")); err == nil {
		w.FrequencyMHz = v
		w.Band = Band(v)
	}
	// -127 is Android's INVALID_RSSI: the driver has no reading.
	if v, err := strconv.Atoi(fields["RSSI"]); err == nil && v > invalidRSSI {
		w.RSSI = v
	}
	if w.SSID == "<unknown ssid>" {
		w.SSID = ""
	}
	if w.BSSID == "02:00:00:00:00:00" || w.BSSID == "<none>" || w.BSSID == "null" {
		w.BSSID = ""
	}
	if w.IP == "" || w.IP == "null" || w.IP == "0.0.0.0" {
		return w, false
	}
	if st := fields["Supplicant state"]; st != "" && st != "COMPLETED" {
		return w, false
	}
	return w, true
}

// playerSessionMarker is the player's log message for a session that is
// up, followed by the path it took (PigeonLink.cpp).
const playerSessionMarker = "pigeon: session up;"

// ParsePlayerSessions extracts session-up lines from `logcat -v epoch`
// output, keeping those strictly after the after timestamp.
func ParsePlayerSessions(out string, after time.Time) []PlayerSession {
	var sessions []PlayerSession
	for line := range strings.SplitSeq(out, "\n") {
		if !strings.Contains(line, playerSessionMarker) {
			continue
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		secs, err := strconv.ParseFloat(f[0], 64)
		if err != nil {
			continue
		}
		at := time.UnixMilli(int64(secs * 1000))
		if !at.After(after) {
			continue
		}
		i := strings.Index(line, "path ")
		if i < 0 || i < strings.Index(line, playerSessionMarker) {
			continue
		}
		sessions = append(sessions, PlayerSession{At: at, Path: strings.TrimSpace(line[i+len("path "):])})
	}
	return sessions
}

// Add counts sessions into p.
func (p *PlayerPaths) Add(sessions []PlayerSession) {
	for _, s := range sessions {
		switch {
		case strings.HasPrefix(s.Path, "lan "):
			p.LAN++
		default:
			p.Relay++
			if strings.Contains(s.Path, "LAN dial") && strings.Contains(s.Path, "failed") {
				p.LANDialFailed++
			}
		}
		if !s.At.Before(p.LastAt) {
			p.Last = s.Path
			p.LastAt = s.At
		}
	}
}

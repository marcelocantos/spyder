// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lanprobe

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/sever"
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

// WiFiBounce turns a device's Wi-Fi off and on. adb may be running over
// the very Wi-Fi it turns off, so it is a sever.Action: it runs detached on
// the device, acknowledges before it begins, journals what it saw the radio
// do, and is finished by a watchdog if its worker stops.
//
// `svc wifi` exits 0 when the Wi-Fi service declines, so neither step is
// believed: off and on are journalled only once the Wi-Fi service says so,
// in the words of `cmd wifi status` or of `dumpsys wifi`. Anything else it
// answers, or no answer, is unknown, and unknown is neither: the guard
// refuses a device whose Wi-Fi state it cannot read, and a state that stops
// being readable part way is journalled as a failure, never as on.
//
// Android turns wireless debugging off when Wi-Fi drops. Where it was on,
// the script asks for it again, once, after the device has rejoined a
// network: Android turns it back off by itself on a network it does not
// always allow, and the owner may turn it off afterwards, and neither is
// overridden. It counts as on when the setting says so or adbd reports a
// wireless port: a Samsung has been seen reading 0 with adb connected over
// Wi-Fi.
//
// With USB debugging off, wireless debugging is the only thing keeping adbd
// alive. Android stops adbd, and every process it started, when Wi-Fi
// drops, and that would stop this script with the Wi-Fi off. The guard
// refuses then.
var WiFiBounce = sever.Action{
	Name: "wifi-bounce",
	Guard: `if [ "$(settings get global adb_enabled 2>/dev/null)" != 1 ]; then
  echo "spyder-refused USB debugging is off, so adbd runs only for wireless debugging and stops when Wi-Fi drops, taking with it the script that turns Wi-Fi back on; Wi-Fi was not touched"
  exit 0
fi
if [ "$(wifi_state)" = unknown ]; then
  echo "spyder-refused the device does not say whether its Wi-Fi is on, so turning it back on could not be confirmed; Wi-Fi was not touched"
  exit 0
fi`,
	Helpers: `wifi_state() {
  case "$(cmd wifi status 2>/dev/null)" in
  *"Wifi is enabled"*) echo on; return ;;
  *"Wifi is disabled"*) echo off; return ;;
  esac
  case "$(dumpsys wifi 2>/dev/null | grep -m 1 '^Wi-Fi is ')" in
  "Wi-Fi is enabled"*) echo on ;;
  "Wi-Fi is disabled"*) echo off ;;
  *) echo unknown ;;
  esac
}
adb_wifi_port() { dumpsys adb 2>/dev/null | grep -q "tls_port=[1-9]"; }
adb_wifi_on() { [ "$(settings get global adb_wifi_enabled 2>/dev/null)" = 1 ] || adb_wifi_port; }`,
	Prepare: `if adb_wifi_on; then say 'adbwifi 1'; else say 'adbwifi 0'; fi`,
	Act: `out=$(svc wifi disable 2>&1 | tr '\n' ' ')
i=0
until [ "$(wifi_state)" = off ]; do
  i=$((i+1))
  if [ $i -ge 10 ]; then say "failed: Wi-Fi was not seen to turn off; the device last said $(wifi_state) ($out)"; return 1; fi
  sleep 0.5
done
say "off $(now)"
sleep 2`,
	Restore: `if ! has '^off ' && ! has '^on ' && ! has '^failed'; then
  # The worker stopped before it wrote down what the radio did.
  if [ "$(wifi_state)" = off ]; then say "off $(now)"; else say 'failed: the script stopped before Wi-Fi was seen off'; fi
fi
if ! has '^on '; then
  i=0
  while :; do
    out=$(svc wifi enable 2>&1 | tr '\n' ' ')
    sleep 1
    [ "$(wifi_state)" = on ] && break
    i=$((i+1))
    if [ $i -ge 30 ]; then say "failed: Wi-Fi was not seen on after $i tries to turn it on; the device last said $(wifi_state) ($out)"; return 1; fi
  done
  say "on $(now)"
fi
has '^adbwifi 1$' || return 0
has '^adbwifi-' && return 0
i=0
until cmd wifi status 2>/dev/null | grep -q 'Wifi is connected'; do
  i=$((i+1))
  if [ $i -ge 40 ]; then say 'adbwifi-skipped: Wi-Fi joined no network within 40 s, so wireless debugging was left off'; return 0; fi
  sleep 1
done
sleep 1
if adb_wifi_on; then say 'adbwifi-kept'; return 0; fi
say 'adbwifi-asked'
settings put global adb_wifi_enabled 1
i=0
while [ $i -lt 8 ]; do
  i=$((i+1))
  sleep 1
  if adb_wifi_port; then say 'adbwifi-restored'; return 0; fi
done
if [ "$(settings get global adb_wifi_enabled 2>/dev/null)" = 1 ]; then
  say 'adbwifi-restored'
else
  say 'adbwifi-declined: Android turned wireless debugging back off (it does not always allow it on this network); it was asked once'
fi`,
	Limit: 100,
}

// pollTimeout bounds one read, so a dead link cannot use up the wait.
const pollTimeout = 5 * time.Second

// Link is the way to one device: Read for commands that change nothing,
// Submit for the one that does. Submit's notSent says the command never
// left the Mac.
type Link struct {
	Read   Adb
	Submit func(ctx context.Context, serial, script string) (stdout []byte, notSent bool, err error)
}

// Reconnect is what a Wi-Fi bounce did. Outcome is the radio's: completed
// means the device saw its Wi-Fi off and then on. WiFi is the connection it
// came back with, empty when that was not read. Error says what is not
// known or did not work; a completed bounce can carry one (no network
// joined in time).
type Reconnect struct {
	WiFi    WiFi          `json:"wifi"`
	Outcome sever.Outcome `json:"outcome"`
	// Journal is what the device wrote down, as far as it was read.
	Journal []string `json:"journal,omitempty"`
	// DeviceStartedS and DeviceOnS are the device's own clock, in seconds,
	// when it acknowledged and when it saw Wi-Fi on again. DeviceOnS is set
	// only from the device's own journal line for this run. DeviceOnMS is
	// the same moment in milliseconds, set only where the device's clock
	// gave fractions of a second. A reading the device stamps later than
	// DeviceOnMS, or in a later whole second than DeviceOnS where there is
	// no DeviceOnMS, is of the connection after the bounce; one in the same
	// second may be of the connection before it.
	DeviceStartedS int64  `json:"device_started_s,omitempty"`
	DeviceOnS      int64  `json:"device_on_s,omitempty"`
	DeviceOnMS     int64  `json:"device_on_ms,omitempty"`
	Error          string `json:"error,omitempty"`
	// Note is what became of wireless debugging when it did not come back.
	Note string `json:"note,omitempty"`
}

// newNonce marks one run.
func newNonce() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ReconnectAndroid toggles the device's Wi-Fi off and on and waits up to
// wait for the device to say it did and to have an address again.
func ReconnectAndroid(ctx context.Context, link Link, serial string, wait time.Duration) Reconnect {
	return reconnectAndroid(ctx, link, serial, wait, sever.DeviceDir)
}

func reconnectAndroid(ctx context.Context, link Link, serial string, wait time.Duration, dir string) Reconnect {
	nonce := newNonce()
	script, err := WiFiBounce.Script(dir, nonce)
	if err != nil {
		return Reconnect{Outcome: sever.Refused, Error: err.Error()}
	}
	stdout, notSent, err := link.Submit(ctx, serial, script)
	launch := sever.ReadLaunch(string(stdout), nonce, err, notSent)
	r := Reconnect{Outcome: launch.Outcome, DeviceStartedS: launch.DeviceTime}
	if launch.Outcome == sever.Refused {
		r.Error = launch.Reason
		return r
	}

	read := sever.JournalCmd(dir, WiFiBounce.Name, nonce) + "; echo; echo spyder-wifi; " + androidWiFiCmd + "; :"
	// The read ends with ":" so that it is judged by what it printed: the
	// status command exits 1 on a device that says nothing of its Wi-Fi,
	// and that would hide the journal read before it.
	deadline := time.Now().Add(wait)
	var lost error  // the latest read's failure to reach the device
	var joined bool // the latest read showed a connection with an address
	var journal sever.Journal
	for {
		pctx, cancel := context.WithTimeout(ctx, pollTimeout)
		out, err := link.Read(pctx, "-s", serial, "shell", read)
		cancel()
		lost = err
		if err == nil {
			head, status, _ := strings.Cut(string(out), "spyder-wifi")
			j, ours := sever.ReadJournal(head, nonce)
			if ours {
				journal, r.Journal = j, j.Lines
				if r.Outcome == sever.Uncertain {
					r.Outcome = sever.Started
				}
			}
			// Only the run's own words that it stopped before touching
			// anything make a lost answer a refusal. A journal that is not
			// there yet says nothing: the launcher may still be starting.
			if j.Has("abandoned") || j.Has("refused") {
				r.Outcome = sever.Refused
				r.Error = "the device was reached afterwards and its own record says the bounce stopped before it touched anything: " + launch.Reason
				if why := j.Text("refused"); why != "" {
					r.Error = why
				}
				return r
			}
			r.WiFi, joined = WiFi{}, false
			if j.Has("on") || j.Has("failed") {
				// Before then the connection is the one being turned off.
				r.WiFi, joined = ParseAndroidWiFi(status)
			}
			if j.Has("done") && (joined || j.Has("failed")) {
				break
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			lost = ctx.Err()
			deadline = time.Now()
		}
	}

	if ms, exact, ok := journal.Stamp("on"); ok {
		r.DeviceOnS = ms / 1000
		if exact {
			r.DeviceOnMS = ms
		}
	}
	switch {
	case journal.Has("failed"):
		r.Outcome, r.Error = sever.Failed, journal.Text("failed")
	case journal.Has("off") && journal.Has("on"):
		r.Outcome = sever.Completed
		if !joined {
			r.Error = "Wi-Fi was turned off and on and joined no network within " + wait.String()
		}
	case lost != nil && r.Outcome == sever.Uncertain:
		r.Error = fmt.Sprintf("%s, and adb did not reach the device within %s to find out: the bounce may be running (the device turns Wi-Fi back on by itself): %s",
			launch.Reason, wait, firstLine(lost.Error()))
	case r.Outcome == sever.Uncertain:
		r.Error = fmt.Sprintf("%s, and the device showed no record of this bounce within %s: it may not have begun, or may begin late "+
			"(the device turns Wi-Fi back on by itself)", launch.Reason, wait)
	case lost != nil:
		r.Error = fmt.Sprintf("the bounce began, and adb did not reach the device again within %s, so its Wi-Fi state is unknown "+
			"(the device turns Wi-Fi back on by itself): %s", wait, firstLine(lost.Error()))
	default:
		r.Error = fmt.Sprintf("the bounce began and the device had not seen its Wi-Fi off and on again within %s", wait)
	}
	for _, word := range []string{"adbwifi-declined", "adbwifi-skipped"} {
		if journal.Has(word) {
			r.Note = journal.Text(word)
		}
	}
	return r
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

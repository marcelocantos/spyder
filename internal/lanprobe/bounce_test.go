// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lanprobe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/sever"
)

// fakePhone is an Android device as far as the bounce script can tell. The
// script itself is the real one, run by this Mac's sh: svc, cmd, settings
// and dumpsys are stand-ins that keep the phone's state in files, so a test
// decides how the phone behaves and reads what was done to it.
//
// Files in state: wifi (on|off), adb_enabled, adb_wifi_enabled, port (the
// wireless debugging port, 0 for none), calls (every svc and settings put).
// A test sets: enable-declines (how many times `svc wifi enable` exits 0
// and does nothing; -1 for always), disable-declines (the same for
// disable, always), kill-on-disable (the worker is killed once Wi-Fi is
// off), untrusted (Android turns wireless debugging back off when asked),
// cmd-silent and dumpsys-silent (`cmd wifi status` and `dumpsys wifi` do
// not say whether Wi-Fi is on), silent-on-enable (both stop saying once
// `svc wifi enable` is asked), slow-start (a detached process takes a
// while to begin), no-nanos (date gives whole seconds only).
type fakePhone struct {
	t           *testing.T
	state, data string
	path        string
	// wirelessOnly: adb runs over wireless debugging alone, so nothing
	// reaches the phone while its port is closed.
	wirelessOnly bool
	// replyLost: the launch reaches the phone and its answer does not
	// come back. unsent: it never reaches the phone.
	replyLost, unsent bool
	// dead: adb reaches nothing.
	dead bool
}

const fakeBin = `
write() { printf '%s\n' "$2" > "$FAKE/$1"; }
case "$(basename "$0")" in
svc)
  echo "svc $*" >> "$FAKE/calls"
  case "$2" in
  disable)
    [ -e "$FAKE/disable-declines" ] && exit 0
    write wifi off; write adb_wifi_enabled 0; write port 0
    if [ -e "$FAKE/kill-on-disable" ]; then
      r="$DATA/spyder-sever-wifi-bounce"
      [ -e "$r/pids" ] || r="$r/run-$(readlink "$r/claim")"
      kill -9 "$(head -1 "$r/pids")"
    fi
    ;;
  enable)
    if [ -e "$FAKE/silent-on-enable" ]; then : > "$FAKE/cmd-silent"; : > "$FAKE/dumpsys-silent"; fi
    n=$(cat "$FAKE/enable-declines" 2>/dev/null || echo 0)
    if [ "$n" != 0 ]; then
      [ "$n" -gt 0 ] && write enable-declines $((n-1))
      exit 0
    fi
    write wifi on
    ;;
  esac ;;
cmd)
  if [ -e "$FAKE/cmd-silent" ]; then echo "Unknown command: status"; exit 0; fi
  if [ "$(cat "$FAKE/wifi")" = on ]; then
    echo "Wifi is enabled"; echo 'Wifi is connected to "ORBI95"'
    echo 'WifiInfo: SSID: "ORBI95", BSSID: 28:94:01:38:74:7e, IP: /192.168.1.130, Supplicant state: COMPLETED, RSSI: -44, Frequency: 5180MHz'
  else
    echo "Wifi is disabled"
  fi ;;
settings)
  case "$1" in
  get) cat "$FAKE/$3" 2>/dev/null || echo null ;;
  put)
    echo "settings put $3 $4" >> "$FAKE/calls"
    if [ "$3" = adb_wifi_enabled ] && [ "$4" = 1 ] && [ -e "$FAKE/untrusted" ]; then exit 0; fi
    write "$3" "$4"
    [ "$3" = adb_wifi_enabled ] && write port "$(( $4 * 40001 ))"
    ;;
  esac ;;
dumpsys)
  case "$1" in
  wifi)
    [ -e "$FAKE/dumpsys-silent" ] && exit 0
    if [ "$(cat "$FAKE/wifi")" = on ]; then echo "Wi-Fi is enabled"; else echo "Wi-Fi is disabled"; fi
    echo "Stay-awake conditions: 0" ;;
  *) echo "      tls_port=$(cat "$FAKE/port")" ;;
  esac ;;
setsid)
  [ -e "$FAKE/slow-start" ] && /bin/sleep 0.4
  exec "$@" ;;
date)
  if [ "$1" = +%s%N ]; then
    if [ -e "$FAKE/no-nanos" ]; then echo "$(/bin/date +%s)N"; else echo "$(/bin/date +%s)250000000"; fi
    exit 0
  fi
  exec /bin/date "$@" ;;
sleep) exec /bin/sleep "$(echo "$1 * 0.03" | /usr/bin/bc -l)" ;;
esac
exit 0
`

func newFakePhone(t *testing.T) *fakePhone {
	t.Helper()
	root := t.TempDir()
	f := &fakePhone{t: t, state: filepath.Join(root, "state"), data: filepath.Join(root, "data"), path: filepath.Join(root, "bin")}
	for _, d := range []string{f.state, f.data, f.path} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tool := filepath.Join(f.path, "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"+fakeBin), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"svc", "cmd", "settings", "dumpsys", "setsid", "sleep", "date"} {
		if err := os.Symlink(tool, filepath.Join(f.path, name)); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{"wifi": "on", "adb_enabled": "1", "adb_wifi_enabled": "0", "port": "0", "calls": ""} {
		f.set(k, v)
	}
	// The script's processes outlive the command that started them. They
	// are gone before the directory they write in.
	t.Cleanup(func() { f.settle(10 * time.Second) })
	return f
}

func (f *fakePhone) set(key, value string) {
	f.t.Helper()
	if value != "" {
		value += "\n"
	}
	if err := os.WriteFile(filepath.Join(f.state, key), []byte(value), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakePhone) get(key string) string {
	b, _ := os.ReadFile(filepath.Join(f.state, key))
	return strings.TrimSpace(string(b))
}

// asked counts how many times the script ran a command beginning prefix.
func (f *fakePhone) asked(prefix string) int {
	n := 0
	for line := range strings.SplitSeq(f.get("calls"), "\n") {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

func (f *fakePhone) wireless() {
	f.wirelessOnly = true
	f.set("adb_wifi_enabled", "1")
	f.set("port", "40001")
}

func (f *fakePhone) root() string { return filepath.Join(f.data, "spyder-sever-wifi-bounce") }

// journal is the journal of the run that holds the device.
func (f *fakePhone) journal() string {
	dir := f.root()
	if nonce, err := os.Readlink(filepath.Join(dir, "claim")); err == nil {
		dir = filepath.Join(dir, "run-"+nonce)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "journal"))
	return string(b)
}

// pidFiles lists every run's record of its processes.
func (f *fakePhone) pidFiles() []string {
	files := []string{filepath.Join(f.root(), "pids")}
	for _, pattern := range []string{"run-*", "old-*"} {
		more, _ := filepath.Glob(filepath.Join(f.root(), pattern, "pids"))
		files = append(files, more...)
	}
	return files
}

// running lists the script's processes that are still alive.
func (f *fakePhone) running() []int {
	var live []int
	for _, file := range f.pidFiles() {
		b, _ := os.ReadFile(file)
		for field := range strings.FieldsSeq(string(b)) {
			if pid, err := strconv.Atoi(field); err == nil && pid != os.Getpid() && syscall.Kill(pid, 0) == nil {
				live = append(live, pid)
			}
		}
	}
	return live
}

// settle waits for the script's processes to end, and reports whether they
// did.
func (f *fakePhone) settle(limit time.Duration) bool {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(f.running()) == 0 {
			return true
		}
	}
	for _, pid := range f.running() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	return false
}

func (f *fakePhone) sh(ctx context.Context, script string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Env = []string{"PATH=" + f.path + ":/usr/bin:/bin", "FAKE=" + f.state, "DATA=" + f.data}
	return cmd.Output()
}

func (f *fakePhone) reachable() bool {
	return !f.dead && (!f.wirelessOnly || (f.get("wifi") == "on" && f.get("port") != "0"))
}

func (f *fakePhone) link() Link {
	return Link{
		Read: func(ctx context.Context, args ...string) ([]byte, error) {
			if !f.reachable() {
				return nil, errors.New("error: closed")
			}
			return f.sh(ctx, args[len(args)-1])
		},
		Submit: func(ctx context.Context, _, script string) ([]byte, bool, error) {
			if f.unsent {
				return nil, true, errors.New("the device is reserved")
			}
			if !f.reachable() {
				return nil, false, errors.New("adb: device offline")
			}
			out, err := f.sh(ctx, script)
			if f.replyLost {
				return nil, false, errors.New("error: closed")
			}
			return out, false, err
		},
	}
}

func (f *fakePhone) bounce(wait time.Duration) Reconnect {
	return reconnectAndroid(context.Background(), f.link(), "x", wait, f.data)
}

// The device says what its radio did, and only that counts.
func TestWiFiBounceCompletes(t *testing.T) {
	for name, wireless := range map[string]bool{"usb": false, "wireless only": true} {
		t.Run(name, func(t *testing.T) {
			f := newFakePhone(t)
			if wireless {
				f.wireless()
			}
			r := f.bounce(20 * time.Second)
			if r.Outcome != sever.Completed || r.Error != "" || r.WiFi.IP != "192.168.1.130" || r.DeviceStartedS == 0 || r.DeviceOnS < r.DeviceStartedS {
				t.Fatalf("%+v\njournal:\n%s", r, f.journal())
			}
			// The device's clock gave fractions of a second, and they
			// are kept.
			if r.DeviceOnMS/1000 != r.DeviceOnS || r.DeviceOnMS%1000 != 250 {
				t.Fatalf("on at %d s, %d ms\njournal:\n%s", r.DeviceOnS, r.DeviceOnMS, f.journal())
			}
			if f.get("wifi") != "on" || f.asked("svc wifi disable") != 1 {
				t.Fatalf("Wi-Fi %s after %q", f.get("wifi"), f.get("calls"))
			}
			if want := map[bool]int{false: 0, true: 1}[wireless]; f.asked("settings put adb_wifi_enabled") != want {
				t.Fatalf("wireless debugging asked for %d times, want %d: %q", f.asked("settings put adb_wifi_enabled"), want, f.get("calls"))
			}
			if wireless && f.get("port") == "0" {
				t.Fatal("wireless debugging was left off")
			}
		})
	}
}

// `svc wifi enable` exits 0 when the Wi-Fi service declines (finding 1).
func TestWiFiBounceDoesNotBelieveSvcExitStatus(t *testing.T) {
	f := newFakePhone(t)
	f.set("enable-declines", "3")
	if r := f.bounce(20 * time.Second); r.Outcome != sever.Completed || f.get("wifi") != "on" || f.asked("svc wifi enable") != 4 {
		t.Fatalf("declined three times: %+v, Wi-Fi %s, %q", r, f.get("wifi"), f.get("calls"))
	}

	f = newFakePhone(t)
	f.set("enable-declines", "-1")
	r := f.bounce(30 * time.Second)
	if r.Outcome != sever.Failed || !strings.Contains(r.Error, "not seen on after 30 tries") || f.asked("svc wifi enable") != 30 {
		t.Fatalf("declined for good: %+v, %d tries\njournal:\n%s", r, f.asked("svc wifi enable"), f.journal())
	}

	// The same of turning it off: a radio that never went off was not
	// bounced, whatever connection the first read shows (finding 3).
	f = newFakePhone(t)
	f.set("disable-declines", "1")
	if r := f.bounce(20 * time.Second); r.Outcome != sever.Failed || !strings.Contains(r.Error, "not seen to turn off") {
		t.Fatalf("a radio that stayed on: %+v\njournal:\n%s", r, f.journal())
	}
}

// The worker is killed with the Wi-Fi off: the watchdog it started first
// turns it on again, and wireless debugging with it (finding 1).
func TestWiFiBounceSurvivesItsWorkerDying(t *testing.T) {
	f := newFakePhone(t)
	f.wireless()
	f.set("kill-on-disable", "1")
	r := f.bounce(20 * time.Second)
	if f.get("wifi") != "on" || f.get("port") == "0" {
		t.Fatalf("Wi-Fi %s, wireless debugging port %s: %+v\njournal:\n%s", f.get("wifi"), f.get("port"), r, f.journal())
	}
	if r.Outcome != sever.Completed || !strings.Contains(f.journal(), "watchdog: the worker stopped") {
		t.Fatalf("%+v\njournal:\n%s", r, f.journal())
	}
}

// Wireless debugging is asked for once. What the owner or Android does
// with it afterwards stands (finding 2).
func TestWiFiBounceAsksForWirelessDebuggingOnce(t *testing.T) {
	f := newFakePhone(t)
	f.wireless()
	if r := f.bounce(20 * time.Second); r.Outcome != sever.Completed {
		t.Fatalf("%+v", r)
	}
	if !f.settle(10 * time.Second) {
		t.Fatal("the script was still running after it wrote done")
	}
	// The owner turns it off after it came back.
	f.set("adb_wifi_enabled", "0")
	f.set("port", "0")
	time.Sleep(300 * time.Millisecond) // ten of the script's seconds
	if f.get("adb_wifi_enabled") != "0" || f.asked("settings put adb_wifi_enabled") != 1 {
		t.Fatalf("the owner's choice was overridden: %q", f.get("calls"))
	}

	// Android declines on a network it does not always allow.
	f = newFakePhone(t)
	f.wireless()
	f.set("untrusted", "1")
	f.wirelessOnly = false // a cable is in too, so the journal is read
	r := f.bounce(20 * time.Second)
	if r.Outcome != sever.Completed || !strings.Contains(r.Note, "it was asked once") || f.asked("settings put adb_wifi_enabled") != 1 {
		t.Fatalf("declined: %+v, asked %d times\njournal:\n%s", r, f.asked("settings put adb_wifi_enabled"), f.journal())
	}
}

// Whether the bounce began is known from the device's acknowledgement, or
// from its journal, and is otherwise called unknown (finding 3).
func TestWiFiBounceTellsRefusedFromUnknown(t *testing.T) {
	// USB debugging off: refused on the device, with the reason.
	f := newFakePhone(t)
	f.set("adb_enabled", "0")
	if r := f.bounce(5 * time.Second); r.Outcome != sever.Refused || !strings.Contains(r.Error, "USB debugging is off") || f.get("calls") != "" {
		t.Fatalf("USB debugging off: %+v, %q", r, f.get("calls"))
	}

	// Never sent, and adb's own refusal to open the device.
	f = newFakePhone(t)
	f.unsent = true
	if r := f.bounce(5 * time.Second); r.Outcome != sever.Refused || f.get("calls") != "" {
		t.Fatalf("not sent: %+v", r)
	}
	f = newFakePhone(t)
	f.dead = true
	if r := f.bounce(5 * time.Second); r.Outcome != sever.Refused || !strings.Contains(r.Error, "device offline") {
		t.Fatalf("offline: %+v", r)
	}

	// The answer is lost and the phone is not reached again: unknown, and
	// the bounce ran.
	f = newFakePhone(t)
	f.replyLost = true
	link := f.link()
	submit := link.Submit
	link.Submit = func(ctx context.Context, serial, script string) ([]byte, bool, error) {
		defer func() { f.dead = true }()
		return submit(ctx, serial, script)
	}
	r := reconnectAndroid(context.Background(), link, "x", 2*time.Second, f.data)
	if r.Outcome != sever.Uncertain || !strings.Contains(r.Error, "may be running") {
		t.Fatalf("answer lost, phone away: %+v", r)
	}
	if !f.settle(10*time.Second) || f.get("wifi") != "on" || f.asked("svc wifi disable") != 1 {
		t.Fatalf("Wi-Fi %s after %q", f.get("wifi"), f.get("calls"))
	}

	// The answer is lost and the phone is reached over USB: its journal
	// says the bounce ran.
	f = newFakePhone(t)
	f.replyLost = true
	if r := f.bounce(20 * time.Second); r.Outcome != sever.Completed || r.Error != "" {
		t.Fatalf("answer lost, phone on USB: %+v", r)
	}

	// The answer is lost because the launch never ran: the phone is
	// reached and has no journal of it. That is not the device refusing:
	// nothing on it said so, and a launcher that is only late looks the
	// same.
	f = newFakePhone(t)
	link = f.link()
	link.Submit = func(context.Context, string, string) ([]byte, bool, error) {
		return nil, false, errors.New("error: closed")
	}
	r = reconnectAndroid(context.Background(), link, "x", time.Second, f.data)
	if r.Outcome != sever.Uncertain || !strings.Contains(r.Error, "may not have begun") || f.get("calls") != "" {
		t.Fatalf("launch never ran: %+v, %q", r, f.get("calls"))
	}

	// One bounce at a time on a device.
	f = newFakePhone(t)
	f.set("enable-declines", "-1") // keeps the first one busy
	first := make(chan Reconnect)
	go func() { first <- f.bounce(30 * time.Second) }()
	for f.asked("svc wifi disable") == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if r := f.bounce(5 * time.Second); r.Outcome != sever.Refused || !strings.Contains(r.Error, "still running") || f.asked("svc wifi disable") != 1 {
		t.Fatalf("a second bounce during the first: %+v", r)
	}
	f.set("enable-declines", "0")
	if r := <-first; r.Outcome != sever.Completed {
		t.Fatalf("the first bounce: %+v", r)
	}
}

// Only what the Wi-Fi service says counts as on or off. A device that
// stops saying is not taken to have its Wi-Fi on (round 3, finding 1).
func TestWiFiBounceUnknownStateIsNotOn(t *testing.T) {
	// The device turns its Wi-Fi off, declines to turn it on, and from
	// then on does not say which it is.
	f := newFakePhone(t)
	f.set("enable-declines", "-1")
	f.set("silent-on-enable", "1")
	r := f.bounce(30 * time.Second)
	if r.Outcome != sever.Failed || r.DeviceOnS != 0 || r.DeviceOnMS != 0 || strings.Contains(f.journal(), "\non ") ||
		!strings.Contains(r.Error, "not seen on") || !strings.Contains(r.Error, "last said unknown") {
		t.Fatalf("Wi-Fi is %s and the device stopped saying so: %+v\njournal:\n%s", f.get("wifi"), r, f.journal())
	}

	// It never says: refused before anything is touched.
	f = newFakePhone(t)
	f.set("cmd-silent", "1")
	f.set("dumpsys-silent", "1")
	if r := f.bounce(5 * time.Second); r.Outcome != sever.Refused || !strings.Contains(r.Error, "does not say whether its Wi-Fi is on") || f.get("calls") != "" {
		t.Fatalf("a device that never says: %+v, %q", r, f.get("calls"))
	}

	// `cmd wifi status` does not say and `dumpsys wifi` does: that is the
	// Wi-Fi service's word too.
	f = newFakePhone(t)
	f.set("cmd-silent", "1")
	r = f.bounce(20 * time.Second)
	if !strings.Contains(f.journal(), "\noff ") || !strings.Contains(f.journal(), "\non ") || r.DeviceOnS == 0 || f.get("wifi") != "on" {
		t.Fatalf("a device that says through dumpsys: %+v\njournal:\n%s", r, f.journal())
	}
}

// Two launches that start together: one of them holds the device and the
// other is refused, whichever gets there first, and the one that runs keeps
// its script and its journal (round 3, finding 2).
func TestWiFiBounceLaunchedTwiceAtOnce(t *testing.T) {
	// The second arrives while the first has made its directory and its
	// worker has not begun.
	f := newFakePhone(t)
	f.set("slow-start", "1")
	results := make(chan Reconnect, 2)
	go func() { results <- f.bounce(30 * time.Second) }()
	for {
		if made, _ := filepath.Glob(filepath.Join(f.root(), "*")); len(made) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	go func() { results <- f.bounce(30 * time.Second) }()
	countOutcomes(t, f, []Reconnect{<-results, <-results})

	// Eight at the same moment.
	f = newFakePhone(t)
	const n = 8
	many := make(chan Reconnect, n)
	start := make(chan struct{})
	for range n {
		go func() {
			<-start
			many <- f.bounce(30 * time.Second)
		}()
	}
	close(start)
	var all []Reconnect
	for range n {
		all = append(all, <-many)
	}
	countOutcomes(t, f, all)
}

// countOutcomes checks that one of rs ran to the end, that every other was
// refused, and that the phone was bounced once.
func countOutcomes(t *testing.T, f *fakePhone, rs []Reconnect) {
	t.Helper()
	var completed, refused int
	for _, r := range rs {
		switch r.Outcome {
		case sever.Completed:
			completed++
		case sever.Refused:
			refused++
		}
	}
	if completed != 1 || refused != len(rs)-1 {
		t.Errorf("%d completed and %d refused of %d:", completed, refused, len(rs))
		for _, r := range rs {
			t.Errorf("  %s %s %q", r.Outcome, r.Error, r.Journal)
		}
	}
	if !f.settle(10 * time.Second) {
		t.Error("a script was still running")
	}
	if f.get("wifi") != "on" || f.asked("svc wifi disable") != 1 || !strings.HasSuffix(f.journal(), "\ndone\n") {
		t.Errorf("Wi-Fi %s after %q\njournal:\n%s", f.get("wifi"), f.get("calls"), f.journal())
	}
}

// A process number the last run wrote down, now some other process's, is
// not that run still going (round 3, finding 2).
func TestWiFiBounceIsNotHeldByARecycledProcessNumber(t *testing.T) {
	// The launcher learns what a process is from /proc on a device and
	// from ps here. Where neither answers it keeps a launch out for as
	// long as the number is anyone's, which is the safe side and not what
	// this test is of.
	if err := exec.Command("/bin/ps", "-o", "args=", "-p", strconv.Itoa(os.Getpid())).Run(); err != nil {
		t.Skipf("ps does not run here (%v), so the launcher cannot tell whose a process is", err)
	}
	f := newFakePhone(t)
	if r := f.bounce(20 * time.Second); r.Outcome != sever.Completed {
		t.Fatalf("%+v", r)
	}
	if !f.settle(10 * time.Second) {
		t.Fatal("the script was still running after it wrote done")
	}
	var wrote bool
	for _, file := range f.pidFiles() {
		if _, err := os.Stat(file); err == nil {
			// This test's own process: alive, and no part of that run.
			if err := os.WriteFile(file, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			wrote = true
		}
	}
	if !wrote {
		t.Fatal("the finished run left no record of its processes")
	}
	if r := f.bounce(20 * time.Second); r.Outcome != sever.Completed || f.asked("svc wifi disable") != 2 {
		t.Fatalf("after a run whose process number was reused: %+v", r)
	}
}

// A launch whose answer is lost and whose launcher is slow to start has not
// been refused: the device never said so (round 3, finding 3).
func TestWiFiBounceLateLauncherIsNotARefusal(t *testing.T) {
	f := newFakePhone(t)
	link := f.link()
	submit := link.Submit
	ran := make(chan struct{})
	link.Submit = func(ctx context.Context, serial, script string) ([]byte, bool, error) {
		go func() {
			defer close(ran)
			time.Sleep(lateLauncher)
			_, _, _ = submit(context.Background(), serial, script)
		}()
		return nil, false, errors.New("error: closed")
	}
	r := reconnectAndroid(context.Background(), link, "x", 20*time.Second, f.data)
	<-ran
	if r.Outcome != sever.Completed || f.asked("svc wifi disable") != 1 {
		t.Fatalf("a launcher that began late: %+v\njournal:\n%s", r, f.journal())
	}
}

// lateLauncher is how long the late launcher takes to begin.
const lateLauncher = 1500 * time.Millisecond

// The device's clock is kept to the millisecond where it gives one, and a
// whole second is not passed off as one.
func TestJournalStamp(t *testing.T) {
	j, ours := sever.ReadJournal("armed abc\noff 1798600002.980\non 1798600005.007\ndone\n", "abc")
	if ms, exact, ok := j.Stamp("on"); !ours || !ok || !exact || ms != 1798600005007 {
		t.Errorf("with milliseconds: %d %v %v", ms, exact, ok)
	}
	j, _ = sever.ReadJournal("armed abc\non 1798600005\n", "abc")
	if ms, exact, ok := j.Stamp("on"); !ok || exact || ms != 1798600005000 {
		t.Errorf("whole seconds: %d %v %v", ms, exact, ok)
	}
	if _, _, ok := j.Stamp("off"); ok {
		t.Error("a line that is not there has a time")
	}

	f := newFakePhone(t)
	f.set("no-nanos", "1")
	if r := f.bounce(20 * time.Second); r.Outcome != sever.Completed || r.DeviceOnS == 0 || r.DeviceOnMS != 0 {
		t.Fatalf("a device whose clock gives whole seconds: %+v\njournal:\n%s", r, f.journal())
	}
}

func TestReadLaunch(t *testing.T) {
	closed := errors.New("error: closed")
	for _, c := range []struct {
		stdout  string
		err     error
		notSent bool
		want    sever.Outcome
	}{
		{"spyder-ack abc 1798608586\n", nil, false, sever.Started},
		{"spyder-ack abc 1798608586\n", closed, false, sever.Started},
		{"spyder-ack other 1798608586\n", nil, false, sever.Uncertain},
		{"spyder-refused USB debugging is off\n", nil, false, sever.Refused},
		{"", nil, false, sever.Uncertain},
		{"", closed, false, sever.Uncertain},
		{"", closed, true, sever.Refused},
		{"", errors.New("exit status 1: adb: device 'RFCX20VKMAR' not found"), false, sever.Refused},
	} {
		if got := sever.ReadLaunch(c.stdout, "abc", c.err, c.notSent); got.Outcome != c.want {
			t.Errorf("%q, %v, %v: %+v, want %s", c.stdout, c.err, c.notSent, got, c.want)
		}
	}
	if got := sever.ReadLaunch("spyder-ack abc 1798608586\n", "abc", nil, false); got.DeviceTime != 1798608586 {
		t.Errorf("device time %d", got.DeviceTime)
	}
}

// The script is handed to the device's sh, and unsafe names never reach rm.
func TestSeverScriptParses(t *testing.T) {
	script, err := WiFiBounce.Script(sever.DeviceDir, "abc123")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, c := range [][2]string{{"/data/local/../x", "abc"}, {"relative", "abc"}, {"/tmp/a b", "abc"}, {"/tmp", "a;b"}, {"/tmp/$HOME", "abc"}} {
		if _, err := WiFiBounce.Script(c[0], c[1]); err == nil {
			t.Errorf("accepted directory %q, nonce %q", c[0], c[1])
		}
	}
}

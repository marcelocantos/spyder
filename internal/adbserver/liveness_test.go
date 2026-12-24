// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/boundedexec"
	"github.com/marcelocantos/spyder/internal/inventory"
)

// The installed adb honours the variable: its server's connection to a
// network device carries no keepalive, and by default it does. The server
// is private: its own port and HOME, no USB devices, and only a loopback
// "phone".
func TestKeepaliveOffReachesTheRealServer(t *testing.T) {
	adb, err := exec.LookPath("adb")
	if err != nil {
		t.Skip("no adb")
	}
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("no lsof")
	}
	lsof := func(t *testing.T, args ...string) string {
		out, _ := boundedexec.Output(t.Context(), 10*time.Second, "lsof", args...)
		return strings.TrimSpace(string(out))
	}
	// startServer returns once the server this test started is the one
	// listening, taking another port if something else took the first.
	startServer := func(t *testing.T) int {
		for range 5 {
			free, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := strconv.Itoa(free.Addr().(*net.TCPAddr).Port)
			free.Close()
			// adb listens on loopback only when given a bare port.
			t.Setenv("ADB_SERVER_SOCKET", "tcp:"+port)
			server := exec.Command(adb, "-L", "tcp:"+port, "--one-device", "spyder-no-usb", "server", "nodaemon")
			if err := server.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			go func() { defer close(exited); _ = server.Wait() }()
			t.Cleanup(func() { _ = server.Process.Kill(); <-exited })
			pid := strconv.Itoa(server.Process.Pid)
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
				if lsof(t, "-nP", "-a", "-p", pid, "-iTCP:"+port, "-sTCP:LISTEN", "-t") == pid {
					return server.Process.Pid
				}
				select {
				case <-exited:
					deadline = time.Time{}
				case <-time.After(50 * time.Millisecond):
				}
			}
		}
		t.Fatal("private adb server did not start")
		return 0
	}
	keepalive := func(t *testing.T) bool {
		// Nothing of the owner's adb configuration or keys.
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ANDROID_USER_HOME", filepath.Join(home, ".android"))
		t.Setenv("TMPDIR", home)
		t.Setenv("ADB_VENDOR_KEYS", "")
		t.Setenv("ADB_USB", "0")
		t.Setenv("ADB_MDNS_AUTO_CONNECT", "0")
		phone, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { phone.Close() })
		server := startServer(t)
		// The fake phone never answers, so adb connect itself would wait.
		client := exec.Command(adb, "connect", phone.Addr().String())
		if err := client.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Process.Kill(); _ = client.Wait() })
		deadline := time.Now().Add(20 * time.Second)
		if err := phone.(*net.TCPListener).SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		conn, err := phone.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		// adb sets the socket's options, then sends its greeting.
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(conn, make([]byte, 4)); err != nil {
			t.Fatal("adb sent no greeting:", err)
		}
		out := lsof(t, "-nP", "-a", "-p", strconv.Itoa(server), "-iTCP@"+phone.Addr().String(), "-T", "f")
		if !strings.Contains(out, "->"+phone.Addr().String()) {
			t.Fatalf("lsof: %q", out)
		}
		return strings.Contains(out, "KEEPALIVE")
	}
	t.Run("default", func(t *testing.T) {
		t.Setenv(KeepaliveEnv, "")
		os.Unsetenv(KeepaliveEnv)
		if !keepalive(t) {
			t.Error("adb no longer sends keepalives by default, or lsof no longer shows them")
		}
	})
	t.Run("off", func(t *testing.T) {
		t.Setenv(KeepaliveEnv, "")
		keepaliveOff()
		if keepalive(t) {
			t.Errorf("%s=0 did not turn adb's keepalive off", KeepaliveEnv)
		}
	})
}

func TestKeepaliveOffKeepsAChosenValue(t *testing.T) {
	t.Setenv(KeepaliveEnv, "600")
	keepaliveOff()
	if got := os.Getenv(KeepaliveEnv); got != "600" {
		t.Fatalf("overrode the caller's value with %q", got)
	}
}

func TestKeepaliveFault(t *testing.T) {
	const server = "adb -L tcp:5037 fork-server server --reply-fd 4"
	for _, c := range []struct {
		env   string
		fault bool
	}{
		{"", false}, // environment not readable: say nothing
		{" PATH=/bin", true},
		{" PATH=/bin " + KeepaliveEnv + "=0", false},
		{" PATH=/bin " + KeepaliveEnv + "=1", true},
		{" PATH=/bin " + KeepaliveEnv + "=600", false},
		{" PATH=/bin " + KeepaliveEnv + "=off", true},
	} {
		if got := keepaliveFault(server + c.env); (got != "") != c.fault {
			t.Errorf("%q: %q", c.env, got)
		}
	}
	// And from a real process's environment, as ps shows it.
	// (Not a system program: macOS hides the environment of those.)
	if runtime.GOOS != "darwin" {
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []bool{false, true} {
		cmd := exec.Command(self, "-test.run=^TestKeepaliveFaultHelper$")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "SPYDER_KEEPALIVE_HELPER=1"}
		if off {
			cmd.Env = append(cmd.Env, KeepaliveEnv+"=0")
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if got := KeepaliveFault(t.Context(), cmd.Process.Pid); (got == "") != off {
			t.Errorf("real process, off=%t: %q", off, got)
		}
		stdin.Close()
		_ = cmd.Wait()
	}
}

func TestKeepaliveFaultHelper(t *testing.T) {
	if os.Getenv("SPYDER_KEEPALIVE_HELPER") != "" {
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
}

const home, elsewhere = "192.168.1.2:12345", "192.168.1.2:12346"

// await applies every probe still running, as the discovery loop does.
func await(t *testing.T, l *liveness) {
	t.Helper()
	for l.pending > 0 {
		select {
		case r := <-l.results:
			l.apply(t.Context(), "adb", r, now())
		case <-time.After(30 * time.Second):
			t.Fatal("a probe never finished")
		}
	}
}

// contacts runs the production check over rounds of advertisements and
// returns when the phone was asked for a sign of life. It always answers.
// How often that happens is the point: each contact wakes the phone.
func contacts(t *testing.T, until time.Duration, advertises func(time.Duration) []string) (at []time.Duration) {
	t.Helper()
	t.Setenv("SPYDER_DATA_DIR", t.TempDir())
	l := newLiveness()
	l.silent = func(context.Context, string, Transport) bool { return false }
	start := time.Now()
	oldNow := now
	defer func() { now = oldNow }()
	l.proven(Transport{Name: home, Number: "3", Online: true}, "PHONE", home, start)
	for d := time.Duration(0); d <= until; d += discoveryInterval {
		now = func() time.Time { return start.Add(d) }
		l.check(t.Context(), "adb", map[string][]string{"PHONE": advertises(d)}, now())
		if l.pending > 0 {
			at = append(at, d)
			await(t, l)
		}
	}
	return at
}

func TestLivenessContactTimes(t *testing.T) {
	const s, m = time.Second, time.Minute
	odd := func(d time.Duration) bool { return (d/discoveryInterval)%2 == 1 }
	for _, c := range []struct {
		name       string
		until      time.Duration
		advertises func(time.Duration) []string
		want       []time.Duration
	}{
		{"keeps advertising", 12 * time.Hour, func(time.Duration) []string { return []string{home} }, nil},
		{"misses discovery rounds", time.Hour, func(d time.Duration) []string {
			if d%(15*s) == 0 {
				return []string{home}
			}
			return nil
		}, nil},
		{"sleeps unadvertised", 2 * time.Hour, func(time.Duration) []string { return nil },
			[]time.Duration{15 * s, 5*m + 15*s, 15*m + 15*s, 35*m + 15*s, 65*m + 15*s, 95*m + 15*s}},
		{"moved", time.Hour, func(time.Duration) []string { return []string{elsewhere} },
			[]time.Duration{0, 5 * m, 15 * m, 35 * m}},
		// Doubt raised by advertisements ends when they come back.
		{"answers, misses one more round, returns", time.Hour, func(d time.Duration) []string {
			if d <= 20*s {
				return nil
			}
			return []string{home}
		}, []time.Duration{15 * s}},
		{"alternates home+elsewhere with elsewhere", time.Hour, func(d time.Duration) []string {
			if odd(d) {
				return []string{elsewhere}
			}
			return []string{home, elsewhere}
		}, []time.Duration{5 * s, 5*m + 5*s, 15*m + 5*s, 35*m + 5*s}},
		{"alternates two addresses that are not home", time.Hour, func(d time.Duration) []string {
			if odd(d) {
				return []string{"192.168.1.2:2"}
			}
			return []string{elsewhere}
		}, []time.Duration{0, m, 11 * m, 31 * m}},
		{"a new address every round", 3 * m, func(d time.Duration) []string {
			return []string{"192.168.1.2:" + strconv.Itoa(int(d/s)+2)}
		}, []time.Duration{0, m, 2 * m, 3 * m}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := contacts(t, c.until, c.advertises); !slices.Equal(got, c.want) {
				t.Errorf("contacted at %v, want %v", got, c.want)
			}
		})
	}
}

// lab is the discovery loop's round against the script adb and a clock.
type lab struct {
	t     *testing.T
	inv   *inventory.Store
	clock time.Time
	write func(string, string)
}

// newLab has PHONE enrolled, attached at home and proven.
func newLab(t *testing.T) *lab {
	t.Helper()
	l := &lab{t: t, write: wirelessFixture(t), inv: inventory.New(), clock: time.Now()}
	oldTimeout, oldNow := livenessTimeout, now
	t.Cleanup(func() { livenessTimeout, now = oldTimeout, oldNow; attachments.Store(nil) })
	// As in the daemon: a proven attachment is not asked again.
	attachments.Store(&attachmentFrame{})
	now = func() time.Time { return l.clock }
	if !l.round(0, home)["PHONE"] {
		t.Fatal("not connected")
	}
	return l
}

// start runs one discovery round after a pause, without waiting for probes.
func (l *lab) start(after time.Duration, addresses ...string) map[string]bool {
	l.t.Helper()
	l.clock = l.clock.Add(after)
	var found []service
	for _, a := range addresses {
		found = append(found, service{"adb-PHONE-xyz", a})
	}
	_, connected := connect(l.t.Context(), "adb", l.inv, found)
	return connected
}

func (l *lab) round(after time.Duration, addresses ...string) map[string]bool {
	l.t.Helper()
	connected := l.start(after, addresses...)
	await(l.t, attached)
	return connected
}

func (l *lab) read(name string) string {
	raw, _ := os.ReadFile(filepath.Join(os.Getenv("SPYDER_DATA_DIR"), name))
	return string(raw)
}

// restart is a new daemon beside the same adb server.
func (l *lab) restart() {
	attached = newLiveness()
	reconnects = newReconnectGovernor()
	attachments.Store(&attachmentFrame{})
	l.write("log", "")
}

func (l *lab) silence() {
	l.write("silent", "")
	livenessTimeout = 300 * time.Millisecond
}

// dies makes the phone answer nothing at all.
func (l *lab) dies() {
	l.write("dead", "")
	livenessTimeout = 300 * time.Millisecond
}

func (l *lab) dropped(want string) {
	l.t.Helper()
	if got := l.read("rejected"); got != want {
		l.t.Fatalf("dropped %q, want %q", got, want)
	}
}

func TestLivenessDropsOnlyTheDead(t *testing.T) {
	t.Run("left the network", func(t *testing.T) {
		l := newLab(t)
		l.silence()
		l.round(discoveryInterval)
		l.dropped("")
		l.round(quietAfter)
		l.dropped(home + "\n")
	})
	t.Run("came back at a new address", func(t *testing.T) {
		l := newLab(t)
		l.silence()
		l.round(discoveryInterval, elsewhere)
		l.dropped(home + "\n")
		if got := l.read("attempts"); !l.round(discoveryInterval, elsewhere)["PHONE"] || l.read("attempts") != got+elsewhere+"\n" {
			t.Fatalf("not reconnected: %q", l.read("attempts"))
		}
	})
	t.Run("asleep but alive", func(t *testing.T) {
		l := newLab(t)
		for range 20 {
			l.round(quietAfter)
		}
		l.dropped("")
	})
	t.Run("the Mac slept", func(t *testing.T) {
		l := newLab(t)
		l.silence()
		attached.woke(now())
		l.round(quietAfter, home)
		l.dropped(home + "\n")
	})
	t.Run("a probe that spanned the Mac's sleep", func(t *testing.T) {
		l := newLab(t)
		l.silence()
		l.start(quietAfter)
		attached.woke(now())
		await(t, attached)
		l.dropped("")
		l.round(quietAfter)
		l.dropped(home + "\n")
	})
}

// A restarted daemon meets attachments it never made (the adb server kept
// them), with their phones asleep and not advertising.
func TestLivenessFollowsAttachmentsItFinds(t *testing.T) {
	t.Run("alive, then gone", func(t *testing.T) {
		l := newLab(t)
		l.restart()
		if !l.round(0)["PHONE"] {
			t.Fatal("an unadvertised attachment was not recognised")
		}
		l.silence()
		l.round(quietAfter)
		l.dropped(home + "\n")
	})
	t.Run("asleep and alive costs one proof", func(t *testing.T) {
		l := newLab(t)
		l.restart()
		for range 3 {
			l.round(discoveryInterval)
		}
		if n := strings.Count(l.read("log"), "getprop"); n != 1 {
			t.Fatalf("%d proofs:\n%s", n, l.read("log"))
		}
		l.dropped("")
	})
	t.Run("already dead", func(t *testing.T) {
		l := newLab(t)
		l.restart()
		l.dies()
		l.round(0)
		l.dropped(home + "\n")
	})
	t.Run("already dead under its mDNS name", func(t *testing.T) {
		l := newLab(t)
		const name = "adb-PHONE-xyz._adb-tls-connect._tcp"
		l.write("devices", name+" device transport_id:4\n")
		if err := os.Remove(attachmentsPath()); err != nil {
			t.Fatal(err)
		}
		l.restart()
		l.dies()
		l.round(0)
		l.dropped(name + "\n")
	})
	// Another client's device, silent or merely not one of ours.
	for _, dead := range []bool{true, false} {
		t.Run(fmt.Sprintf("another client's, dead=%t", dead), func(t *testing.T) {
			l := newLab(t)
			// Transport 6 answers with a serial that is not enrolled.
			l.write("devices", "192.168.1.6:5555 device transport_id:6\n")
			l.restart()
			if dead {
				l.dies()
			}
			for range 120 {
				l.round(discoveryInterval)
			}
			l.dropped("")
			// Ten minutes: asked at 0, 1, 3 and 7 minutes, not every round.
			if n := strings.Count(l.read("log"), "-t 6 shell"); n != 4 {
				t.Fatalf("asked %d times:\n%s", n, l.read("log"))
			}
		})
	}
}

// Silent phones must not hold up the rest of the fleet.
func TestLivenessSilentPhonesDoNotStallDiscovery(t *testing.T) {
	l := newLab(t)
	var rows string
	silent := []string{"10.0.0.1:1", "10.0.0.2:2", "10.0.0.3:3"}
	for i, name := range silent {
		n := strconv.Itoa(31 + i)
		rows += name + " device transport_id:" + n + "\n"
		attached.proven(Transport{Name: name, Number: n, Online: true}, "OLD"+n, name, l.clock.Add(-quietAfter))
	}
	l.attach(rows)
	l.silence()
	connected := l.start(discoveryInterval, elsewhere)
	if !connected["PHONE"] || l.read("rejected") != "" || attached.pending != len(silent) {
		t.Fatalf("connected %v, dropped %q, %d probes running: discovery waited for the silent", connected, l.read("rejected"), attached.pending)
	}
	await(t, attached)
	got := strings.Fields(l.read("rejected"))
	slices.Sort(got)
	if !slices.Equal(got, silent) {
		t.Fatalf("dropped %q", got)
	}
}

// attach replaces adb's attachments.
func (l *lab) attach(rows string) {
	l.write("devices", rows)
	attachments.Store(&attachmentFrame{})
}

// Identity proofs are asked for together too: each of these answers only
// once all three have been asked.
func TestLivenessProofsRunTogether(t *testing.T) {
	l := newLab(t)
	const script = `#!/bin/sh
: > "$SPYDER_DATA_DIR/asked.$2"
while [ "$(ls "$SPYDER_DATA_DIR" | grep -c '^asked')" -lt 3 ]; do sleep 0.05; done
echo OTHER
`
	l.write("adb", script)
	var rows []Transport
	for _, n := range []string{"71", "72", "73"} {
		rows = append(rows, Transport{Name: "10.0.0." + n + ":1", Number: n, Online: true})
	}
	start := time.Now()
	attached.identify(t.Context(), "adb", l.inv, rows, nil, now())
	if took := time.Since(start); took > commandTimeout()*3/4 {
		t.Fatalf("took %s: one silent phone held up the next", took)
	}
}

func TestLivenessKeepsWhatItCouldNotDrop(t *testing.T) {
	l := newLab(t)
	l.silence()
	l.write("stuck", "")
	l.round(quietAfter)
	l.round(discoveryInterval)
	if got := l.read("refused"); got != home+"\n" || attached.m[home] == nil {
		t.Fatalf("refused %q, record %v", got, attached.m[home])
	}
	l.round(probeFloor)
	if got := l.read("refused"); got != home+"\n"+home+"\n" {
		t.Fatalf("no retry: %q", got)
	}
	if err := os.Remove(filepath.Join(os.Getenv("SPYDER_DATA_DIR"), "stuck")); err != nil {
		t.Fatal(err)
	}
	l.round(2 * probeFloor)
	l.dropped(home + "\n")
}

// Transport numbers start again with a new adb server.
func TestLivenessIgnoresAProbeFromAnotherServer(t *testing.T) {
	l := newLab(t)
	l.silence()
	l.start(quietAfter)
	c, server := net.Pipe()
	_ = server.Close()
	drain(c, true, nil)
	await(t, attached)
	l.dropped("")
}

// Real work that meets silence does not wait out the backoff.
func TestLivenessChecksAtOnceWhenWorkGetsNoAnswer(t *testing.T) {
	t.Cleanup(unanswered.Clear)
	l := newLab(t)
	l.round(quietAfter) // answers: not due again for five minutes
	l.silence()
	l.round(probeFloor)
	l.dropped("")
	NoAnswer("-s", "PHONE")
	l.round(discoveryInterval)
	l.dropped("")
	NoAnswer("-t", "3")
	l.round(discoveryInterval)
	l.dropped(home + "\n")
}

// A proof that runs out of time is such work.
func TestLivenessHearsOfAProofThatTimedOut(t *testing.T) {
	t.Cleanup(unanswered.Clear)
	wirelessFixture(t)
	t.Cleanup(SetCommandTimeoutForTest(300 * time.Millisecond))
	// Transport 8 never answers getprop.
	row := Transport{Name: home, Number: "8", Online: true}
	if id := row.serial(t.Context(), "adb", inventory.New()); id != "" {
		t.Fatal(id)
	}
	if _, ok := unanswered.Load("8"); !ok {
		t.Fatal("not reported")
	}
}

// lsof leaves a helper behind that holds its output open. Asking which
// process is the adb server must still end on time, or discovery stops,
// and must not leave the helper running.
func TestServerPIDIsBoundedWhenLsofHangs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lsof"), []byte("#!/bin/sh\nsleep 15 &\necho $! > \"${0%/*}/child\"\nwait\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	if pid := serverPID("127.0.0.1:5037"); pid != 0 {
		t.Fatalf("pid %d from an lsof that said nothing", pid)
	}
	if took := time.Since(start); took > lsofTimeout+5*time.Second {
		t.Fatalf("took %s", took)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "child"))
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || child <= 1 {
		t.Fatalf("child %q: %v", raw, err)
	}
	// Signal 0 only asks whether it is there.
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(child, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("lsof's child %d is still running", child)
		}
	}
}

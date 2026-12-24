// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/inventory"
)

// The installed adb honours the variable: its server's connection to a
// network device carries no keepalive, and by default it does. The server
// is private: its own port, no USB devices, and only a loopback "phone".
func TestKeepaliveOffReachesTheRealServer(t *testing.T) {
	adb, err := exec.LookPath("adb")
	if err != nil {
		t.Skip("no adb")
	}
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("no lsof")
	}
	keepalive := func(t *testing.T) bool {
		phone, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer phone.Close()
		free, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := free.Addr().String()
		free.Close()
		// adb listens on loopback only when given a bare port.
		socket := "tcp:" + strconv.Itoa(free.Addr().(*net.TCPAddr).Port)
		t.Setenv("ADB_SERVER_SOCKET", socket)
		t.Setenv("ADB_USB", "0")
		t.Setenv("ADB_MDNS_AUTO_CONNECT", "0")
		server := exec.Command(adb, "-L", socket, "--one-device", "spyder-no-usb", "server", "nodaemon")
		if err := server.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = server.Process.Kill(); _ = server.Wait() }()
		deadline := time.Now().Add(20 * time.Second)
		for !(&Supervisor{addr: addr}).answers(t.Context()) {
			if time.Now().After(deadline) {
				t.Fatal("private adb server did not start")
			}
			time.Sleep(50 * time.Millisecond)
		}
		// The fake phone never answers, so adb connect itself would wait.
		client := exec.Command(adb, "connect", phone.Addr().String())
		if err := client.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = client.Process.Kill(); _ = client.Wait() }()
		conn, err := phone.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		// The options are set just after the connection opens.
		time.Sleep(300 * time.Millisecond)
		out, err := exec.Command("lsof", "-nP", "-a", "-p", strconv.Itoa(server.Process.Pid), "-iTCP@"+phone.Addr().String(), "-T", "f").Output()
		if err != nil || !strings.Contains(string(out), "->"+phone.Addr().String()) {
			t.Fatalf("lsof: %v %q", err, out)
		}
		return strings.Contains(string(out), "KEEPALIVE")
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

// How often a phone is contacted is the point: each check wakes it.
func TestLivenessChecksOnlyOnEvidence(t *testing.T) {
	const home, elsewhere = "192.168.1.2:1", "192.168.1.2:2"
	start := time.Now()
	checks := func(until time.Duration, advertises func(time.Duration) []string) (at []time.Duration) {
		l := newLiveness()
		l.proven(Transport{Name: home, Number: "3", Online: true}, "PHONE", home, start)
		for d := time.Duration(0); d <= until; d += discoveryInterval {
			for _, a := range l.due(map[string][]string{"PHONE": advertises(d)}, start.Add(d)) {
				at = append(at, d)
				// What check does when the phone answers.
				a.doubt, a.next = "", start.Add(d).Add(min(livenessBase<<min(a.quiet, 8), livenessMax))
				a.quiet++
			}
		}
		return at
	}
	if at := checks(12*time.Hour, func(time.Duration) []string { return []string{home} }); len(at) != 0 {
		t.Errorf("a phone that keeps advertising was contacted at %v", at)
	}
	if at := checks(time.Hour, func(d time.Duration) []string {
		if d%(15*time.Second) == 0 {
			return []string{home}
		}
		return nil
	}); len(at) != 0 {
		t.Errorf("missed discovery rounds caused contacts at %v", at)
	}
	at := checks(12*time.Hour, func(time.Duration) []string { return nil })
	if len(at) == 0 || at[0] != quietAfter || len(at) > 30 {
		t.Errorf("a silent sleeper was contacted %d times, first at %v", len(at), at)
	}
	at = checks(time.Hour, func(time.Duration) []string { return []string{elsewhere} })
	if len(at) < 2 || at[0] != 0 || at[1] != livenessBase {
		t.Errorf("a moved phone was checked at %v, want at once and again", at)
	}
}

func TestLivenessDropsOnlyTheDead(t *testing.T) {
	const home, elsewhere = "192.168.1.2:12345", "192.168.1.2:12346"
	advert := func(address string) []service { return []service{{"adb-PHONE-xyz", address}} }
	setup := func(t *testing.T) (round func(time.Duration, []service) map[string]bool, write func(string, string), dropped func() string) {
		write = wirelessFixture(t)
		oldTimeout, oldNow := livenessTimeout, now
		t.Cleanup(func() { livenessTimeout, now = oldTimeout, oldNow; attachments.Store(nil) })
		// As in the daemon: a proven attachment is not asked again.
		attachments.Store(&attachmentFrame{})
		clock := time.Now()
		now = func() time.Time { return clock }
		inv := inventory.New()
		round = func(after time.Duration, found []service) map[string]bool {
			clock = clock.Add(after)
			_, connected := connect(t.Context(), "adb", inv, found)
			return connected
		}
		if !round(0, advert(home))["PHONE"] {
			t.Fatal("not connected")
		}
		dropped = func() string {
			raw, _ := os.ReadFile(filepath.Join(os.Getenv("SPYDER_DATA_DIR"), "rejected"))
			return string(raw)
		}
		return
	}
	silence := func(write func(string, string)) {
		write("silent", "")
		livenessTimeout = 300 * time.Millisecond
	}

	t.Run("left the network", func(t *testing.T) {
		round, write, dropped := setup(t)
		silence(write)
		round(discoveryInterval, nil)
		if got := dropped(); got != "" {
			t.Fatalf("dropped after one missed round: %q", got)
		}
		round(quietAfter, nil)
		if got := dropped(); got != home+"\n" {
			t.Fatalf("dropped %q, want the dead attachment", got)
		}
	})
	t.Run("came back at a new address", func(t *testing.T) {
		round, write, dropped := setup(t)
		silence(write)
		connected := round(discoveryInterval, advert(elsewhere))
		raw, _ := os.ReadFile(filepath.Join(os.Getenv("SPYDER_DATA_DIR"), "attempts"))
		if got := dropped(); got != home+"\n" || !connected["PHONE"] || string(raw) != home+"\n"+elsewhere+"\n" {
			t.Fatalf("dropped %q, connects %q, connected %v", got, raw, connected)
		}
	})
	t.Run("asleep but alive", func(t *testing.T) {
		round, _, dropped := setup(t)
		for range 20 {
			round(quietAfter, nil)
		}
		if got := dropped(); got != "" {
			t.Fatalf("dropped a live phone: %q", got)
		}
	})
	t.Run("the Mac slept", func(t *testing.T) {
		round, write, dropped := setup(t)
		silence(write)
		attached.woke(now())
		round(quietAfter, advert(home))
		if got := dropped(); got != home+"\n" {
			t.Fatalf("dropped %q, want the dead attachment", got)
		}
	})
}

// lsof leaves a helper behind that holds its output open. Asking which
// process is the adb server must still end on time, or discovery stops.
func TestServerPIDIsBoundedWhenLsofHangs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lsof"), []byte("#!/bin/sh\nsleep 15 &\nwait\n"), 0o700); err != nil {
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
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/boundedexec"
	"github.com/marcelocantos/spyder/internal/nestedsandbox"
)

// The installed adb sets the TCP idle time on a network transport.
// Use a private server, no USB devices, and only a loopback "phone".
func TestKeepaliveIntervalReachesTheRealServer(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("uses macOS lsof TCP socket options")
	}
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
	keepaliveOption := regexp.MustCompile(`\bKEEPALIVE=([0-9]+)\b`)
	keepalive := func(t *testing.T, interval int) {
		// Nothing of the owner's adb configuration or keys.
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ANDROID_USER_HOME", filepath.Join(home, ".android"))
		t.Setenv("TMPDIR", home)
		t.Setenv("ADB_VENDOR_KEYS", "")
		t.Setenv("ADB_USB", "0")
		t.Setenv("ADB_EMU", "0")
		t.Setenv("ADB_MDNS_AUTO_CONNECT", "0")
		t.Setenv("ADB_SERVER_SOCKET", "")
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
		match := keepaliveOption.FindStringSubmatch(out)
		if match == nil {
			t.Fatalf("no keepalive timer on server socket: %s", out)
		}
		ms, err := strconv.Atoi(match[1])
		// Darwin exposes the armed TCP timer in milliseconds, including
		// the elapsed clock offset since the timer list started.
		measured := time.Duration(ms) * time.Millisecond
		if err != nil || measured.Round(time.Second) != time.Duration(interval)*time.Second {
			t.Errorf("server socket keepalive = %s, want %ds", measured, interval)
		}
		t.Logf("server socket KEEPALIVE=%s ms", match[1])
	}
	t.Run("default", func(t *testing.T) {
		t.Setenv(KeepaliveEnv, "")
		os.Unsetenv(KeepaliveEnv)
		keepalive(t, 1)
	})
	t.Run("spyder", func(t *testing.T) {
		t.Setenv(KeepaliveEnv, "")
		setKeepaliveDefault()
		keepalive(t, defaultKeepaliveSeconds)
	})
}

func TestKeepaliveDefaultKeepsAChosenValue(t *testing.T) {
	t.Setenv(KeepaliveEnv, "600")
	setKeepaliveDefault()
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
		{" PATH=/bin " + KeepaliveEnv + "=30", false},
		{" PATH=/bin " + KeepaliveEnv + "=-1", true},
		{" PATH=/bin " + KeepaliveEnv + "=off", true},
	} {
		if got := keepaliveFault(server + c.env); (got != "") != c.fault {
			t.Errorf("%q: %q", c.env, got)
		}
	}
}

// The same from a real process's environment, as ps shows it.
// (Not a system program: macOS hides the environment of those.)
func TestKeepaliveFaultOfARealProcess(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("reads the environment with macOS ps")
	}
	if nestedsandbox.Active() {
		t.Skip("ps cannot run inside a sandbox")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, configured := range []bool{false, true} {
		cmd := exec.Command(self, "-test.run=^TestKeepaliveFaultHelper$")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "SPYDER_KEEPALIVE_HELPER=1"}
		if configured {
			cmd.Env = append(cmd.Env, KeepaliveEnv+"=30")
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if got := KeepaliveFault(t.Context(), cmd.Process.Pid); (got == "") != configured {
			t.Errorf("real process, configured=%t: %q", configured, got)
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

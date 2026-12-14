// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/inventory"
)

func wirelessFixture(t *testing.T) func(string, string) {
	dir := t.TempDir()
	t.Setenv("SPYDER_DATA_DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Never look at the host's real adb server from a unit test.
	oldPID, oldCharge := serverPIDOf, chargeOf
	serverPIDOf = func(string) int { return 4242 }
	chargeOf = func(pid int) (int, string) { return pid, "/test/adb" }
	resetLocalNetMemory()
	reconnects = newReconnectGovernor()
	usbAttached = map[Transport]bool{}
	t.Cleanup(func() {
		serverPIDOf, chargeOf = oldPID, oldCharge
		resetLocalNetMemory()
		reconnects = newReconnectGovernor()
		usbAttached = map[Transport]bool{}
	})
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("inventory.json", `[{"alias":"Fold","platform":"android","android_serial":"PHONE"}]`)
	write("adb", `#!/bin/sh
echo "$*" >> "$SPYDER_DATA_DIR/log"
case "$1" in
 mdns) cat "$SPYDER_DATA_DIR/services";;
 devices) cat "$SPYDER_DATA_DIR/devices";;
 connect)
  echo "$2" >> "$SPYDER_DATA_DIR/attempts"
  case "$2" in 192.168.1.9:*) n=9;; *) n=3;; esac
  echo "$2 device transport_id:$n" >> "$SPYDER_DATA_DIR/devices";;
 disconnect)
  echo "$2" >> "$SPYDER_DATA_DIR/rejected"
  grep -v "^$2 " "$SPYDER_DATA_DIR/devices" > "$SPYDER_DATA_DIR/tmp"
  mv "$SPYDER_DATA_DIR/tmp" "$SPYDER_DATA_DIR/devices";;
 -s|-t)
  case "$4" in
   getprop) case "$2" in 8) exec sleep 10;; 6) echo WRONG;; *) echo PHONE;; esac;;
   umask*) test "$1 $2" = "-s PHONE" || exit 1; cat > "$SPYDER_DATA_DIR/key";;
   '{ printf '*)
    test "$2" != 9 || exit 1
    set -- $4
    { printf %s "$4" | tr -d ';'; cat "$SPYDER_DATA_DIR/key"; } | shasum -a 256;;
   *) exit 1;;
  esac;;
 *) exit 1;;
esac
`)
	inv := inventory.New()
	for _, row := range ParseTransports("PHONE device transport_id:8\nPHONE offline usb:1 transport_id:1\n192.168.1.2:1234 device usb:2 transport_id:3\n") {
		if _, err := EnrollUSB(t.Context(), "adb", inv, row); err == nil {
			t.Fatalf("enrolled %+v", row)
		}
	}
	usb := ParseTransports("PHONE device usb:1 transport_id:1")[0]
	if _, err := EnrollUSB(t.Context(), "adb", inv, usb); err != nil {
		t.Fatal(err)
	}
	key, err := loadKey("PHONE")
	raw, _ := os.ReadFile(filepath.Join(dir, "log"))
	if err != nil || strings.Contains(string(raw), key) {
		t.Fatal("missing key or exposed in argv")
	}
	write("log", "")
	write("devices", "")
	return write
}

func TestWirelessDiscoveryReconnect(t *testing.T) {
	write := wirelessFixture(t)
	dir := os.Getenv("SPYDER_DATA_DIR")
	const valid = "adb-PHONE-xyz _adb-tls-connect._tcp. 192.168.1.2:12345\n"
	write("services", valid+valid+strings.ReplaceAll(valid, "1.2:", "1.4:")+
		"adb-PHONE-abc _adb-tls-pairing._tcp. 192.168.1.2:9876\n"+
		"adb-PHONE-abc _adb._tcp. 192.168.1.2:5555\n"+
		"adb-OTHER-abc _adb-tls-connect._tcp. 192.168.1.3:4312\n"+
		"adb-PHONE-abc _adb-tls-connect._tcp. 127.0.0.1:3132\n"+
		"adb-PHONE-abc _adb-tls-connect._tcp. bad-host:5555\n")
	inv := inventory.New()
	ctx := t.Context()
	found := adbServices(ctx, "adb")
	connect(ctx, "adb", inv, found)
	connect(ctx, "adb", inv, found)
	write("devices", "") // server lost every attachment
	connect(ctx, "adb", inv, found)
	write("devices", "adb-PHONE-xyz._adb-tls-connect._tcp device transport_id:4\n")
	connect(ctx, "adb", inv, found)
	write("devices", "")
	write("services", strings.ReplaceAll(valid, "12345", "12346"))
	connect(ctx, "adb", inv, adbServices(ctx, "adb"))
	attempts, err := os.ReadFile(filepath.Join(dir, "attempts"))
	if err != nil || string(attempts) != "192.168.1.2:12345\n192.168.1.2:12345\n192.168.1.2:12346\n" {
		t.Fatalf("connections %q: %v", attempts, err)
	}
}

func TestWirelessCopiedSerialCannotSuppressGenuinePhone(t *testing.T) {
	for _, existing := range []bool{false, true} {
		write := wirelessFixture(t)
		const fake = "192.168.1.9:12345"
		const real = "192.168.1.2:12345"
		if existing {
			write("devices", fake+" device transport_id:9\n")
		}
		connect(t.Context(), "adb", inventory.New(), []service{{"adb-PHONE-xyz", fake}, {"adb-PHONE-xyz", real}})
		bad, err := os.ReadFile(filepath.Join(os.Getenv("SPYDER_DATA_DIR"), "rejected"))
		if err != nil || string(bad) != fake+"\n" {
			t.Fatalf("existing=%t rejected %q %v", existing, bad, err)
		}
		if got := strings.Join(Select(t.Context(), "PHONE"), " "); got != "-t 3" {
			t.Fatalf("real device blocked: %s", got)
		}
	}
}

func TestWirelessProbeIsolationAndCache(t *testing.T) {
	write := wirelessFixture(t)
	write("devices", "192.168.1.8:12345 device transport_id:8\n192.168.1.2:12345 device transport_id:3\n")
	c, server := net.Pipe()
	done := make(chan struct{})
	go func() { defer close(done); drain(c, true) }()
	defer func() { server.Close(); <-done; c.Close() }()
	change := func() {
		before := attachments.Load()
		if _, err := server.Write([]byte("0000")); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Second)
		for attachments.Load() == before {
			if time.Now().After(deadline) {
				t.Fatal("track-devices frame not consumed")
			}
			time.Sleep(time.Millisecond)
		}
	}
	change()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for range 2 {
		if got := strings.Join(Select(ctx, "PHONE"), " "); got != "-t 3" {
			t.Fatalf("hung sibling blocked %s", got)
		}
	}
	log, _ := os.ReadFile(filepath.Join(os.Getenv("SPYDER_DATA_DIR"), "log"))
	if strings.Count(string(log), "devices -l") != 1 || strings.Count(string(log), "-t 3 shell getprop") != 1 {
		t.Fatalf("repeated probes: %s", log)
	}
	write("devices", "PHONE device usb:1 transport_id:1\n192.168.1.2:12345 device transport_id:3\n")
	change()
	if got := strings.Join(Select(t.Context(), "PHONE"), " "); got != "-s PHONE" {
		t.Fatal(got)
	}
	write("devices", "192.168.1.2:12345 device transport_id:3\n")
	change()
	if got := strings.Join(Select(t.Context(), "PHONE"), " "); got != "-t 3" {
		t.Fatal(got)
	}
	server.Close()
	<-done
	write("key", "different device on reused number")
	if got := strings.Join(Select(t.Context(), "PHONE"), " "); got != "-s PHONE" {
		t.Fatal("reused identity after server exit")
	}
}

func TestWirelessBlockerFollowsAdvertisement(t *testing.T) {
	wirelessFixture(t)
	inv := inventory.New()
	t.Cleanup(func() { clearBlocked("PHONE") })
	connect(t.Context(), "adb", inv, []service{{"adb-PHONE-xyz", "192.168.1.9:12345"}})
	if WirelessBlocker("PHONE") == "" {
		t.Fatal("unproven attachment had no diagnosis")
	}
	connect(t.Context(), "adb", inv, nil)
	if got := WirelessBlocker("PHONE"); got != "" {
		t.Fatalf("disconnected phone still reports %q", got)
	}
	blockers.Store("PHONE", wirelessBlock{"stale", time.Now().Add(-time.Second)})
	if got := WirelessBlocker("PHONE"); got != "" {
		t.Fatalf("stalled discovery still reports %q", got)
	}
}

// The server has selected a transport but not yet accepted the reverse.
// Recycle the id during this window. There must be no second connection,
// and the server may see no write at all if the new proof fails.
func TestWirelessReverseSocketSpansProof(t *testing.T) {
	for _, mode := range []string{"ok", "recycle", "server exits", "conflict", "list", "remove"} {
		t.Run(mode, func(t *testing.T) {
			write := wirelessFixture(t)
			write("devices", "192.168.1.2:1234 device transport_id:3\n")
			r := UnattendedRoute(t.Context(), "PHONE")
			if !r.Wireless {
				t.Fatal("no wireless route")
			}
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			t.Setenv("ADB_SERVER_SOCKET", "tcp:"+ln.Addr().String())
			args := []string{"--no-rebind", "tcp:4567", "tcp:4567"}
			service := "reverse:forward:norebind:tcp:4567;tcp:4567"
			reply := "OKAYOKAY"
			const mapping = "UsbFfs tcp:4567 tcp:4567\n"
			switch mode {
			case "remove":
				args = []string{"--remove", "tcp:4567"}
				service = "reverse:killforward:tcp:4567"
			case "list":
				args = []string{"--list"}
				service = "reverse:list-forward"
				reply = fmt.Sprintf("OKAY%04x%s", len(mapping), mapping)
			case "conflict":
				reply = "OKAYFAIL0004busy"
			}
			type result struct {
				out []byte
				err error
			}
			done := make(chan result, 1)
			go func() { out, err := r.Reverse(t.Context(), args); done <- result{out, err} }()
			if err := ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			c, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			expect := func(req string) {
				t.Helper()
				buf := make([]byte, 4+len(req))
				if _, err := io.ReadFull(c, buf); err != nil || string(buf) != fmt.Sprintf("%04x%s", len(req), req) {
					t.Fatalf("request %q: %v", buf, err)
				}
			}
			expect("host:transport-id:3")
			if mode == "recycle" {
				write("key", "another device")
			}
			if _, err := io.WriteString(c, "OKAY"); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "server exits":
				_ = c.Close()
			case "recycle":
				if n, err := c.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
					t.Fatalf("write after failed proof: n=%d, %v", n, err)
				}
			default:
				expect(service)
				if _, err := io.WriteString(c, reply); err != nil {
					t.Fatal(err)
				}
			}
			got := <-done
			switch mode {
			case "recycle":
				if !errors.Is(got.err, ErrIdentity) {
					t.Fatal(got.err)
				}
			case "server exits":
				if got.err == nil {
					t.Fatal("reverse survived a server restart")
				}
			case "conflict":
				if got.err == nil || !strings.Contains(got.err.Error(), "busy") {
					t.Fatal(got.err)
				}
			default:
				if got.err != nil || mode == "list" && string(got.out) != mapping {
					t.Fatalf("got %q, %v", got.out, got.err)
				}
			}
		})
	}
}

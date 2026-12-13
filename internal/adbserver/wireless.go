// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/grandcat/zeroconf"
	"github.com/marcelocantos/spyder/internal/inventory"
)

const (
	connectService    = "_adb-tls-connect._tcp"
	discoveryWindow   = 2 * time.Second
	discoveryInterval = 5 * time.Second
	commandTimeout    = 3 * time.Second
)

// A transport number is valid only on the current adb server. Never
// store it in the inventory, a reservation, a build ledger or an order.
type Transport struct {
	Name, Number, Model string
	Online              bool
}

func ParseTransports(out string) []Transport {
	var rows []Transport
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || strings.HasPrefix(line, "List of devices") || f[0] == "*" {
			continue
		}
		t := Transport{Name: f[0], Online: f[1] == "device"}
		for _, field := range f[2:] {
			k, v, _ := strings.Cut(field, ":")
			switch k {
			case "model":
				t.Model = v
			case "device":
				if t.Model == "" {
					t.Model = v
				}
			case "transport_id":
				if n, err := strconv.ParseUint(v, 10, 64); err == nil && n > 0 {
					t.Number = v
				}
			}
		}
		rows = append(rows, t)
	}
	return rows
}

func (t Transport) Wireless() bool { return !inventory.StableAndroidID(t.Name) }

func (t Transport) Selector() []string {
	if t.Wireless() && t.Number != "" {
		return []string{"-t", t.Number}
	}
	return []string{"-s", t.Name}
}

func run(ctx context.Context, adb string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, adb, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// Serial asks this attachment, even when an address or service name was
// verified before. A DNS-SD instance is a hint, never proof of identity.
func (t Transport) Serial(ctx context.Context, inv *inventory.Store) string {
	if !t.Wireless() {
		return t.Name
	}
	if !t.Online || t.Number == "" {
		return ""
	}
	id, err := run(ctx, "adb", "-t", t.Number, "shell", "getprop", "ro.serialno")
	if err != nil || !known(inv, id) {
		return ""
	}
	if strings.Contains(strings.ToLower(t.Name), "_adb-tls-") && !strings.HasPrefix(t.Name, "adb-"+id+"-") {
		return ""
	}
	return id
}

func known(inv *inventory.Store, id string) bool {
	if !inventory.StableAndroidID(id) || strings.EqualFold(id, "unknown") || strings.HasPrefix(id, "emulator-") {
		return false
	}
	e, ok := inv.Lookup(id)
	return ok && e.Platform == "android" && e.AndroidSerial == id
}

// EndpointID lets an explicitly named wireless attachment share its
// hardware's reservation and lifecycle gate. Leave unknown addresses raw.
func EndpointID(ctx context.Context, inv *inventory.Store, ref string) string {
	if inv == nil || inventory.StableAndroidID(ref) {
		return ""
	}
	if _, ok, err := inv.Resolve(ref); ok || err != nil {
		return ""
	}
	raw, err := run(ctx, "adb", "devices", "-l")
	if err != nil {
		return ""
	}
	for _, t := range ParseTransports(raw) {
		if t.Name == ref {
			return t.Serial(ctx, inv)
		}
	}
	return ""
}

// Select prefers a live USB transport. Only an independently verified
// wireless attachment can stand in for a missing USB serial. On failure
// preserve adb's normal error for the requested serial.
func Select(ctx context.Context, id string) []string {
	usb := []string{"-s", id}
	inv := inventory.New()
	if !known(inv, id) {
		return usb
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	raw, err := run(ctx, "adb", "devices", "-l")
	if err != nil {
		return usb
	}
	rows := ParseTransports(raw)
	for _, t := range rows {
		if t.Online && t.Name == id {
			return usb
		}
	}
	for _, t := range rows {
		if t.Wireless() && t.Serial(ctx, inv) == id {
			return t.Selector()
		}
	}
	return usb
}

type service struct{ instance, address string }

// Android advertises adb-<hardware serial>-<random suffix>. Restrict
// automatic connections to inventory devices on the LAN. adb performs
// pairing authentication. Never initiate pairing or try legacy TCP.
func (s service) candidate(inv *inventory.Store) string {
	addr, err := netip.ParseAddrPort(s.address)
	if err != nil || addr.Port() == 0 || !(addr.Addr().IsPrivate() || addr.Addr().IsLinkLocalUnicast()) {
		return ""
	}
	name, ok := strings.CutPrefix(s.instance, "adb-")
	i := strings.LastIndexByte(name, '-')
	if !ok || i <= 0 || i == len(name)-1 || !known(inv, name[:i]) {
		return ""
	}
	return name[:i]
}

func adbServices(ctx context.Context, adb string) []service {
	var found []service
	if raw, err := run(ctx, adb, "mdns", "services"); err == nil {
		for line := range strings.SplitSeq(raw, "\n") {
			f := strings.Fields(line)
			if len(f) == 3 && strings.TrimSuffix(f[1], ".") == connectService {
				found = append(found, service{f[0], f[2]})
			}
		}
	}
	return found
}

// Some platform-tools see no services on a LAN where a direct mDNS
// browse succeeds. Merge both sources and forget the addresses each pass.
func discover(ctx context.Context, adb string) []service {
	found := adbServices(ctx, adb)
	ctx, cancel := context.WithTimeout(ctx, discoveryWindow)
	defer cancel()
	r, err := zeroconf.NewResolver()
	if err != nil {
		slog.Debug("adb: mDNS unavailable", "error", err)
		return found
	}
	entries := make(chan *zeroconf.ServiceEntry)
	if err := r.Browse(ctx, connectService, "local.", entries); err != nil {
		slog.Debug("adb: mDNS browse failed", "error", err)
		return found
	}
	for e := range entries {
		for _, ip := range e.AddrIPv4 {
			found = append(found, service{e.Instance, fmt.Sprintf("%s:%d", ip, e.Port)})
		}
	}
	return found
}

func connect(ctx context.Context, adb string, inv *inventory.Store, found []service) {
	if len(found) == 0 {
		return
	}
	raw, err := run(ctx, adb, "devices", "-l")
	if err != nil {
		return
	}
	seen := map[string]bool{}
	rows := ParseTransports(raw)
	for _, t := range rows {
		if t.Online {
			seen[strings.TrimSuffix(t.Name, ".")] = true
		}
	}
	ctx, cancel := context.WithTimeout(ctx, discoveryInterval)
	defer cancel()
	connected := map[string]bool{}
	checked := false
	for _, s := range found {
		id := s.candidate(inv)
		if id == "" || seen[s.address] || seen[s.instance+"."+connectService] || ctx.Err() != nil {
			continue
		}
		// A phone may advertise several addresses. Verify existing
		// network attachments once before opening another one.
		if !checked {
			for _, t := range rows {
				if t.Wireless() {
					connected[t.Serial(ctx, inv)] = true
				}
			}
			checked = true
		}
		if connected[id] {
			continue
		}
		seen[s.address] = true
		msg, err := run(ctx, adb, "connect", s.address)
		// adb connect may exit zero on failure. Verify over the connection.
		got, probeErr := run(ctx, adb, "-s", s.address, "shell", "getprop", "ro.serialno")
		if err != nil || probeErr != nil || got != id {
			slog.Warn("adb: wireless connection unverified", "device", id, "endpoint", s.address, "result", msg, "error", err, "probe", probeErr)
			continue
		}
		connected[id] = true
		slog.Info("adb: wireless device connected", "device", id, "endpoint", s.address)
	}
}

// WatchWireless repeats discovery independently of the track-devices
// socket. This also restores connections when another client beat the
// supervisor to restarting adb or the device changed its advertised port.
func WatchWireless(ctx context.Context, adb string) {
	inv := inventory.New()
	tick := time.NewTicker(discoveryInterval)
	defer tick.Stop()
	for ctx.Err() == nil {
		if len(inv.Entries()) > 0 {
			connect(ctx, adb, inv, discover(ctx, adb))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

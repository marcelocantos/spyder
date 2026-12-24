// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/grandcat/zeroconf"

	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/notice"
)

const (
	connectService    = "_adb-tls-connect._tcp"
	discoveryWindow   = 2 * time.Second
	discoveryInterval = 5 * time.Second
)

// commandTimeout bounds each adb command of the wireless identity and route
// checks. It is a variable only so a test whose adb is a shell script on a
// loaded machine can give it room (SetCommandTimeoutForTest).
var commandTimeoutNS atomic.Int64

func init() { commandTimeoutNS.Store(int64(3 * time.Second)) }

func commandTimeout() time.Duration { return time.Duration(commandTimeoutNS.Load()) }

// SetCommandTimeoutForTest sets the bound on each wireless adb command and
// returns the call that restores it. For tests only: a stub adb that is a
// shell script can take longer than the real one when the machine is busy.
func SetCommandTimeoutForTest(d time.Duration) (restore func()) {
	old := commandTimeoutNS.Swap(int64(d))
	return func() { commandTimeoutNS.Store(old) }
}

const neverEnrolled = "it is on Wi-Fi but was never enrolled on this Mac; connect it by USB once to enroll it"

// A transport number is valid only on the current adb server. Never
// store it in the inventory, a reservation, a build ledger or an order.
type Transport struct {
	Name, Number, Model string
	// State is adb's own word for the row: device, unauthorized, offline.
	State       string
	Online, USB bool
	frame       *attachmentFrame
}

func ParseTransports(out string) []Transport {
	var rows []Transport
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || strings.HasPrefix(line, "List of devices") || f[0] == "*" {
			continue
		}
		t := Transport{Name: f[0], State: f[1], Online: f[1] == "device"}
		for _, field := range f[2:] {
			k, v, _ := strings.Cut(field, ":")
			switch k {
			case "usb":
				t.USB = v != ""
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
	ctx, cancel := context.WithTimeout(ctx, commandTimeout())
	defer cancel()
	cmd := exec.CommandContext(ctx, adb, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// Each track-devices frame (and EOF) retires the entire cache. A slow
// verification can only populate its original frame. No tracker means no
// caching, including for CLI callers and unmonitored custom adb servers.
type attachmentFrame struct {
	verified sync.Map // Transport -> inventory serial
	routes   sync.Map // inventory serial -> selected Transport
}

var attachments atomic.Pointer[attachmentFrame]

// Census captures the generation before reading adb transport numbers.
func Census(ctx context.Context, adb string) ([]Transport, error) {
	frame := attachments.Load()
	raw, err := run(ctx, adb, "devices", "-l")
	if err != nil {
		return nil, err
	}
	rows := ParseTransports(raw)
	for i := range rows {
		rows[i].frame = frame
	}
	return rows, nil
}

// Serial binds a network attachment to a USB-enrolled inventory device.
// Neither an advertised service name nor ro.serialno alone is evidence.
func (t Transport) Serial(ctx context.Context, inv *inventory.Store) string {
	return t.serial(ctx, "adb", inv)
}

func (t Transport) serial(ctx context.Context, adb string, inv *inventory.Store) string {
	if !t.Wireless() {
		return t.Name
	}
	if !t.Online || t.Number == "" {
		return ""
	}
	if t.frame != nil {
		if t.frame != attachments.Load() {
			return ""
		}
		if id, ok := t.frame.verified.Load(t); ok && known(inv, id.(string)) {
			return id.(string)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout())
	defer cancel()
	defer func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			NoAnswer(t.Selector()...)
		}
	}()
	id, err := run(ctx, adb, "-t", t.Number, "shell", "getprop", "ro.serialno")
	if err != nil || !known(inv, id) {
		return ""
	}
	if strings.Contains(strings.ToLower(t.Name), "_adb-tls-") && !strings.HasPrefix(t.Name, "adb-"+id+"-") {
		return ""
	}
	key, err := loadKey(id)
	if err != nil || !prove(ctx, adb, t, key) || (t.frame != nil && t.frame != attachments.Load()) {
		return ""
	}
	if t.frame != nil {
		t.frame.verified.Store(t, id)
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
// hardware's reservation and lifecycle gate. Never fall through to -s
// with an unverified network address.
func EndpointID(ctx context.Context, inv *inventory.Store, ref string) (string, error) {
	if inv == nil || inventory.StableAndroidID(ref) {
		return "", nil
	}
	if _, ok, err := inv.Resolve(ref); ok || err != nil {
		return "", err
	}
	rows, err := Census(ctx, "adb")
	if err != nil {
		return "", err
	}
	for _, t := range rows {
		if t.Name == ref {
			if id := t.Serial(ctx, inv); id != "" {
				return id, nil
			}
		}
	}
	return "", fmt.Errorf("unverified wireless adb endpoint %q; connect USB once to enroll the inventory device", ref)
}

// Select prefers a live USB transport. Only an independently verified
// wireless attachment can stand in for a missing USB serial. On failure
// preserve adb's normal error for the requested serial.
func Select(ctx context.Context, id string) []string {
	if t, wireless := pick(ctx, inventory.New(), id); wireless {
		return t.Selector()
	}
	return []string{"-s", id}
}

// pick finds the attachment that reaches inventory device id: its USB
// transport when one is online (wireless false), else a wireless
// attachment that proved the enrolled identity (wireless true). With
// neither, it returns the zero Transport and false.
func pick(ctx context.Context, inv *inventory.Store, id string) (t Transport, wireless bool) {
	if !known(inv, id) {
		return Transport{}, false
	}
	if frame := attachments.Load(); frame != nil {
		if row, ok := frame.routes.Load(id); ok {
			t := row.(Transport)
			return t, t.Wireless()
		}
	}
	rows, err := Census(ctx, "adb")
	if err != nil {
		return Transport{}, false
	}
	for _, t := range rows {
		if t.Online && t.Name == id {
			if t.frame != nil {
				t.frame.routes.Store(id, t)
			}
			return t, false
		}
	}
	// One hung phone must not spend the budget of another.
	ctx, cancel := context.WithCancel(ctx)
	var probes sync.WaitGroup
	defer probes.Wait()
	defer cancel()
	results := make(chan Transport, len(rows))
	pending := 0
	for _, t := range rows {
		if !t.Wireless() || !t.Online {
			continue
		}
		pending++
		probes.Go(func() {
			if t.Serial(ctx, inv) == id {
				results <- t
			} else {
				results <- Transport{}
			}
		})
	}
	for range pending {
		t := <-results
		if t.Name != "" && (t.frame == nil || t.frame == attachments.Load()) {
			if t.frame != nil {
				t.frame.routes.Store(id, t)
			}
			return t, true
		}
	}
	return Transport{}, false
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
	if id := instanceSerial(s.instance); known(inv, id) {
		return id
	}
	return ""
}

// instanceSerial is the hardware serial an adb mDNS instance name carries.
func instanceSerial(instance string) string {
	name, ok := strings.CutPrefix(instance, "adb-")
	i := strings.LastIndexByte(name, '-')
	if !ok || i <= 0 || i == len(name)-1 {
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

// Rejection reasons. Only a key or identity failure is cured over USB;
// saying "reconnect USB" for an unreachable endpoint sends the owner to
// plug in a phone that is already enrolled.
const (
	rejectUnproven    = "rejected wireless attachment: it did not prove the enrolled identity; reconnect USB to enroll"
	rejectNoRoute     = "rejected wireless attachment: the adb server has no route to the device although it advertises on this LAN"
	rejectConnectFail = "rejected wireless attachment: adb connect failed"
	rejectUnpaired    = "rejected wireless attachment: the phone does not accept this Mac's adb key; connect it by USB once and allow debugging"
)

// connectFailure names why adb connect did not attach, from its output
// (adb connect can exit zero on failure) and its error. A connect that
// errored or ran out of time never attached, so it says nothing about
// the device's identity.
func connectFailure(out string, err error) string {
	if strings.Contains(out, "No route to host") {
		return rejectNoRoute
	}
	if strings.Contains(out, "failed to authenticate") {
		return rejectUnpaired
	}
	if err != nil || strings.Contains(out, "failed to connect") {
		return rejectConnectFail
	}
	return rejectUnproven
}

func reject(ctx context.Context, adb, endpoint, why, detail string) {
	if ctx.Err() != nil {
		return
	}
	_, err := run(ctx, adb, "disconnect", endpoint)
	slog.Warn("adb: "+why, "endpoint", endpoint, "adb_output", detail, "disconnect_error", err)
}

// reconnects governs automatic reconnects for the daemon's lifetime.
var reconnects = newReconnectGovernor()

// now is the clock for reconnect governance; tests replace it.
var now = time.Now

func personalDevice(inv *inventory.Store, id string) bool {
	e, ok := inv.Lookup(id)
	return ok && e.Personal()
}

// connect runs one discovery round. It returns the devices advertising
// on the network and those with a proven wireless attachment.
func connect(ctx context.Context, adb string, inv *inventory.Store, found []service) (advertised, connected map[string]bool) {
	advertised, connected = map[string]bool{}, map[string]bool{}
	candidates := map[string]string{}
	addresses := map[string][]string{}
	for _, s := range found {
		if id := s.candidate(inv); id != "" {
			advertised[id] = true
			reconnects.advertised(id, s.address, now())
			candidates[s.address] = id
			if !slices.Contains(addresses[id], s.address) {
				addresses[id] = append(addresses[id], s.address)
			}
			candidates[s.instance+"."+connectService] = id
		}
	}
	attached.collect(ctx, adb, now())
	// A blocker describes this discovery round only. In particular the
	// last device leaving the network produces an empty candidate set.
	blockers.Range(func(key, _ any) bool {
		id := key.(string)
		if !advertised[id] {
			clearBlocked(id)
		}
		return true
	})
	rows, err := Census(ctx, adb)
	if err != nil {
		return
	}
	// Every wireless attachment has a record, advertised or not, so that
	// none escapes the liveness check (a restart meets phones asleep).
	ids := attached.identify(ctx, adb, inv, rows, candidates, now())
	seen := map[string]bool{}
	// Only a proven attachment suppresses an attempt at another address.
	// Leave unrelated adb clients' connections alone.
	for _, t := range rows {
		if !t.Wireless() || !t.Online {
			continue
		}
		expected := candidates[strings.TrimSuffix(t.Name, ".")]
		id, judged := ids[t.Name]
		if !judged {
			seen[t.Name] = true // being checked: leave it be this round
			continue
		}
		if expected != "" && id != expected {
			// A daemon that never enrolled this device cannot tell the
			// genuine phone from an impostor, and the attachment may be
			// another daemon's: leave it alone.
			if _, err := loadKey(expected); err != nil {
				noteBlocked(expected, neverEnrolled, recoverUSB)
				seen[t.Name] = true
				continue
			}
			if t.frame == nil || t.frame == attachments.Load() {
				reject(ctx, adb, t.Name, rejectUnproven, "")
				noteBlocked(expected, "its Wi-Fi attachment did not prove the identity enrolled over USB; connect it by USB once to enroll it again", recoverUSB)
				seen[t.Name] = true
			}
			continue
		}
		if id != "" {
			connected[id] = true
			address := t.Name // or an mDNS name, which outlives a port change
			if !slices.Contains(addresses[id], address) && len(addresses[id]) > 0 && strings.Contains(address, connectService) {
				address = addresses[id][0]
			}
			attached.proven(t, id, address, now())
			reconnects.seen(id, now())
			noteReachable(id, t.Name)
		}
	}
	attached.check(ctx, adb, addresses, now())
	for _, s := range found {
		id := s.candidate(inv)
		if id == "" || connected[id] || seen[s.address] || ctx.Err() != nil {
			continue
		}
		seen[s.address] = true
		if _, err := loadKey(id); err != nil {
			slog.Debug("adb: connect USB once to enroll wireless device", "device", id)
			noteBlocked(id, neverEnrolled, recoverUSB)
			continue
		}
		if ok, why := reconnects.allow(id, s.address, now()); !ok {
			helps := recoverUSB // the delay follows a failed identity proof
			if reconnects.dropping(id, now()) {
				helps = recoverResume
			}
			noteBlocked(id, why, helps)
			continue
		}
		// adb connect can exit zero on failure. Re-read the transport
		// number and authenticate this attachment, not just its address.
		out, err := run(ctx, adb, "connect", s.address)
		if err == nil {
			// Connecting can itself race the track-devices frame. Do
			// not reuse an earlier proof or publish into a stale cache.
			raw, _ := run(ctx, adb, "devices", "-l")
			for _, t := range ParseTransports(raw) {
				if t.Name == s.address && t.serial(ctx, adb, inv) == id {
					connected[id] = true
					attached.proven(t, id, s.address, now())
					break
				}
			}
		}
		if !connected[id] {
			why, helps := connectFailure(out, err), recoverToggle
			detail := out
			if detail == "" && err != nil {
				detail = err.Error()
			}
			if why == rejectUnpaired {
				helps = recoverUSB
			}
			if why == rejectNoRoute {
				why, helps = noteNoRoute(ctx, DefaultAddr, id, s.address)
				why = "rejected wireless attachment: " + why
			}
			reject(ctx, adb, s.address, why, detail)
			short := strings.TrimPrefix(why, "rejected wireless attachment: ")
			if why == rejectUnproven {
				reconnects.failed(id, s.address, short, now())
				helps = recoverUSB
			}
			noteBlocked(id, short, helps)
			continue
		}
		noteReachable(id, s.address)
		reconnects.connected(id, s.address, personalDevice(inv, id), now())
		slog.Info("adb: wireless device connected", "device", id, "endpoint", s.address)
	}
	return
}

// sleptAfter is how far the wall clock must outrun the monotonic one,
// which stops while the Mac sleeps, to count as a wake. A slow discovery
// round advances both.
const sleptAfter = 30 * time.Second

// WatchWireless repeats discovery independently of the track-devices
// socket. This also restores connections when another client beat the
// supervisor to restarting adb or the device changed its advertised port.
// sink, which may be nil, hears when a personal device stays unusable.
func WatchWireless(ctx context.Context, adb string, sink notice.Sink) {
	inv := inventory.New()
	tick := time.NewTicker(discoveryInterval)
	defer tick.Stop()
	var enrolled map[Transport]bool
	watch := newReachWatch(sink)
	var last time.Time
	defer attached.probes.Wait()
	for ctx.Err() == nil {
		start := now()
		if !last.IsZero() && start.Round(0).Sub(last.Round(0))-start.Sub(last) > sleptAfter {
			slog.Info("adb: the Mac slept; retrying wireless reconnects")
			reconnects.woke()
			attached.woke(start)
		}
		last = start
		if len(inv.Entries()) > 0 {
			enrolled = enrollAttached(ctx, adb, inv, enrolled)
			advertised, usable := connect(ctx, adb, inv, discover(ctx, adb))
			for id := range usbAttached {
				usable[id] = true
			}
			if ctx.Err() == nil {
				watch.observe(inv, advertised, usable, now().Round(0))
			}
		}
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				waiting = false
			case r := <-attached.results:
				// A dropped phone may be waiting at a new address.
				waiting = !attached.apply(ctx, adb, r, now())
			}
		}
	}
}

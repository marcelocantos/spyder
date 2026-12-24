// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/paths"
)

// Noticing a phone that vanished, without waking the ones that did not
// (🎯T357).
//
// By default the adb server sends a TCP keepalive on every network
// attachment each second, and drops one that misses ten. Each keepalive
// that reaches a sleeping phone wakes its processor: on 2026-12-24 they
// were 90% of the packets that woke the owner's Fold, and it was awake
// 98% of two days. So Spyder starts the server with keepalives off, and
// finds dead attachments itself.
//
// The rule: every wireless attachment in the adb census has a record,
// whoever advertises or not. A record is asked for a sign of life only
// while it has a reason: its phone stopped advertising wireless
// debugging or advertises another address (both judged afresh each
// round), or a suspicion no answer has yet settled (the Mac slept, a
// command got no reply, it did not prove its identity). Each record is
// asked at most once per probeFloor, and after an answer backs off. A
// fact not heard before skips the backoff, never the floor. Only silence
// drops an attachment, only one known to be an enrolled device's, and
// with an ordinary `adb disconnect`, so the attachment cache, link
// history, reach watch and reconnect governor see what they always saw.
// Probes run beside the discovery loop, which alone owns the records.

// KeepaliveEnv is the adb server's keepalive interval in seconds; 0 is
// off. adb reads it in the server, as it opens each connection.
const KeepaliveEnv = "ADB_TCP_KEEPALIVE_INTERVAL"

// Any adb command starts the server when it is down, so every adb this
// process runs must carry the setting, not only `adb start-server`.
func init() { keepaliveOff() }

// keepaliveOff sets KeepaliveEnv for this process unless the caller
// already chose a value.
func keepaliveOff() {
	if os.Getenv(KeepaliveEnv) == "" {
		_ = os.Setenv(KeepaliveEnv, "0")
	}
}

// keepaliveWakes is the longest keepalive interval worth reporting: a
// probe every five minutes is no more than Spyder's own checks send.
const keepaliveWakes = 300

// KeepaliveFault says why the adb server at pid keeps wireless phones
// awake, or "" when it does not or its environment cannot be read. A
// server started by a client that lacks KeepaliveEnv has adb's default.
func KeepaliveFault(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	out, err := hostCommand(ctx, "ps", "eww", "-o", "command=", "-p", strconv.Itoa(pid))
	if err != nil {
		return ""
	}
	return keepaliveFault(string(out))
}

func warnKeepalive(ctx context.Context, addr string) {
	if fault := KeepaliveFault(ctx, serverPIDOf(addr)); fault != "" {
		slog.Warn("adb server: " + fault + "; run `adb kill-server` when no device is in use")
	}
}

func keepaliveFault(command string) string {
	words := strings.Fields(command)
	// Without PATH the environment is not in the output (ps shows it
	// only for the caller's own processes).
	if !slices.ContainsFunc(words, func(w string) bool { return strings.HasPrefix(w, "PATH=") }) {
		return ""
	}
	interval := 1 // adb's default, also used for a value it cannot parse
	for _, w := range words {
		if v, ok := strings.CutPrefix(w, KeepaliveEnv+"="); ok {
			if n, err := strconv.Atoi(v); err == nil {
				interval = n
			}
		}
	}
	if interval <= 0 || interval >= keepaliveWakes {
		return ""
	}
	return fmt.Sprintf("it probes each wireless phone every %d s, which keeps a sleeping phone awake; another program started it without %s=0", interval, KeepaliveEnv)
}

const (
	// quietAfter is how long a phone's advertisement must be missing
	// before its attachment is in doubt: a missed round or two is normal.
	quietAfter = 3 * discoveryInterval
	// probeFloor is the least time between two probes of one attachment,
	// whatever is heard about it meanwhile.
	probeFloor = time.Minute
	// An attachment that answered is not asked again for livenessBase,
	// doubling to livenessMax. A sleeping phone may not advertise, and
	// each probe wakes it.
	livenessBase = 5 * time.Minute
	livenessMax  = 30 * time.Minute
)

// livenessTimeout is how long an attachment may stay silent before it is
// dropped: what adb's own ten one-second keepalives allowed. A variable
// only for tests.
var livenessTimeout = 10 * time.Second

// The suspicions, which stand until the phone answers.
const (
	suspectSlept    = "the Mac slept"
	suspectNoAnswer = "a command to it got no answer"
	suspectUnproven = "it did not prove its identity"
	suspectStuck    = "adb would not disconnect it after it stayed silent"
)

// attachment is the record of one wireless attachment: one transport
// number on one adb server.
type attachment struct {
	t      Transport
	server uint64 // serverGeneration it was seen on
	// id is the enrolled device whose attachment this is, "" for one not
	// known to be any (another client's): that one is never dropped.
	id     string
	proven bool // it proved id's identity, so it is a working route

	home       string          // advertised address it reaches, "" not yet heard
	advertised time.Time       // when the phone last advertised anywhere
	atHome     time.Time       // since when it has advertised home without a break
	elsewhere  map[string]bool // other addresses already heard of
	suspicion  string

	next    time.Time // backoff: no probe or new proof before this
	probed  time.Time // when the last probe began
	probing bool
	answers int // in a row without the phone staying home since
	drops   int // failed disconnects in a row
}

// observe takes one round's advertised addresses for the phone and
// returns why the attachment may be dead, "" if nothing says so.
func (a *attachment) observe(addresses []string, now time.Time) string {
	if len(addresses) > 0 {
		a.advertised = now
		if a.home == "" {
			a.home = addresses[0]
		}
	}
	if slices.Contains(addresses, a.home) {
		if a.atHome.IsZero() {
			a.atHome = now
		}
		// One sighting amid other addresses does not end the backoff.
		if now.Sub(a.atHome) >= quietAfter {
			a.answers = 0
		}
		return a.suspicion
	}
	a.atHome = time.Time{}
	if len(addresses) > 0 {
		// Until this attachment goes, it hides the new address.
		for _, address := range addresses {
			if !a.elsewhere[address] {
				if a.elsewhere == nil {
					a.elsewhere = map[string]bool{}
				}
				a.elsewhere[address], a.next = true, time.Time{}
			}
		}
		return "it now advertises at " + strings.Join(slices.Sorted(slices.Values(addresses)), ", ")
	}
	if now.Sub(a.advertised) >= quietAfter {
		return "it stopped advertising wireless debugging"
	}
	return a.suspicion
}

// liveness holds the records. It belongs to the discovery loop and is
// not locked; only the probes run elsewhere, and they report by channel.
type liveness struct {
	m       map[string]*attachment // by adb's name
	results chan probeResult
	probes  sync.WaitGroup
	pending int       // probes whose result has not been applied
	epoch   int       // advances on each wake
	settled time.Time // no probe before this, after a wake
	silent  func(ctx context.Context, adb string, t Transport) bool
}

type probeResult struct {
	a      *attachment
	epoch  int
	why    string
	silent bool
}

func newLiveness() *liveness {
	return &liveness{m: map[string]*attachment{}, results: make(chan probeResult, 16), silent: isSilent}
}

var attached = newLiveness()

// record returns t's record, nil if there is none for this transport.
func (l *liveness) record(t Transport) *attachment {
	a := l.m[t.Name]
	if a == nil || a.t.Number != t.Number || a.server != serverGeneration.Load() {
		return nil
	}
	return a
}

func (l *liveness) add(t Transport, id string, now time.Time) *attachment {
	t.frame = nil
	a := &attachment{t: t, server: serverGeneration.Load(), id: id, advertised: now}
	l.m[t.Name] = a
	return a
}

// proven records that t is id's attachment and reaches it at address.
func (l *liveness) proven(t Transport, id, address string, now time.Time) {
	// An mDNS name is no address, and outlives a port change.
	if strings.Contains(address, connectService) {
		address = ""
	}
	a := l.record(t)
	if a == nil || a.id != id {
		a = l.add(t, id, now)
	}
	if a.proven {
		return
	}
	a.proven, a.home = true, address
	if a.suspicion == suspectUnproven {
		a.suspicion = ""
	}
	rememberAttachment(id, t.Name)
}

// woke doubts every attachment: the Mac slept, and a phone may have left
// or the Mac changed address meanwhile. The Mac's own Wi-Fi gets a moment
// to come back first, and a probe that spanned the sleep says nothing.
func (l *liveness) woke(now time.Time) {
	l.epoch++
	l.settled = now.Add(quietAfter)
	for _, a := range l.m {
		a.next, a.probed, a.suspicion = time.Time{}, time.Time{}, suspectSlept
	}
}

// identify brings the records into line with a census and says which
// device each wireless attachment is: an entry per attachment it can
// speak for, "" for one that did not prove an identity. expected is the
// device advertising under each attachment's name, if any.
//
// It contacts a phone only for an attachment that is new, is advertised,
// or is unproven and due, and all of them at once: a silent phone does
// not hold up the others.
func (l *liveness) identify(ctx context.Context, adb string, inv *inventory.Store, rows []Transport, expected map[string]string, now time.Time) map[string]string {
	ids := map[string]string{}
	present := map[string]bool{}
	var ask []Transport
	for _, t := range rows {
		if !t.Wireless() || !t.Online {
			continue
		}
		present[t.Name] = true
		a := l.record(t)
		want := expected[strings.TrimSuffix(t.Name, ".")]
		switch {
		case a != nil && a.probing:
			if a.proven {
				ids[t.Name] = a.id
			}
		case want == "" && a != nil && a.proven && known(inv, a.id):
			ids[t.Name] = a.id
		case want == "" && a != nil && (now.Before(a.next) || now.Before(a.probed.Add(probeFloor))):
		default:
			ask = append(ask, t)
		}
	}
	for name, a := range l.m {
		if !present[name] && !a.probing {
			delete(l.m, name)
		}
	}
	proofs := make([]string, len(ask))
	var asking sync.WaitGroup
	for i, t := range ask {
		asking.Go(func() { proofs[i] = t.serial(ctx, adb, inv) })
	}
	asking.Wait()
	for i, t := range ask {
		id := proofs[i]
		ids[t.Name] = id
		if id != "" || expected[strings.TrimSuffix(t.Name, ".")] != "" || ctx.Err() != nil {
			continue // proven, or the caller judges it against its advertisement
		}
		// Unproven and unadvertised: a dead attachment cannot prove
		// anything, so follow one known from before to be ours.
		a := l.record(t)
		if a == nil {
			a = l.add(t, claimant(inv, t.Name), now)
		}
		a.proven = false
		if a.id != "" {
			a.suspicion = suspectUnproven // the probe's answer sets the backoff
			continue
		}
		a.next = now.Add(min(probeFloor<<min(a.answers, 8), livenessMax))
		a.answers++
	}
	return ids
}

// check starts a probe of each attachment that has a reason and is due.
func (l *liveness) check(ctx context.Context, adb string, advertised map[string][]string, now time.Time) {
	for _, a := range l.m {
		if _, ok := unanswered.Load(a.t.Number); ok && a.suspicion == "" {
			a.suspicion, a.next = suspectNoAnswer, time.Time{}
		}
		if a.id == "" {
			continue
		}
		why := a.observe(advertised[a.id], now)
		if why == "" || a.probing || now.Before(l.settled) || now.Before(a.next) || now.Before(a.probed.Add(probeFloor)) {
			continue
		}
		a.probing, a.probed = true, now
		t, epoch, silent := a.t, l.epoch, l.silent
		l.pending++
		l.probes.Go(func() {
			r := probeResult{a: a, epoch: epoch, why: why, silent: silent(ctx, adb, t)}
			select {
			case l.results <- r:
			case <-ctx.Done():
			}
		})
	}
	unanswered.Clear()
}

// collect applies the probes that have finished, without waiting.
func (l *liveness) collect(ctx context.Context, adb string, now time.Time) {
	for {
		select {
		case r := <-l.results:
			l.apply(ctx, adb, r, now)
		default:
			return
		}
	}
}

// apply acts on one probe and reports whether it dropped the attachment.
func (l *liveness) apply(ctx context.Context, adb string, r probeResult, now time.Time) bool {
	l.pending--
	a := r.a
	a.probing = false
	// Never act on a transport number from another adb server, which
	// reuses them.
	if l.m[a.t.Name] != a || a.server != serverGeneration.Load() || r.epoch != l.epoch || ctx.Err() != nil {
		return false
	}
	if !r.silent {
		spacing := min(livenessBase<<min(a.answers, 8), livenessMax)
		a.suspicion, a.next, a.drops = "", now.Add(spacing), 0
		a.answers++
		slog.Info("adb: a wireless attachment in doubt was not silent", "device", a.id, "endpoint", a.t.Name, "doubt", r.why, "next_check_in", spacing)
		return false
	}
	rows, err := Census(ctx, adb)
	if err != nil {
		a.suspicion = r.why
		return false
	}
	// Only this attachment, not one that took its name meanwhile.
	if !slices.ContainsFunc(rows, func(t Transport) bool { return t.Name == a.t.Name && t.Number == a.t.Number }) ||
		a.server != serverGeneration.Load() {
		delete(l.m, a.t.Name) // adb already let it go
		return false
	}
	if _, err := run(ctx, adb, "disconnect", a.t.Name); err != nil {
		retry := min(probeFloor<<min(a.drops, 8), livenessMax)
		a.suspicion, a.next = suspectStuck, now.Add(retry)
		a.drops++
		slog.Warn("adb: could not drop a silent wireless attachment", "device", a.id, "endpoint", a.t.Name, "why", r.why, "error", err, "retry_in", retry)
		return false
	}
	delete(l.m, a.t.Name)
	slog.Warn("adb: dropped a dead wireless attachment", "device", a.id, "endpoint", a.t.Name, "why", r.why, "silent_for", livenessTimeout)
	return true
}

// unanswered holds the transport numbers that commands got no reply from,
// until the discovery loop's next round.
var unanswered sync.Map

// NoAnswer tells wireless discovery that a command ran out of time on the
// device adb selected with these arguments. Real work that meets silence
// has the attachment checked at once rather than when its backoff ends.
// Selectors other than a transport number are ignored.
func NoAnswer(selector ...string) {
	if len(selector) >= 2 && selector[0] == "-t" {
		unanswered.Store(selector[1], true)
	}
}

// isSilent reports whether nothing came back over t in time. Any answer,
// a refusal included, means the link works or adb is already closing it.
func isSilent(ctx context.Context, adb string, t Transport) bool {
	probe, cancel := context.WithTimeout(ctx, livenessTimeout)
	defer cancel()
	cmd := exec.CommandContext(probe, adb, append(t.Selector(), "shell", ":")...)
	cmd.WaitDelay = time.Second
	return cmd.Run() != nil && errors.Is(probe.Err(), context.DeadlineExceeded)
}

// The last attachment each enrolled device proved, kept across restarts:
// a phone already dead when Spyder starts can prove nothing, and adb's
// name for it (an address) does not say whose it is.
func attachmentsPath() string { return filepath.Join(paths.Base(), "wireless", "attachments.json") }

func loadAttachments() map[string]string {
	names := map[string]string{}
	if b, err := os.ReadFile(attachmentsPath()); err == nil {
		if err := json.Unmarshal(b, &names); err != nil {
			slog.Warn("adb: wireless attachment record unreadable", "path", attachmentsPath(), "error", err)
		}
	}
	return names
}

func rememberAttachment(id, name string) {
	names := loadAttachments()
	if names[id] == name {
		return
	}
	names[id] = name
	b, err := json.Marshal(names)
	if err == nil {
		tmp := attachmentsPath() + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, attachmentsPath())
		}
	}
	if err != nil {
		slog.Warn("adb: cannot record a wireless attachment; after a restart a dead one may linger", "device", id, "error", err)
	}
}

// claimant is the enrolled device known to own the attachment adb calls
// name, without asking it: adb's mDNS name carries the hardware serial,
// and an address is one the device proved before. "" for any other, which
// may be another client's and is left alone.
func claimant(inv *inventory.Store, name string) string {
	id := ""
	if instance, ok := strings.CutSuffix(strings.TrimSuffix(name, "."), "."+connectService); ok {
		id = instanceSerial(instance)
	} else {
		for serial, proven := range loadAttachments() {
			if proven == name {
				id = serial
			}
		}
	}
	if !known(inv, id) {
		return ""
	}
	if _, err := loadKey(id); err != nil {
		return ""
	}
	return id
}

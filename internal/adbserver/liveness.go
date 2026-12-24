// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Noticing a phone that vanished, without waking the ones that did not
// (🎯T357).
//
// By default the adb server sends a TCP keepalive on every network
// attachment each second, and drops one that misses ten. Each keepalive
// that reaches a sleeping phone wakes its processor: on 2026-12-24 they
// were 90% of the packets that woke the owner's Fold, and it was awake
// 98% of two days. So Spyder starts the server with keepalives off, and
// finds dead attachments itself, from evidence that costs the phone
// nothing: it stopped advertising wireless debugging, it advertises a
// new address, or the Mac slept. Only then does it send the phone a
// command, and only silence to that command drops the attachment. The
// drop is an ordinary `adb disconnect`, so the attachment cache, link
// history, reach watch and reconnect governor see what they always saw.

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
	// An attachment that answered is not checked again for livenessBase,
	// doubling to livenessMax while its phone stays unadvertised there. A
	// sleeping phone may not advertise, and each check wakes it.
	livenessBase = 5 * time.Minute
	livenessMax  = 30 * time.Minute
)

// livenessTimeout is how long an attachment may stay silent before it is
// dropped: what adb's own ten one-second keepalives allowed. A variable
// only for tests.
var livenessTimeout = 10 * time.Second

type attachment struct {
	t       Transport
	id      string
	address string    // where the phone advertised when this was learned
	last    time.Time // when the phone last advertised
	doubt   string    // why the attachment may be dead, "" if nothing says so
	moved   []string  // the addresses doubt last arose from
	next    time.Time // no check before this
	quiet   int       // checks answered since the phone last advertised here
}

// liveness follows the wireless attachments that proved an enrolled
// identity. It belongs to the discovery loop and is not locked.
type liveness struct{ m map[string]*attachment } // by adb's name

func newLiveness() *liveness { return &liveness{m: map[string]*attachment{}} }

var attached = newLiveness()

// proven records that t is id's attachment and that id advertises at
// address.
func (l *liveness) proven(t Transport, id, address string, now time.Time) {
	t.frame = nil
	if a := l.m[t.Name]; a != nil && a.t.Number == t.Number && a.id == id {
		return
	}
	l.m[t.Name] = &attachment{t: t, id: id, address: address, last: now}
}

// woke doubts every attachment: the Mac slept, and a phone may have left
// or the Mac changed address meanwhile. The Mac's own Wi-Fi gets a moment
// to come back first.
func (l *liveness) woke(now time.Time) {
	for _, a := range l.m {
		a.doubt, a.next = "the Mac slept", now.Add(quietAfter)
	}
}

// due takes one round's advertised addresses by device and returns the
// attachments to check now.
func (l *liveness) due(advertised map[string][]string, now time.Time) []*attachment {
	var due []*attachment
	for _, a := range l.m {
		addresses := advertised[a.id]
		switch {
		case len(addresses) == 0:
			if now.Sub(a.last) >= quietAfter && a.doubt == "" {
				a.doubt = "it stopped advertising wireless debugging"
			}
		case !slices.Contains(addresses, a.address):
			// Until this attachment goes, it hides the new address.
			a.last = now
			a.doubt = "it now advertises at " + strings.Join(addresses, ", ")
			slices.Sort(addresses)
			if !slices.Equal(addresses, a.moved) {
				// A new address is news whenever the last check was.
				a.moved, a.next = addresses, time.Time{}
			}
		default:
			a.last, a.quiet, a.moved = now, 0, nil
		}
		if a.doubt != "" && !now.Before(a.next) {
			due = append(due, a)
		}
	}
	return due
}

// check asks each attachment in doubt for a sign of life and disconnects
// the silent ones.
func (l *liveness) check(ctx context.Context, adb string, advertised map[string][]string, now time.Time) {
	due := l.due(advertised, now)
	if len(due) == 0 {
		return
	}
	rows, err := Census(ctx, adb)
	if err != nil {
		return
	}
	online := func(a *attachment) bool {
		return slices.ContainsFunc(rows, func(t Transport) bool {
			return t.Name == a.t.Name && t.Number == a.t.Number && t.Online
		})
	}
	for _, a := range due {
		if !online(a) {
			delete(l.m, a.t.Name) // adb already let it go
			continue
		}
		why := a.doubt
		silent := isSilent(ctx, adb, a.t)
		if ctx.Err() != nil {
			return
		}
		if silent {
			// Only this attachment, not one that took its name meanwhile.
			if rows, err = Census(ctx, adb); err != nil {
				return
			}
			if online(a) {
				_, err := run(ctx, adb, "disconnect", a.t.Name)
				slog.Warn("adb: dropped a dead wireless attachment", "device", a.id, "endpoint", a.t.Name, "why", why, "silent_for", livenessTimeout, "disconnect_error", err)
			}
			delete(l.m, a.t.Name)
			continue
		}
		spacing := min(livenessBase<<min(a.quiet, 8), livenessMax)
		a.doubt, a.next = "", now.Add(spacing)
		a.quiet++
		slog.Info("adb: a wireless attachment in doubt was not silent", "device", a.id, "endpoint", a.t.Name, "doubt", why, "next_check_in", spacing)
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

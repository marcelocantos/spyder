// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/notice"
)

// Unattended work over Wi-Fi (🎯T322).
//
// A wireless attachment is addressed by a transport number (-t N) that
// is valid only on the adb server that issued it: a server restart can
// hand the same number to another phone between Spyder's identity check
// and the command it guards. So no unattended command over Wi-Fi relies
// on an earlier check. Each one carries its own: the command runs as
// `adb -t N shell '<guard> <command>'`, and the guard, executed by the
// same shell on the same device just before the command, exits unless
// that device holds the identity secret planted over USB at enrolment.
// A phone that is not the enrolled device never runs the command,
// whichever device -t N reaches by the time it is sent.

// IdentityMismatch is what a guard prints (to stderr) when the device
// that received the command is not the enrolled one.
const IdentityMismatch = "spyder-wireless-identity-mismatch"

// guardExit is the guard's exit status on a mismatch.
const guardExit = 97

// ErrIdentity is a command over Wi-Fi refused on the device because the
// device that received it did not prove it is the enrolled one.
var ErrIdentity = errors.New("the Wi-Fi adb attachment did not prove it is the enrolled device")

// Route is how an unattended command reaches an inventory device.
type Route struct {
	// Selector is adb's device selection: -s <serial> for USB (and for no
	// attachment at all, so adb gives its usual "not found").
	Selector []string
	// Wireless is true for a verified Wi-Fi attachment; then every
	// command must go through Wrap.
	Wireless bool
	// Attached is true when USB or a verified Wi-Fi attachment reaches
	// the device.
	Attached bool
	// Transport is the attachment's transport id ("" if unknown), for
	// telling one attachment from the next.
	Transport string

	t     Transport
	guard string
	key   string
}

// UnattendedRoute picks USB when the device is attached by USB, else a
// Wi-Fi attachment that proved the enrolled identity. Wi-Fi is never
// chosen for a device without an enrolment secret on this host.
func UnattendedRoute(ctx context.Context, id string) Route {
	usb := Route{Selector: []string{"-s", id}}
	t, wireless := pick(ctx, inventory.New(), id)
	if !wireless {
		usb.Attached = t.Name != ""
		usb.Transport = t.Number
		return usb
	}
	key, err := loadKey(id)
	if err != nil {
		return usb
	}
	return Route{Selector: t.Selector(), Wireless: true, Attached: true, Transport: t.Number, t: t, guard: guardScript(key), key: key}
}

// guardScript proves, on the device, that it holds the secret: the
// marker's content must hash to the value its own name was derived
// from, which only the enrolled secret does. Nothing leaves the device.
func guardScript(key string) string {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	return fmt.Sprintf(`case "$(sha256sum < %s 2>/dev/null)" in "%s "*) ;; *) echo %s >&2; exit %d;; esac; `,
		marker(key), sum, IdentityMismatch, guardExit)
}

// Wrapped is one unattended command, rewritten for a Wi-Fi route.
type Wrapped struct {
	Args []string // adb's arguments, selector included
	// Stdin, when set, is a local file to feed the command (a push
	// rewritten as a guarded write on the device).
	Stdin string
	// ProveAround is set for a command that cannot carry a guard (adb
	// reverse, which the adb server handles): Prove must pass before
	// it is sent and again after.
	ProveAround bool
}

// Wrap rewrites the per-device part of an adb command (what follows
// `-s <serial>`) for this Wi-Fi route. A command it does not know how to
// guard is refused, never sent unguarded.
func (r Route) Wrap(cmd []string) (Wrapped, error) {
	if !r.Wireless {
		return Wrapped{Args: append(append([]string{}, r.Selector...), cmd...)}, nil
	}
	sel := r.t.Selector()
	guarded := func(script string) Wrapped {
		return Wrapped{Args: append(append([]string{}, sel...), "shell", r.guard+script)}
	}
	if len(cmd) == 0 {
		return Wrapped{}, errors.New("empty adb command")
	}
	switch cmd[0] {
	case "shell":
		// adb joins a shell command's words with spaces; so does this.
		if len(cmd) < 2 || strings.HasPrefix(cmd[1], "-") {
			return Wrapped{}, fmt.Errorf("adb shell %q cannot be guarded for Wi-Fi", strings.Join(cmd[1:], " "))
		}
		return guarded(strings.Join(cmd[1:], " ")), nil
	case "logcat":
		for _, a := range cmd[1:] {
			if !shellSafe(a) {
				return Wrapped{}, fmt.Errorf("logcat argument %q cannot be guarded for Wi-Fi", a)
			}
		}
		return guarded(strings.Join(cmd, " ")), nil
	case "push":
		if len(cmd) != 3 || !shellSafe(cmd[2]) {
			return Wrapped{}, errors.New("this push cannot be guarded for Wi-Fi")
		}
		w := guarded("cat > " + cmd[2])
		w.Stdin = cmd[1]
		return w, nil
	case "reverse":
		return Wrapped{Args: append(append([]string{}, sel...), cmd...), ProveAround: true}, nil
	}
	return Wrapped{}, fmt.Errorf("adb %s is not sent over Wi-Fi unattended", cmd[0])
}

// shellSafe admits a word that means the same to the device's shell
// unquoted: device paths, options and numbers Spyder builds itself.
func shellSafe(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.ContainsRune("/._-=:+,@", c):
		default:
			return false
		}
	}
	return true
}

// Prove asks the device on this route's transport for a fresh proof of
// the enrolled identity (for a command that cannot carry the guard).
func (r Route) Prove(ctx context.Context) bool {
	return r.Wireless && prove(ctx, "adb", r.t, r.key)
}

// Reverse binds the adb service to a single already-selected transport.
// The command connection must span the fresh proof. No retry or redial
// is allowed after selection, even for cleanup. The caller checks the
// proof again on return. adb reverse uses two OKAYs for a write (the
// service connection and adbd's result) and a length-prefixed list.
func (r Route) Reverse(ctx context.Context, args []string) ([]byte, error) {
	var service string
	switch {
	case len(args) == 1 && args[0] == "--list":
		service = "reverse:list-forward"
	case len(args) == 2 && args[0] == "--remove" && tcpPort(args[1]):
		service = "reverse:killforward:" + args[1]
	case len(args) == 3 && args[0] == "--no-rebind" && args[1] == args[2] && tcpPort(args[1]):
		service = "reverse:forward:norebind:" + args[1] + ";" + args[2]
	default:
		return nil, errors.New("unsupported unattended reverse command")
	}
	addr := serverAddress()
	if !r.Wireless || addr == "" {
		return nil, ErrIdentity
	}
	ctx, cancel := context.WithTimeout(ctx, 2*commandTimeout())
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	read := func(n int) ([]byte, error) {
		buf := make([]byte, n)
		_, err := io.ReadFull(conn, buf)
		return buf, err
	}
	frame := func() ([]byte, error) {
		header, err := read(4)
		if err != nil {
			return nil, err
		}
		n, err := strconv.ParseUint(string(header), 16, 16)
		if err != nil {
			return nil, err
		}
		return read(int(n))
	}
	request := func(req string) error {
		if req != "" {
			if _, err := fmt.Fprintf(conn, "%04x%s", len(req), req); err != nil {
				return err
			}
		}
		status, err := read(4)
		if err != nil {
			return err
		}
		if string(status) == "FAIL" {
			reason, err := frame()
			if err != nil {
				return err
			}
			return fmt.Errorf("adb reverse refused: %s", reason)
		}
		if string(status) != "OKAY" {
			return fmt.Errorf("unexpected adb reverse status %q", status)
		}
		return nil
	}
	if err := request("host:transport-id:" + r.Transport); err != nil {
		return nil, err
	}
	if !r.Prove(ctx) || ctx.Err() != nil {
		return nil, errors.Join(ErrIdentity, ctx.Err())
	}
	if err := request(service); err != nil {
		return nil, err
	}
	if service == "reverse:list-forward" {
		return frame()
	}
	return nil, request("")
}

func tcpPort(spec string) bool {
	port, ok := strings.CutPrefix(spec, "tcp:")
	n, err := strconv.ParseUint(port, 10, 16)
	return ok && err == nil && n > 0
}

// Mismatched reports a guard's refusal in a command's output.
func Mismatched(stdout, stderr []byte) bool {
	return strings.Contains(string(stderr), IdentityMismatch) || strings.Contains(string(stdout), IdentityMismatch)
}

// Why Wi-Fi does not reach an inventory device, by hardware id, as the
// discovery loop last saw it. Cleared when an attachment proves itself.
type wirelessBlock struct {
	why   string
	helps recovery
	until time.Time
}

// recovery is what helps against a blocker. It is recorded where the cause
// is known, so that no notice offers a step that cannot help. It names the
// advice: two causes that need different advice never share a value, while
// the reason's wording may vary (failure counts) under one value.
type recovery int

const (
	// recoverToggle: spyder retries every round; if that is not enough,
	// Wireless debugging off and on gives the phone a new port.
	recoverToggle recovery = iota
	// recoverResume: spyder is waiting out a delay that Resume clears.
	recoverResume
	// recoverUSB: only a USB connection enrols the phone. The reason says so.
	recoverUSB
	// The faults on this Mac. Each asks for something different, so each
	// is its own value: a notice is replaced when the value changes.
	//
	// recoverMacRestart: spyder restarts the adb server itself once idle.
	recoverMacRestart
	// recoverMacPermission: spyder will not restart it; the reason says
	// which setting the owner must change.
	recoverMacPermission
	// recoverMacNetwork: nothing on the Mac reaches the phone; the reason
	// says to check the permission and the shared network.
	recoverMacNetwork
	// recoverWait: not yet diagnosed; spyder keeps retrying.
	recoverWait
)

// resumeCommand retries one device's reconnects. device is an alias or serial.
func resumeCommand(device string) string {
	return "spyder wifi_resume --device=" + notice.ShellQuote(device)
}

var blockers sync.Map // id -> wirelessBlock

// Bound stale diagnoses even when discovery itself stops or stalls.
func noteBlocked(id, why string, helps recovery) {
	blockers.Store(id, wirelessBlock{why, helps, time.Now().Add(3 * discoveryInterval)})
}
func clearBlocked(id string) { blockers.Delete(id) }

// WirelessBlocker says why the device advertises on Wi-Fi but Spyder
// cannot use that, or "" when nothing is known against it.
func WirelessBlocker(id string) string {
	why, helps := wirelessBlocker(id)
	if helps == recoverResume {
		why += " (`" + resumeCommand(id) + "` retries now)"
	}
	return why
}

// wirelessBlocker is the reason alone, and what helps.
func wirelessBlocker(id string) (string, recovery) {
	if v, ok := blockers.Load(id); ok {
		b := v.(wirelessBlock)
		if time.Now().Before(b.until) {
			return b.why, b.helps
		}
		blockers.CompareAndDelete(id, b)
	}
	return "", recoverToggle
}

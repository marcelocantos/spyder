// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package adbserver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/marcelocantos/spyder/internal/inventory"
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
var ErrIdentity = errors.New("the Wi-Fi adb attachment did not prove it is the enrolled device, so nothing was changed on it")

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

// Mismatched reports a guard's refusal in a command's output.
func Mismatched(stdout, stderr []byte) bool {
	return strings.Contains(string(stderr), IdentityMismatch) || strings.Contains(string(stdout), IdentityMismatch)
}

// Why Wi-Fi does not reach an inventory device, by hardware id, as the
// discovery loop last saw it. Cleared when an attachment proves itself.
var blockers sync.Map // id -> string

func noteBlocked(id, why string) { blockers.Store(id, why) }
func clearBlocked(id string)     { blockers.Delete(id) }

// WirelessBlocker says why the device advertises on Wi-Fi but Spyder
// cannot use that, or "" when nothing is known against it.
func WirelessBlocker(id string) string {
	if v, ok := blockers.Load(id); ok {
		return v.(string)
	}
	return ""
}

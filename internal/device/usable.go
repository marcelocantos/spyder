// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielpaulus/go-ios/ios"

	"github.com/marcelocantos/spyder/internal/boundedexec"
	"github.com/marcelocantos/spyder/internal/goios"
	"github.com/marcelocantos/spyder/internal/inventory"
)

// Usable reports whether a connected device can be driven now: booted
// and not locked behind a PIN, pattern, password or passcode (🎯T314).
// The reason says what stands in the way when it is not. An error means
// the device could not be asked (gone, unauthorised, devicectl failing);
// the caller waits for it to connect again.
func Usable(ctx context.Context, platform, id string) (ok bool, reason string, err error) {
	switch platform {
	case "android":
		return androidUsable(ctx, id)
	case "ios":
		return iosUsable(ctx, id)
	default:
		return false, "", errors.New("unsupported device platform")
	}
}

// Reachable reports whether spyder may install on the device. It is
// Usable without the unlock requirement on Android: adb installs behind
// the lock screen, and a locked or sleeping phone is exactly when its
// owner is away, so a standing order must not wait for the unlock that
// would put the owner back in front of it. iOS is unchanged: devicectl
// answers for an unlocked device only.
func Reachable(ctx context.Context, platform, id string) (ok bool, reason string, err error) {
	if platform != "android" {
		return Usable(ctx, platform, id)
	}
	out, stderr, err := adbProbe(ctx, "-s", id, "shell", `echo "boot_completed=$(getprop sys.boot_completed)"`)
	if err != nil {
		return false, "", fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	return interpretAndroidReachable(string(out)), "still booting", nil
}

func interpretAndroidReachable(out string) bool {
	return strings.Contains(out, "boot_completed=1")
}

// androidUsableScript reads boot completion and the lock fields
// parseAndroidPowerLock understands, in one round trip.
const androidUsableScript = `echo "boot_completed=$(getprop sys.boot_completed)"; ` +
	`dumpsys window | grep -E "isKeyguardShowing="; ` +
	`dumpsys trust | grep "(current)"; ` +
	`dumpsys lock_settings | grep "CredentialType:"`

func androidUsable(ctx context.Context, id string) (bool, string, error) {
	if Unattended(ctx) && WirelessAllowed(ctx) && inventory.StableAndroidID(id) {
		if r := unattendedRoute(ctx, id); r.Wireless {
			return wirelessAndroidUsable(ctx, id, r.Transport)
		}
		androidLocks.Delete(id) // on USB, or not attached: nothing to spare
	}
	return probeAndroidUsable(ctx, id)
}

// wirelessAndroidUsable is androidUsable for a phone reached over Wi-Fi by
// something that polls (a pending action waiting for an unlock, every few
// seconds). Each probe is three dumpsys calls and a radio wake-up, so a
// phone found locked or unreachable is not asked again for two minutes,
// except at once when it reconnects (its adb transport changes) or when a
// person asks (a manual request never comes here). The same probe serves
// every waiter, and a positive answer is never kept.
func wirelessAndroidUsable(ctx context.Context, id, transport string) (bool, string, error) {
	v, _ := androidLocks.LoadOrStore(id, &networkLockProbe{})
	p := v.(*networkLockProbe)
	p.Lock()
	defer p.Unlock()
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	if p.link != transport {
		if p.link != "" { // not the first time this phone was seen
			p.away.Store(true)
		}
		p.link = transport
	}
	if !p.due(time.Now()) {
		return false, p.reason, p.err
	}
	ok, reason, err := probeAndroidUsable(ctx, id)
	switch {
	case ok || ctx.Err() != nil:
		p.next = time.Time{}
	default:
		p.recordAfter(time.Now(), reason, err, lockedRetry)
		if err != nil {
			slog.Warn("wireless lock probe failed", "device", id, "error", err, "retry", p.next)
		}
	}
	return ok, reason, err
}

func probeAndroidUsable(ctx context.Context, id string) (bool, string, error) {
	out, stderr, err := adbProbe(ctx, "-s", id, "shell", androidUsableScript)
	if err != nil {
		return false, "", fmt.Errorf("adb: %s", truncate(strings.TrimSpace(string(stderr)+" "+err.Error()), 160))
	}
	return interpretAndroidUsable(string(out))
}

func interpretAndroidUsable(out string) (bool, string, error) {
	if !strings.Contains(out, "boot_completed=1") {
		return false, "still booting", nil
	}
	var p Power
	parseAndroidPowerLock(out, &p)
	if p.lockedSecure() {
		return false, "locked behind a PIN, pattern or password", nil
	}
	return true, "", nil
}

// iosUsable asks devicectl for the lock state. devicectl answers only
// for a paired, trusted device, so an untrusted one is not usable.
func iosUsable(ctx context.Context, id string) (bool, string, error) {
	if !networkRoute(ctx, id) {
		// A census miss is not evidence of USB. Once a wireless route has
		// been seen, require a real tether before bypassing the backoff.
		if _, tracked := lockedNetwork.Load(id); tracked && WirelessAllowed(ctx) && Unattended(ctx) {
			if _, wired := iosUSBConnection(ctx, id); !wired {
				return false, "", errors.New("iOS device no longer visible on Wi-Fi or USB")
			}
			lockedNetwork.Delete(id)
		}
		return probeIOSLock(ctx, id)
	}
	// Pending actions and standing orders share a probe. Never reuse a
	// positive unlock verdict, even for a concurrent caller.
	v, _ := lockedNetwork.LoadOrStore(id, &networkLockProbe{})
	p := v.(*networkLockProbe)
	p.Lock()
	defer p.Unlock()
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	if !p.due(time.Now()) {
		return false, p.reason, p.err
	}
	ok, reason, err := probeIOSLock(ctx, id)
	if ok || ctx.Err() != nil {
		p.next = time.Time{}
	} else {
		p.record(time.Now(), reason, err)
		if err != nil {
			slog.Warn("wireless lock probe failed", "device", id, "error", err, "retry", p.next)
		}
	}
	return ok, reason, err
}

func probeIOSLock(ctx context.Context, id string) (bool, string, error) {
	raw, err := devicectlLockState(ctx, id)
	if err != nil {
		return false, "", err
	}
	locked, known, detail := interpretDevicectlLock(raw)
	switch {
	case !known:
		return false, "lock state unknown (" + detail + "); is the device trusted?", nil
	case locked:
		return false, "locked behind a passcode", nil
	}
	return true, "", nil
}

// hostHelperTimeout bounds lsof and pgrep.
const hostHelperTimeout = 5 * time.Second

// Transport numbers are unique only for the lifetime of one server.
// Query the actual listener, including a private adb server used by a lab.
func transportServer(ctx context.Context, platform string) string {
	var helper []string
	switch platform {
	case "android":
		port := os.Getenv("ANDROID_ADB_SERVER_PORT")
		if port == "" {
			port = "5037"
		}
		if socket := os.Getenv("ADB_SERVER_SOCKET"); socket != "" {
			address, ok := strings.CutPrefix(socket, "tcp:")
			if !ok {
				return ""
			}
			if strings.Contains(address, ":") {
				host, p, err := net.SplitHostPort(address)
				if err != nil || (host != "localhost" && host != "127.0.0.1" && host != "::1") {
					return ""
				}
				port = p
			} else {
				port = address
			}
		}
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return ""
		}
		helper = []string{"lsof", "-nP", "-iTCP:" + port, "-sTCP:LISTEN", "-t"}
	case "ios":
		helper = []string{"pgrep", "-x", "usbmuxd"}
	default:
		return ""
	}
	out, err := boundedexec.Output(ctx, hostHelperTimeout, helper[0], helper[1:]...)
	pid := strings.TrimSpace(string(out))
	if err != nil {
		return ""
	}
	if n, err := strconv.Atoi(pid); err != nil || n <= 0 {
		return ""
	}
	return pid
}

// ConnectionID identifies an attachment, not hardware. Sample both
// sides of the census so a concurrent restart cannot mix generations.
func ConnectionID(parent context.Context, platform, id string) string {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	server := transportServer(ctx, platform)
	if server == "" {
		return ""
	}
	attachment := func(id string) string {
		if transportServer(ctx, platform) != server {
			return ""
		}
		return platform + ":" + server + ":" + id
	}
	switch platform {
	case "android":
		if WirelessAllowed(parent) {
			r := unattendedRoute(ctx, id)
			if r.Attached && r.Transport != "" {
				prefix := ""
				if r.Wireless {
					prefix = "wifi:"
				}
				return attachment(prefix + "transport_id:" + r.Transport)
			}
		}
		raw, _, err := adbProbe(ctx, "devices", "-l")
		if err != nil {
			return ""
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			f := strings.Fields(line)
			if len(f) < 3 || f[0] != id || f[1] != "device" {
				continue
			}
			for _, s := range f[2:] {
				if suffix, ok := strings.CutPrefix(s, "transport_id:"); ok {
					if n, err := strconv.ParseUint(suffix, 10, 64); err != nil || n == 0 {
						return ""
					}
					return attachment(s)
				}
			}
		}
	case "ios":
		if usb, ok := iosUSBConnection(ctx, id); ok {
			return attachment(usb)
		}
	}
	return ""
}

// LinkID names where a device is attached without asking the device, and
// changes when it reconnects: the adb transport, the USB attachment, or,
// for a phone only on the network, the stretch of its presence there. ""
// means it cannot tell, and the caller must then ask the device.
func LinkID(ctx context.Context, platform, id string) string {
	if c := ConnectionID(ctx, platform, id); c != "" {
		return c
	}
	if platform == "ios" {
		return IOSNetworkLink(ctx, id)
	}
	return ""
}

func iosUSBConnection(ctx context.Context, id string) (string, bool) {
	list, err := goios.AttachmentList(ctx, id, ios.ListDevices)
	if err != nil {
		return "", false
	}
	for _, d := range list.DeviceList {
		if d.Properties.SerialNumber == id && d.Properties.ConnectionType == "USB" {
			return fmt.Sprintf("usb:%d", d.DeviceID), true
		}
	}
	return "", false
}

var androidLocks sync.Map // hardware id to *networkLockProbe, for phones reached over Wi-Fi
